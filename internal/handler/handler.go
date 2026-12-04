package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/voidrunr/go-url-shortener/internal/audit"
	"github.com/voidrunr/go-url-shortener/internal/auth"
	"github.com/voidrunr/go-url-shortener/internal/middleware"
	"github.com/voidrunr/go-url-shortener/internal/model"
	"github.com/voidrunr/go-url-shortener/internal/pool"
	"github.com/voidrunr/go-url-shortener/internal/repository"
)

type Shortener interface {
	Shorten(string, string) (string, error)
	ShortenBatch([]model.BatchItem, string) ([]model.BatchItem, error)
	Resolve(string) (string, error)
	ListByUser(ctx context.Context, userID string) ([]model.URL, error)
	Delete(string, []string) error
	Stats(ctx context.Context) (urls, users int, err error)
}

type Pinger interface {
	PingContext(context.Context) error
}

type Option func(*URLHandler)

func WithPinger(p Pinger) Option {
	return func(hlr *URLHandler) {
		hlr.pinger = p
	}
}

func WithAuth(s *auth.Signer) Option {
	return func(hlr *URLHandler) {
		hlr.auth = s
	}
}

func WithBaseURL(baseURL string) Option {
	return func(hlr *URLHandler) {
		hlr.baseURL = baseURL
	}
}

func WithLogger(l zerolog.Logger) Option {
	return func(hlr *URLHandler) {
		hlr.logger = l
	}
}

// WithAudit enables audit event emission to e. A nil emitter disables
// auditing. The handler does not take ownership of e; callers must close it
// during shutdown.
func WithAudit(e *audit.Emitter) Option {
	return func(hlr *URLHandler) {
		hlr.audit = e
	}
}

// WithTrustedSubnet restricts the internal /api/internal/stats route to client
// IPs from the prefix carried in X-Real-IP. The header is read only on the
// internal router, where a trusted proxy overwrites it. A zero-value prefix
// denies all requests.
const (
	headerXRealIP       = "X-Real-IP"
	headerXForwardedFor = "X-Forwarded-For"
)

func WithTrustedSubnet(prefix netip.Prefix) Option {
	return func(hlr *URLHandler) {
		hlr.trustedSubnet = prefix
	}
}

func WithTrustedProxies(prefixes []netip.Prefix) Option {
	return func(hlr *URLHandler) {
		hlr.trustedProxies = prefixes
	}
}

func WithRealIPHeader(header string) Option {
	return func(hlr *URLHandler) {
		hlr.realIPHeader = header
	}
}

func WithRealIPRecursive(recursive bool) Option {
	return func(hlr *URLHandler) {
		hlr.realIPRecursive = recursive
	}
}

type URLHandler struct {
	logger          zerolog.Logger
	svc             Shortener
	pinger          Pinger
	auth            *auth.Signer
	audit           *audit.Emitter
	trustedSubnet   netip.Prefix
	baseURL         string
	realIPHeader    string
	trustedProxies  []netip.Prefix
	realIPRecursive bool
}

func New(svc Shortener, opts ...Option) *URLHandler {
	hlr := &URLHandler{
		svc:          svc,
		logger:       log.Logger,
		realIPHeader: headerXRealIP,
	}
	for _, opt := range opts {
		opt(hlr)
	}
	return hlr
}

func (hlr *URLHandler) baseRouter() chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.Logging)
	r.Use(middleware.Gzip)
	return r
}

func (hlr *URLHandler) Router() http.Handler {
	r := hlr.baseRouter()
	if hlr.auth != nil {
		r.Use(hlr.auth.Handler)
	}
	r.Post("/", hlr.handleShorten)
	r.Post("/api/shorten", hlr.handleAPIShorten)
	r.Post("/api/shorten/batch", hlr.handleAPIShortenBatch)
	r.Get("/api/user/urls", hlr.handleUserURLs)
	r.Delete("/api/user/urls", hlr.handleDeleteUserURLs)
	r.Get("/api/internal/stats", hlr.handleInternalStats)
	r.Get("/", hlr.handleEmptyCode)
	r.Get("/ping", hlr.handlePing)
	r.Get("/{code}", hlr.handleResolve)
	return r
}

func (hlr *URLHandler) InternalRouter() http.Handler {
	r := hlr.baseRouter()
	r.Get("/api/internal/stats", hlr.handleInternalStats)
	return r
}

