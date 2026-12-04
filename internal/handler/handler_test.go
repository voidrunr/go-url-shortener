package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/rs/zerolog"

	"github.com/voidrunr/go-url-shortener/internal/audit"
	"github.com/voidrunr/go-url-shortener/internal/auth"
	"github.com/voidrunr/go-url-shortener/internal/handler"
	"github.com/voidrunr/go-url-shortener/internal/handler/mocks"
	"github.com/voidrunr/go-url-shortener/internal/model"
	"github.com/voidrunr/go-url-shortener/internal/repository"
)

func newHandler(svc handler.Shortener) http.Handler {
	return handler.New(svc).Router()
}

func newHandlerWithPinger(svc handler.Shortener, p handler.Pinger) http.Handler {
	return handler.New(svc, handler.WithPinger(p)).Router()
}

func newHandlerWithAuth(svc handler.Shortener, s *auth.Signer) http.Handler {
	return handler.New(svc, handler.WithAuth(s), handler.WithBaseURL("http://localhost:8080")).Router()
}

// --- audit ---

type auditRecorder struct {
	events []audit.Event
}

func (r *auditRecorder) Write(ev audit.Event) error {
	r.events = append(r.events, ev)
	return nil
}

func closeAudit(t *testing.T, e *audit.Emitter) {
	t.Helper()
	require.NoError(t, e.Close())
}

func TestAudit_ShortenPlain(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", nil)

	rec := &auditRecorder{}
	emitter := audit.NewEmitter()
	emitter.Subscribe(rec)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("https://practicum.yandex.ru/"))
	w := httptest.NewRecorder()

	handler.New(svc, handler.WithAudit(emitter)).Router().ServeHTTP(w, req)
	closeAudit(t, emitter)

	assert.Equal(t, http.StatusCreated, w.Code)
	require.Len(t, rec.events, 1)
	assert.Equal(t, audit.ActionShorten, rec.events[0].Action)
	assert.Equal(t, "https://practicum.yandex.ru/", rec.events[0].URL)
	assert.NotZero(t, rec.events[0].TS)
}

func TestAudit_ShortenAPI(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", nil)

	rec := &auditRecorder{}
	emitter := audit.NewEmitter()
	emitter.Subscribe(rec)

	req := httptest.NewRequest(http.MethodPost, "/api/shorten", strings.NewReader(`{"url":"https://practicum.yandex.ru/"}`))
	w := httptest.NewRecorder()

	handler.New(svc, handler.WithAudit(emitter)).Router().ServeHTTP(w, req)
	closeAudit(t, emitter)

	assert.Equal(t, http.StatusCreated, w.Code)
	require.Len(t, rec.events, 1)
	assert.Equal(t, audit.ActionShorten, rec.events[0].Action)
	assert.Equal(t, "https://practicum.yandex.ru/", rec.events[0].URL)
	assert.NotZero(t, rec.events[0].TS)
}

func TestAudit_ShortenDuplicate(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", repository.ErrURLAlreadyExists)

	rec := &auditRecorder{}
	emitter := audit.NewEmitter()
	emitter.Subscribe(rec)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("https://practicum.yandex.ru/"))
	w := httptest.NewRecorder()

	handler.New(svc, handler.WithAudit(emitter)).Router().ServeHTTP(w, req)
	closeAudit(t, emitter)

	assert.Equal(t, http.StatusConflict, w.Code)
	require.Len(t, rec.events, 1)
	assert.Equal(t, audit.ActionShorten, rec.events[0].Action)
	assert.Equal(t, "https://practicum.yandex.ru/", rec.events[0].URL)
}

func TestAudit_Follow(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Resolve("EwHXdJfB").Return("https://practicum.yandex.ru/long/path", nil)

	rec := &auditRecorder{}
	emitter := audit.NewEmitter()
	emitter.Subscribe(rec)

	s, err := auth.NewSigner("test-secret", time.Hour)
	require.NoError(t, err)
	c, err := s.Cookie("user-1")
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/EwHXdJfB", nil)
	req.AddCookie(c)
	w := httptest.NewRecorder()

	handler.New(svc, handler.WithAuth(s), handler.WithBaseURL("http://localhost:8080"), handler.WithAudit(emitter)).Router().ServeHTTP(w, req)
	closeAudit(t, emitter)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
	require.Len(t, rec.events, 1)
	assert.Equal(t, audit.ActionFollow, rec.events[0].Action)
	assert.Equal(t, "user-1", rec.events[0].UserID)
	assert.Equal(t, "https://practicum.yandex.ru/long/path", rec.events[0].URL)
	assert.NotZero(t, rec.events[0].TS)
}

func TestAudit_NoAuditOnError(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Shorten("https://example.com", "").Return("", io.ErrUnexpectedEOF)

	rec := &auditRecorder{}
	emitter := audit.NewEmitter()
	emitter.Subscribe(rec)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("https://example.com"))
	w := httptest.NewRecorder()

	handler.New(svc, handler.WithAudit(emitter)).Router().ServeHTTP(w, req)
	closeAudit(t, emitter)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Empty(t, rec.events)
}

// --- POST / ---

func TestHandleShorten(t *testing.T) {
	type want struct {
		body        string
		contentType string
		code        int
	}
	tests := []struct {
		name  string
		body  string
		setup func(*mocks.Shortener)
		want  want
	}{
		{
			name: "valid URL returns 201 and short URL",
			body: "https://practicum.yandex.ru/",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", nil)
			},
			want: want{
				code:        http.StatusCreated,
				body:        "http://localhost:8080/EwHXdJfB",
				contentType: "text/plain",
			},
		},
		{
			name: "empty body returns 400",
			body: "",
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "whitespace-only body returns 400",
			body: "   \n",
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "service error returns 500",
			body: "https://example.com",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Shorten("https://example.com", "").Return("", io.ErrUnexpectedEOF)
			},
			want: want{code: http.StatusInternalServerError},
		},
		{
			name: "duplicate URL returns 409 with existing short URL",
			body: "https://practicum.yandex.ru/",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", repository.ErrURLAlreadyExists)
			},
			want: want{
				code:        http.StatusConflict,
				body:        "http://localhost:8080/EwHXdJfB",
				contentType: "text/plain",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.setup != nil {
				tt.setup(svc)
			}

			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "text/plain")
			w := httptest.NewRecorder()

			newHandler(svc).ServeHTTP(w, req)

			res := w.Result()
			defer res.Body.Close()

			assert.Equal(t, tt.want.code, res.StatusCode)

			if tt.want.body != "" {
				resBody, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				assert.Equal(t, tt.want.body, string(resBody))
			}

			if tt.want.contentType != "" {
				assert.Equal(t, tt.want.contentType, res.Header.Get("Content-Type"))
			}
		})
	}
}

type partialErrorReader struct {
	err     error
	payload string
}

func (r partialErrorReader) Read(p []byte) (int, error) {
	return copy(p, r.payload), r.err
}

func TestHandleShortenBodyReadError(t *testing.T) {
	svc := mocks.NewShortener(t)

	req := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	req.Body = io.NopCloser(partialErrorReader{payload: "https://example.com", err: io.ErrUnexpectedEOF})
	w := httptest.NewRecorder()

	newHandler(svc).ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "Bad Request\n", w.Body.String())
}

// --- POST /api/shorten ---