func (hlr *URLHandler) emit(action audit.Action, userID, originalURL string) {
	if hlr.audit == nil {
		return
	}
	hlr.audit.Notify(audit.Event{
		TS:     time.Now().Unix(),
		Action: action,
		UserID: userID,
		URL:    originalURL,
	})
}

func (hlr *URLHandler) handlePing(w http.ResponseWriter, r *http.Request) {
	if hlr.pinger == nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if err := hlr.pinger.PingContext(ctx); err != nil {
		hlr.logger.Error().Err(err).Msg("database ping failed")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (hlr *URLHandler) handleEmptyCode(w http.ResponseWriter, r *http.Request) {
	http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
}

type internalStatsResponse struct {
	URLs  int `json:"urls"`
	Users int `json:"users"`
}

// clientInTrustedSubnet reports whether the X-Real-IP written by the trusted
// proxy belongs to the trusted subnet. An unset trusted subnet denies all
// clients.
func (hlr *URLHandler) clientInTrustedSubnet(r *http.Request) bool {
	addr, ok := hlr.clientAddr(r)
	if !ok {
		return false
	}
	return hlr.trustedSubnet.IsValid() && hlr.trustedSubnet.Contains(addr)
}

func (hlr *URLHandler) clientAddr(r *http.Request) (netip.Addr, bool) {
	peer, ok := parseRemoteAddr(r.RemoteAddr)
	if !ok {
		return netip.Addr{}, false
	}
	if !prefixContains(hlr.trustedProxies, peer) {
		return peer, true
	}

	header := hlr.realIPHeader
	if header == "" {
		header = headerXRealIP
	}
	raw := strings.TrimSpace(r.Header.Get(header))
	if raw == "" {
		return netip.Addr{}, false
	}
	if strings.EqualFold(header, headerXForwardedFor) {
		return resolveForwardedFor(raw, hlr.trustedProxies, hlr.realIPRecursive)
	}
	return parseAddr(raw)
}

func parseRemoteAddr(remote string) (netip.Addr, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return netip.Addr{}, false
	}
	if addrPort, err := netip.ParseAddrPort(remote); err == nil {
		return normalizeAddr(addrPort.Addr()), true
	}
	return parseAddr(remote)
}

func parseAddr(raw string) (netip.Addr, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		return normalizeAddr(addr), true
	}
	if addrPort, err := netip.ParseAddrPort(raw); err == nil {
		return normalizeAddr(addrPort.Addr()), true
	}
	return netip.Addr{}, false
}

func normalizeAddr(addr netip.Addr) netip.Addr {
	return addr.Unmap().WithZone("")
}