func TestHandleAPIShorten(t *testing.T) {
	type want struct {
		result      string
		contentType string
		code        int
	}
	tests := []struct {
		name    string
		body    string
		setup   func(*mocks.Shortener)
		want    want
		wantErr bool
	}{
		{
			name: "valid URL returns 201 and JSON with result",
			body: `{"url":"https://practicum.yandex.ru/"}`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", nil)
			},
			want: want{
				code:        http.StatusCreated,
				result:      "http://localhost:8080/EwHXdJfB",
				contentType: "application/json",
			},
		},
		{
			name: "empty JSON body returns 400",
			body: "",
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "invalid JSON returns 400",
			body: `not json`,
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "missing url field returns 400",
			body: `{"other":"value"}`,
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "empty url value returns 400",
			body: `{"url":""}`,
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "service error returns 500",
			body: `{"url":"https://example.com"}`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Shorten("https://example.com", "").Return("", io.ErrUnexpectedEOF)
			},
			want: want{code: http.StatusInternalServerError},
		},
		{
			name: "duplicate URL returns 409 with existing short URL",
			body: `{"url":"https://practicum.yandex.ru/"}`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Shorten("https://practicum.yandex.ru/", "").Return("http://localhost:8080/EwHXdJfB", repository.ErrURLAlreadyExists)
			},
			want: want{
				code:        http.StatusConflict,
				result:      "http://localhost:8080/EwHXdJfB",
				contentType: "application/json",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.setup != nil {
				tt.setup(svc)
			}

			req := httptest.NewRequest(http.MethodPost, "/api/shorten", strings.NewReader(tt.body))
			w := httptest.NewRecorder()

			newHandler(svc).ServeHTTP(w, req)

			res := w.Result()
			defer res.Body.Close()

			assert.Equal(t, tt.want.code, res.StatusCode)

			if tt.want.result != "" {
				var resp struct {
					Result string `json:"result"`
				}
				err := json.NewDecoder(res.Body).Decode(&resp)
				require.NoError(t, err)
				assert.Equal(t, tt.want.result, resp.Result)
			}

			if tt.want.contentType != "" {
				assert.Equal(t, tt.want.contentType, res.Header.Get("Content-Type"))
			}
		})
	}
}

func TestHandleShorten_WrongPath(t *testing.T) {
	type want struct {
		code int
	}
	tests := []struct {
		name   string
		method string
		path   string
		want   want
	}{
		{
			name:   "POST to non-root path returns 405",
			method: http.MethodPost,
			path:   "/something",
			want:   want{code: http.StatusMethodNotAllowed},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader("https://example.com"))
			w := httptest.NewRecorder()

			newHandler(mocks.NewShortener(t)).ServeHTTP(w, req)

			assert.Equal(t, tt.want.code, w.Code)
		})
	}
}

// --- GET /{id} ---

func TestHandleResolve(t *testing.T) {
	type want struct {
		location string
		code     int
	}
	tests := []struct {
		name  string
		path  string
		setup func(*mocks.Shortener)
		want  want
	}{
		{
			name: "known ID returns 307 with Location header",
			path: "/EwHXdJfB",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Resolve("EwHXdJfB").Return("https://practicum.yandex.ru/", nil)
			},
			want: want{
				code:     http.StatusTemporaryRedirect,
				location: "https://practicum.yandex.ru/",
			},
		},
		{
			name: "unknown ID returns 404",
			path: "/unknown",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Resolve("unknown").Return("", repository.ErrNotFound)
			},
			want: want{code: http.StatusNotFound},
		},
		{
			name: "empty ID (GET /) returns 400",
			path: "/",
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "nested path returns 404",
			path: "/a/b",
			want: want{code: http.StatusNotFound},
		},
		{
			name: "service error returns 500",
			path: "/EwHXdJfB",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Resolve("EwHXdJfB").Return("", io.ErrUnexpectedEOF)
			},
			want: want{code: http.StatusInternalServerError},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.setup != nil {
				tt.setup(svc)
			}

			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()

			newHandler(svc).ServeHTTP(w, req)

			res := w.Result()
			defer res.Body.Close()

			assert.Equal(t, tt.want.code, res.StatusCode)

			if tt.want.location != "" {
				assert.Equal(t, tt.want.location, res.Header.Get("Location"))
			}
		})
	}
}

// --- POST /api/shorten/batch ---

func TestHandleAPIShortenBatch(t *testing.T) {
	type want struct {
		contentType string
		code        int
	}
	tests := []struct {
		name  string
		body  string
		setup func(*mocks.Shortener)
		want  want
	}{
		{
			name: "valid batch returns 201 and JSON results",
			body: `[{"correlation_id":"1","original_url":"https://one.example"},{"correlation_id":"2","original_url":"https://two.example"}]`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().ShortenBatch([]model.BatchItem{
					{CorrelationID: "1", OriginalURL: "https://one.example"},
					{CorrelationID: "2", OriginalURL: "https://two.example"},
				}, "").Return([]model.BatchItem{
					{CorrelationID: "1", ShortURL: "http://localhost:8080/a"},
					{CorrelationID: "2", ShortURL: "http://localhost:8080/b"},
				}, nil)
			},
			want: want{code: http.StatusCreated, contentType: "application/json"},
		},
		{
			name: "empty batch returns 400",
			body: `[]`,
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "invalid JSON returns 400",
			body: `not json`,
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "empty original_url returns 400",
			body: `[{"correlation_id":"1","original_url":""}]`,
			want: want{code: http.StatusBadRequest},
		},
		{
			name: "service error returns 500",
			body: `[{"correlation_id":"1","original_url":"https://one.example"}]`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().ShortenBatch([]model.BatchItem{
					{CorrelationID: "1", OriginalURL: "https://one.example"},
				}, "").Return(nil, io.ErrUnexpectedEOF)
			},
			want: want{code: http.StatusInternalServerError},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.setup != nil {
				tt.setup(svc)
			}

			req := httptest.NewRequest(http.MethodPost, "/api/shorten/batch", strings.NewReader(tt.body))
			w := httptest.NewRecorder()

			newHandler(svc).ServeHTTP(w, req)

			res := w.Result()
			defer res.Body.Close()

			assert.Equal(t, tt.want.code, res.StatusCode)

			if tt.want.contentType != "" {
				assert.Equal(t, tt.want.contentType, res.Header.Get("Content-Type"))
			}

			if tt.want.code == http.StatusCreated {
				var resp []struct {
					CorrelationID string `json:"correlation_id"`
					ShortURL      string `json:"short_url"`
				}
				err := json.NewDecoder(res.Body).Decode(&resp)
				require.NoError(t, err)
				assert.Len(t, resp, 2)
				assert.Equal(t, "1", resp[0].CorrelationID)
				assert.Equal(t, "http://localhost:8080/a", resp[0].ShortURL)
				assert.Equal(t, "2", resp[1].CorrelationID)
				assert.Equal(t, "http://localhost:8080/b", resp[1].ShortURL)
			}
		})
	}
}

// --- GET /ping ---

type pingerStub struct {
	err error
}

func (p pingerStub) PingContext(context.Context) error {
	return p.err
}

func TestHandlePing(t *testing.T) {
	tests := []struct {
		pinger handler.Pinger
		name   string
		want   int
	}{
		{
			name:   "database reachable returns 200",
			pinger: pingerStub{},
			want:   http.StatusOK,
		},
		{
			name:   "database unreachable returns 500",
			pinger: pingerStub{err: errors.New("connection refused")},
			want:   http.StatusInternalServerError,
		},
		{
			name:   "no database configured returns 500",
			pinger: nil,
			want:   http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/ping", nil)
			w := httptest.NewRecorder()

			newHandlerWithPinger(mocks.NewShortener(t), tt.pinger).ServeHTTP(w, req)

			assert.Equal(t, tt.want, w.Code)
		})
	}
}

// --- unsupported methods ---

func TestRoute_UnsupportedMethods(t *testing.T) {
	type want struct {
		code int
	}
	tests := []struct {
		name   string
		method string
		want   want
	}{
		{
			name:   "PUT returns 405",
			method: http.MethodPut,
			want:   want{code: http.StatusMethodNotAllowed},
		},
		{
			name:   "PATCH returns 405",
			method: http.MethodPatch,
			want:   want{code: http.StatusMethodNotAllowed},
		},
		{
			name:   "DELETE returns 405",
			method: http.MethodDelete,
			want:   want{code: http.StatusMethodNotAllowed},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/", nil)
			w := httptest.NewRecorder()

			newHandler(mocks.NewShortener(t)).ServeHTTP(w, req)

			assert.Equal(t, tt.want.code, w.Code)
		})
	}
}