func prefixContains(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func resolveForwardedFor(raw string, trusted []netip.Prefix, recursive bool) (netip.Addr, bool) {
	parts := strings.Split(raw, ",")
	addrs := make([]netip.Addr, 0, len(parts))
	for _, part := range parts {
		addr, ok := parseAddr(part)
		if !ok {
			return netip.Addr{}, false
		}
		addrs = append(addrs, addr)
	}
	if len(addrs) == 0 {
		return netip.Addr{}, false
	}
	if !recursive {
		return addrs[len(addrs)-1], true
	}
	for _, addr := range slices.Backward(addrs) {
		if !prefixContains(trusted, addr) {
			return addr, true
		}
	}
	return addrs[0], true
}

func (hlr *URLHandler) handleInternalStats(w http.ResponseWriter, r *http.Request) {
	if !hlr.clientInTrustedSubnet(r) {
		hlr.logger.Warn().
			Str("remote_addr", r.RemoteAddr).
			Str("real_ip_header", hlr.realIPHeader).
			Msg("request to internal stats from untrusted client")
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}

	urls, users, err := hlr.svc.Stats(r.Context())
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(internalStatsResponse{URLs: urls, Users: users}); err != nil {
		hlr.logger.Error().Err(err).Msg("failed to encode response")
	}
}

// bodyPool recycles bytes.Buffers used to read request bodies; their
// capacity survives across requests, so io.ReadAll's growing reallocation
// happens once per buffer, not once per request.
var bodyPool = pool.New(func() *bytes.Buffer {
	return new(bytes.Buffer)
})

// readBody reads the whole body into a pooled buffer and returns its
// contents as a string. The buffer is handed back to the pool before
// the handler proceeds, since String() already made its copy.
func readBody(r io.Reader) (string, error) {
	buf := bodyPool.Get()
	defer bodyPool.Put(buf)
	buf.Reset()
	if _, err := io.Copy(buf, r); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (hlr *URLHandler) handleShorten(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(r.Body)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	if len(strings.TrimSpace(body)) == 0 {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	originalURL := strings.TrimSpace(body)
	userID := auth.UserIDFromContext(r.Context())
	shortURL, err := hlr.svc.Shorten(originalURL, userID)
	if err != nil {
		if errors.Is(err, repository.ErrURLAlreadyExists) {
			hlr.emit(audit.ActionShorten, userID, originalURL)
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(shortURL))
			return
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusCreated)
	w.Write([]byte(shortURL))
	hlr.emit(audit.ActionShorten, userID, originalURL)
}

type shortenRequest struct {
	URL string `json:"url"`
}

type shortenResponse struct {
	Result string `json:"result"`
}

type batchShortenRequest struct {
	CorrelationID string `json:"correlation_id"`
	OriginalURL   string `json:"original_url"`
}

type batchShortenResponse struct {
	CorrelationID string `json:"correlation_id"`
	ShortURL      string `json:"short_url"`
}

func (hlr *URLHandler) handleAPIShorten(w http.ResponseWriter, r *http.Request) {
	var req shortenRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil || req.URL == "" {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	userID := auth.UserIDFromContext(r.Context())
	shortURL, err := hlr.svc.Shorten(req.URL, userID)
	if err != nil {
		if errors.Is(err, repository.ErrURLAlreadyExists) {
			resp := shortenResponse{Result: shortURL}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				hlr.logger.Error().Err(err).Msg("failed to encode response")
			}
			hlr.emit(audit.ActionShorten, userID, req.URL)
			return
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	hlr.emit(audit.ActionShorten, userID, req.URL)

	resp := shortenResponse{Result: shortURL}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		hlr.logger.Error().Err(err).Msg("failed to encode response")
	}
}

func (hlr *URLHandler) handleAPIShortenBatch(w http.ResponseWriter, r *http.Request) {
	var reqs []batchShortenRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&reqs); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	if len(reqs) == 0 {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	items := make([]model.BatchItem, 0, len(reqs))
	for _, req := range reqs {
		if strings.TrimSpace(req.OriginalURL) == "" {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		items = append(items, model.BatchItem{
			CorrelationID: req.CorrelationID,
			OriginalURL:   req.OriginalURL,
		})
	}

	userID := auth.UserIDFromContext(r.Context())
	results, err := hlr.svc.ShortenBatch(items, userID)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	resp := make([]batchShortenResponse, 0, len(results))
	for _, res := range results {
		resp = append(resp, batchShortenResponse{
			CorrelationID: res.CorrelationID,
			ShortURL:      res.ShortURL,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		hlr.logger.Error().Err(err).Msg("failed to encode response")
	}
}

func (hlr *URLHandler) handleResolve(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	originalURL, err := hlr.svc.Resolve(code)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
			return
		}
		if errors.Is(err, repository.ErrGone) {
			http.Error(w, http.StatusText(http.StatusGone), http.StatusGone)
			return
		}
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, originalURL, http.StatusTemporaryRedirect)
	hlr.emit(audit.ActionFollow, auth.UserIDFromContext(r.Context()), originalURL)
}

func (hlr *URLHandler) handleDeleteUserURLs(w http.ResponseWriter, r *http.Request) {
	if auth.HasNoUserID(r.Context()) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	var codes []string
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&codes); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}

	userID := auth.UserIDFromContext(r.Context())
	if err := hlr.svc.Delete(userID, codes); err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

type userURLResponse struct {
	ShortURL    string `json:"short_url"`
	OriginalURL string `json:"original_url"`
}

func (hlr *URLHandler) handleUserURLs(w http.ResponseWriter, r *http.Request) {
	if auth.HasNoUserID(r.Context()) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	userID := auth.UserIDFromContext(r.Context())
	urls, err := hlr.svc.ListByUser(r.Context(), userID)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	if len(urls) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	resp := make([]userURLResponse, 0, len(urls))
	for _, u := range urls {
		shortURL, err := url.JoinPath(hlr.baseURL, u.Code)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		resp = append(resp, userURLResponse{
			ShortURL:    shortURL,
			OriginalURL: u.Original,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		hlr.logger.Error().Err(err).Msg("failed to encode response")
	}
}