// --- GET /api/user/urls ---

func TestHandleUserURLs(t *testing.T) {
	tests := []struct {
		setup       func(*mocks.Shortener)
		name        string
		cookieUser  string
		wantResults []map[string]string
		wantCode    int
		sendCookie  bool
		wantNoBody  bool
	}{
		{
			name:       "no cookie creates user and returns 204 for empty list",
			wantCode:   http.StatusNoContent,
			sendCookie: false,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().ListByUser(mock.Anything, mock.Anything).Return(nil, nil)
			},
		},
		{
			name:       "cookie without user id returns 401",
			sendCookie: true,
			wantCode:   http.StatusUnauthorized,
		},
		{
			name:       "empty list for existing user returns 204",
			sendCookie: true,
			cookieUser: "user-1",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().ListByUser(mock.Anything, "user-1").Return(nil, nil)
			},
			wantCode:   http.StatusNoContent,
			wantNoBody: true,
		},
		{
			name:       "user with URLs returns JSON list",
			sendCookie: true,
			cookieUser: "user-1",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().ListByUser(mock.Anything, "user-1").Return([]model.URL{
					{Code: "abc123", Original: "https://one.example"},
					{Code: "def456", Original: "https://two.example"},
				}, nil)
			},
			wantCode: http.StatusOK,
			wantResults: []map[string]string{
				{"short_url": "http://localhost:8080/abc123", "original_url": "https://one.example"},
				{"short_url": "http://localhost:8080/def456", "original_url": "https://two.example"},
			},
		},
		{
			name:       "service error returns 500",
			sendCookie: true,
			cookieUser: "user-1",
			setup: func(m *mocks.Shortener) {
				m.EXPECT().ListByUser(mock.Anything, "user-1").Return(nil, io.ErrUnexpectedEOF)
			},
			wantCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.setup != nil {
				tt.setup(svc)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/user/urls", nil)
			if tt.sendCookie {
				s, err := auth.NewSigner("test-secret", time.Hour)
				require.NoError(t, err)
				c, err := s.Cookie(tt.cookieUser)
				require.NoError(t, err)
				req.AddCookie(c)
			}
			w := httptest.NewRecorder()

			s, err := auth.NewSigner("test-secret", time.Hour)
			require.NoError(t, err)
			newHandlerWithAuth(svc, s).ServeHTTP(w, req)

			res := w.Result()
			defer res.Body.Close()

			assert.Equal(t, tt.wantCode, res.StatusCode)

			if tt.wantResults != nil {
				var resp []map[string]string
				err := json.NewDecoder(res.Body).Decode(&resp)
				require.NoError(t, err)
				assert.Equal(t, tt.wantResults, resp)
			}

			if tt.wantNoBody {
				body, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				assert.Empty(t, body)
			}
		})
	}
}

func TestHandleUserURLs_SetsCookieOnFirstVisit(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().ListByUser(mock.Anything, mock.Anything).Return(nil, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/user/urls", nil)
	w := httptest.NewRecorder()

	s, err := auth.NewSigner("test-secret", time.Hour)
	require.NoError(t, err)
	newHandlerWithAuth(svc, s).ServeHTTP(w, req)

	res := w.Result()
	defer res.Body.Close()

	assert.Equal(t, http.StatusNoContent, res.StatusCode)
	assert.Len(t, res.Cookies(), 1)
	assert.Equal(t, auth.CookieName, res.Cookies()[0].Name)
}

// --- DELETE /api/user/urls ---

func TestHandleDeleteUserURLs(t *testing.T) {
	tests := []struct {
		setup      func(*mocks.Shortener)
		name       string
		cookieUser string
		body       string
		wantCode   int
		sendCookie bool
	}{
		{
			name:       "valid request returns 202",
			sendCookie: true,
			cookieUser: "user-1",
			body:       `["6qxTVvsy","RTfd56hn"]`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Delete("user-1", []string{"6qxTVvsy", "RTfd56hn"}).Return(nil)
			},
			wantCode: http.StatusAccepted,
		},
		{
			name:       "empty list returns 202",
			sendCookie: true,
			cookieUser: "user-1",
			body:       `[]`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Delete("user-1", []string{}).Return(nil)
			},
			wantCode: http.StatusAccepted,
		},
		{
			name:       "cookie without user id returns 401",
			sendCookie: true,
			body:       `["6qxTVvsy"]`,
			wantCode:   http.StatusUnauthorized,
		},
		{
			name:       "invalid JSON returns 400",
			sendCookie: true,
			cookieUser: "user-1",
			body:       `not json`,
			wantCode:   http.StatusBadRequest,
		},
		{
			name:       "service error returns 500",
			sendCookie: true,
			cookieUser: "user-1",
			body:       `["6qxTVvsy"]`,
			setup: func(m *mocks.Shortener) {
				m.EXPECT().Delete("user-1", []string{"6qxTVvsy"}).Return(io.ErrUnexpectedEOF)
			},
			wantCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.setup != nil {
				tt.setup(svc)
			}

			req := httptest.NewRequest(http.MethodDelete, "/api/user/urls", strings.NewReader(tt.body))
			if tt.sendCookie {
				s, err := auth.NewSigner("test-secret", time.Hour)
				require.NoError(t, err)
				c, err := s.Cookie(tt.cookieUser)
				require.NoError(t, err)
				req.AddCookie(c)
			}
			w := httptest.NewRecorder()

			s, err := auth.NewSigner("test-secret", time.Hour)
			require.NoError(t, err)
			newHandlerWithAuth(svc, s).ServeHTTP(w, req)

			assert.Equal(t, tt.wantCode, w.Code)
		})
	}
}

// --- GET /{id} deleted URL ---

func TestHandleResolve_DeletedURLReturnsGone(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Resolve("deleted1").Return("", repository.ErrGone)

	req := httptest.NewRequest(http.MethodGet, "/deleted1", nil)
	w := httptest.NewRecorder()

	newHandler(svc).ServeHTTP(w, req)

	assert.Equal(t, http.StatusGone, w.Code)
}

// --- options ---

func TestWithLoggerOption(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Resolve("abc").Return("https://example.com", nil)

	hlr := handler.New(svc, handler.WithLogger(zerolog.Nop()))
	req := httptest.NewRequest(http.MethodGet, "/abc", nil)
	w := httptest.NewRecorder()

	hlr.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
}

// --- GET /api/user/urls with invalid base URL ---

func TestHandleUserURLs_InvalidBaseURLReturns500(t *testing.T) {
	svc := mocks.NewShortener(t)
	s, err := auth.NewSigner("test-secret", time.Hour)
	require.NoError(t, err)
	c, err := s.Cookie("user-1")
	require.NoError(t, err)

	svc.EXPECT().ListByUser(mock.Anything, "user-1").Return([]model.URL{
		{Code: "abc123", Original: "https://one.example"},
	}, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/user/urls", nil)
	req.AddCookie(c)
	w := httptest.NewRecorder()

	handler.New(svc, handler.WithAuth(s), handler.WithBaseURL("http://%zz")).Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

var (
	statsTrustedClients = netip.MustParsePrefix("192.168.1.0/24")
	statsTrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
)

func statsRequest(remoteAddr string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/internal/stats", nil)
	req.RemoteAddr = remoteAddr
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req
}

func assertStatsResponse(t *testing.T, rec *httptest.ResponseRecorder, urls, users int) {
	t.Helper()
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var body struct {
		URLs  int `json:"urls"`
		Users int `json:"users"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, urls, body.URLs)
	assert.Equal(t, users, body.Users)
}

func TestInternalStats_PublicRouterHonorsTrustedProxy(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Stats(mock.Anything).Return(42, 7, nil)

	router := handler.New(svc,
		handler.WithTrustedSubnet(statsTrustedClients),
		handler.WithTrustedProxies(statsTrustedProxies),
	).Router()
	req := statsRequest("10.0.0.5:1234", map[string]string{"X-Real-IP": "192.168.1.10"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assertStatsResponse(t, w, 42, 7)
}

func TestInternalStats_PublicRouterIgnoresSpoofedHeader(t *testing.T) {
	svc := mocks.NewShortener(t)

	router := handler.New(svc,
		handler.WithTrustedSubnet(statsTrustedClients),
		handler.WithTrustedProxies(statsTrustedProxies),
	).Router()
	req := statsRequest("203.0.113.9:1234", map[string]string{"X-Real-IP": "192.168.1.10"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestInternalStats_DenyWhenSubnetEmpty(t *testing.T) {
	svc := mocks.NewShortener(t)

	router := handler.New(svc).InternalRouter()
	req := statsRequest("192.168.1.10:1234", map[string]string{"X-Real-IP": "192.168.1.10"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestInternalStats_DenyWithoutHeaderFromTrustedProxy(t *testing.T) {
	svc := mocks.NewShortener(t)

	router := handler.New(svc,
		handler.WithTrustedSubnet(statsTrustedClients),
		handler.WithTrustedProxies(statsTrustedProxies),
	).InternalRouter()
	req := statsRequest("10.0.0.5:1234", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestInternalStats_DenyOutsideSubnet(t *testing.T) {
	svc := mocks.NewShortener(t)

	router := handler.New(svc,
		handler.WithTrustedSubnet(statsTrustedClients),
		handler.WithTrustedProxies(statsTrustedProxies),
	).InternalRouter()
	req := statsRequest("10.0.0.5:1234", map[string]string{"X-Real-IP": "203.0.113.5"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestInternalStats_DenyInvalidIP(t *testing.T) {
	svc := mocks.NewShortener(t)

	router := handler.New(svc,
		handler.WithTrustedSubnet(statsTrustedClients),
		handler.WithTrustedProxies(statsTrustedProxies),
	).InternalRouter()
	req := statsRequest("10.0.0.5:1234", map[string]string{"X-Real-IP": "not-an-ip"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code)
}

func TestInternalStats_AllowDirectClientInsideSubnet(t *testing.T) {
	svc := mocks.NewShortener(t)
	svc.EXPECT().Stats(mock.Anything).Return(42, 7, nil)

	router := handler.New(svc, handler.WithTrustedSubnet(statsTrustedClients)).InternalRouter()
	req := statsRequest("192.168.1.10:1234", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assertStatsResponse(t, w, 42, 7)
}

func TestInternalStats_ForwardedFor(t *testing.T) {
	tests := []struct {
		name      string
		forwarded string
		recursive bool
		want      int
	}{
		{
			name:      "non-recursive uses rightmost",
			forwarded: "192.168.20.1, 192.168.1.10",
			recursive: false,
			want:      http.StatusOK,
		},
		{
			name:      "recursive skips trusted proxies",
			forwarded: "192.168.1.20, 10.0.0.7",
			recursive: true,
			want:      http.StatusOK,
		},
		{
			name:      "recursive all trusted falls back to leftmost",
			forwarded: "10.0.0.5, 10.0.0.6",
			recursive: true,
			want:      http.StatusForbidden,
		},
		{
			name:      "recursive rejects invalid entry",
			forwarded: "192.168.1.10, nope",
			recursive: true,
			want:      http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := mocks.NewShortener(t)
			if tt.want == http.StatusOK {
				svc.EXPECT().Stats(mock.Anything).Return(1, 2, nil)
			}

			router := handler.New(svc,
				handler.WithTrustedSubnet(statsTrustedClients),
				handler.WithTrustedProxies(statsTrustedProxies),
				handler.WithRealIPHeader("X-Forwarded-For"),
				handler.WithRealIPRecursive(tt.recursive),
			).InternalRouter()
			req := statsRequest("10.0.0.5:1234", map[string]string{"X-Forwarded-For": tt.forwarded})
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if tt.want == http.StatusOK {
				assertStatsResponse(t, w, 1, 2)
				return
			}
			assert.Equal(t, tt.want, w.Code)
		})
	}
}
