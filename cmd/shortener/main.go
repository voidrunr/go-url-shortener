package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc"

	pb "github.com/voidrunr/go-url-shortener/api/shortener"
	"github.com/voidrunr/go-url-shortener/internal/audit"
	"github.com/voidrunr/go-url-shortener/internal/auth"
	"github.com/voidrunr/go-url-shortener/internal/config"
	"github.com/voidrunr/go-url-shortener/internal/database"
	"github.com/voidrunr/go-url-shortener/internal/database/migrations"
	"github.com/voidrunr/go-url-shortener/internal/grpcserver"
	"github.com/voidrunr/go-url-shortener/internal/handler"
	"github.com/voidrunr/go-url-shortener/internal/repository"
	"github.com/voidrunr/go-url-shortener/internal/service"
	"github.com/voidrunr/go-url-shortener/internal/tlscert"
)

var buildVersion = "N/A"
var buildDate = "N/A"
var buildCommit = "N/A"

const (
	shutdownTimeout   = 10 * time.Second
	readHeaderTimeout = 5 * time.Second
	idleTimeout       = 60 * time.Second
)

func main() {
	fmt.Printf("Build version: %s\n", buildVersion)
	fmt.Printf("Build date: %s\n", buildDate)
	fmt.Printf("Build commit: %s\n", buildCommit)

	log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stdout})

	cfg, err := config.Parse()
	if err != nil {
		log.Fatal().Err(err).Msg("invalid configuration")
	}
	if cfg.InternalAddress == "" {
		log.Fatal().Msg("internal address is empty")
	}

	signer, err := auth.NewSigner(cfg.SecretKey, cfg.TokenTTL)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid auth configuration")
	}
	verifier, err := auth.NewVerifier(cfg.SecretKey)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid auth configuration")
	}

	repo, db, err := buildRepository(cfg)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to create repository")
	}

	svc := service.New(repo, cfg.BaseURL, cfg.CollisionRetries)

	emitter := audit.NewEmitter()
	if cfg.AuditFile != "" {
		emitter.Subscribe(audit.NewFileSink(cfg.AuditFile))
	}
	if cfg.AuditURL != "" {
		emitter.Subscribe(audit.NewHTTPSink(cfg.AuditURL))
	}

	opts := []handler.Option{
		handler.WithAuth(signer),
		handler.WithBaseURL(cfg.BaseURL),
		handler.WithLogger(log.Logger),
		handler.WithAudit(emitter),
	}
	if cfg.TrustedSubnet != "" {
		trustedSubnet, parseErr := netip.ParsePrefix(cfg.TrustedSubnet)
		if parseErr != nil {
			log.Fatal().Err(parseErr).Msg("invalid trusted subnet configuration")
		}
		opts = append(opts, handler.WithTrustedSubnet(trustedSubnet))
	}
	if cfg.TrustedProxies != "" {
		trustedProxies, parseErr := parsePrefixes(cfg.TrustedProxies)
		if parseErr != nil {
			log.Fatal().Err(parseErr).Msg("invalid trusted proxies configuration")
		}
		opts = append(opts, handler.WithTrustedProxies(trustedProxies))
	}
	realIPHeader, err := normalizeRealIPHeader(cfg.RealIPHeader)
	if err != nil {
		log.Fatal().Err(err).Msg("invalid real IP header configuration")
	}
	opts = append(opts, handler.WithRealIPHeader(realIPHeader), handler.WithRealIPRecursive(cfg.RealIPRecursive))
	if db != nil {
		opts = append(opts, handler.WithPinger(db))
	}
	hlr := handler.New(svc, opts...)

	var pprofSrv *http.Server
	if cfg.PprofAddress != "" {
		pprofSrv = &http.Server{
			Addr:              cfg.PprofAddress,
			ReadHeaderTimeout: readHeaderTimeout,
			IdleTimeout:       idleTimeout,
		}
		log.Info().Str("address", cfg.PprofAddress).Msg("pprof server")
		go func() {
			if listenErr := pprofSrv.ListenAndServe(); listenErr != nil && listenErr != http.ErrServerClosed {
				log.Error().Err(listenErr).Msg("pprof server error")
			}
		}()
	}

	grpcServer := grpc.NewServer(grpc.ChainUnaryInterceptor(
		grpcserver.UnaryLogger(log.Logger),
		grpcserver.UnaryRecovery(log.Logger),
	))
	pb.RegisterShortenerServiceServer(grpcServer, grpcserver.New(svc, signer, verifier, cfg.BaseURL, emitter, log.Logger))

	srv, err := newServer(cfg, hlr.Router(), grpcServer)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to configure server")
	}
	internalSrv := newInternalServer(cfg.InternalAddress, hlr.InternalRouter())

	listener, err := net.Listen("tcp", cfg.ServerAddress)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to listen")
	}
	internalListener, err := net.Listen("tcp", internalSrv.Addr)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to listen on internal address")
	}

	serveErr := make(chan error, 2)
	go func() {
		if cfg.EnableHTTPS {
			log.Info().Str("address", cfg.ServerAddress).Msg("serving https")
			serveErr <- fmt.Errorf("server: %w", srv.ServeTLS(listener, "", ""))
			return
		}
		log.Info().Str("address", cfg.ServerAddress).Msg("serving http")
		serveErr <- fmt.Errorf("server: %w", srv.Serve(listener))
	}()
	go func() {
		log.Info().Str("address", internalSrv.Addr).Msg("serving internal stats")
		serveErr <- fmt.Errorf("internal server: %w", internalSrv.Serve(internalListener))
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)

	shutdown := make(chan os.Signal, 1)
	go func() {
		shutdown <- <-quit
		forceExit(<-quit)
	}()

	remaining := 2
	var serveFailure error
	select {
	case sig := <-shutdown:
		log.Info().Str("signal", sig.String()).Msg("shutting down")
	case err := <-serveErr:
		remaining--
		if !expectedServeError(err) {
			serveFailure = err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	internalDone := make(chan struct{})
	go func() {
		defer close(internalDone)
		if err := internalSrv.Shutdown(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("internal server shutdown timed out, forcing close")
			_ = internalSrv.Close()
		}
	}()
	shutdownServers(shutdownCtx, srv, grpcServer, log.Logger)
	<-internalDone
	for remaining > 0 {
		err := <-serveErr
		remaining--
		if !expectedServeError(err) {
			log.Error().Err(err).Msg("server error")
			if serveFailure == nil {
				serveFailure = err
			}
		}
	}

	svc.Close()
	if closeErr := emitter.Close(); closeErr != nil {
		log.Error().Err(closeErr).Msg("failed to close audit emitter")
	}
	if db != nil {
		if closeErr := db.Close(); closeErr != nil {
			log.Error().Err(closeErr).Msg("failed to close database")
		}
	}
	if pprofSrv != nil {
		pprofCtx, cancelPprof := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancelPprof()
		if err := pprofSrv.Shutdown(pprofCtx); err != nil {
			log.Error().Err(err).Msg("pprof server shutdown timed out, forcing close")
			_ = pprofSrv.Close()
		}
	}
	if serveFailure != nil {
		log.Fatal().Err(serveFailure).Msg("server error")
	}

	log.Info().Msg("serving stopped")
}

func newInternalServer(address string, httpHandler http.Handler) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           httpHandler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
}

func newServer(cfg config.Config, httpHandler http.Handler, grpcServer *grpc.Server) (*http.Server, error) {
	srv := &http.Server{
		Addr:              cfg.ServerAddress,
		Handler:           protocolHandler(httpHandler, grpcServer),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
	if !cfg.EnableHTTPS {
		protocols := new(http.Protocols)
		protocols.SetHTTP1(true)
		protocols.SetUnencryptedHTTP2(true)
		srv.Protocols = protocols
	}
	if cfg.EnableHTTPS {
		cert, err := tlscert.SelfSignedCertificate()
		if err != nil {
			return nil, fmt.Errorf("self-signed certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"h2", "http/1.1"},
		}
	}
	return srv, nil
}

func protocolHandler(httpHandler http.Handler, grpcServer *grpc.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}
		httpHandler.ServeHTTP(w, r)
	})
}

func expectedServeError(err error) bool {
	return err == nil ||
		errors.Is(err, http.ErrServerClosed) ||
		errors.Is(err, net.ErrClosed)
}

type grpcShutdowner interface {
	GracefulStop()
	Stop()
}

func shutdownServers(ctx context.Context, srv *http.Server, grpc grpcShutdowner, logger zerolog.Logger) {
	gracefulDone := make(chan struct{})
	go func() {
		grpc.GracefulStop()
		close(gracefulDone)
	}()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Error().Err(err).Msg("graceful http shutdown timed out, forcing close")
		_ = srv.Close()
	}

	select {
	case <-gracefulDone:
	case <-ctx.Done():
		logger.Warn().Err(ctx.Err()).Msg("graceful grpc shutdown timed out, forcing stop")
		grpc.Stop()
		<-gracefulDone
	}
}

func forceExit(sig os.Signal) {
	log.Warn().Str("signal", sig.String()).Msg("second signal, forcing exit")
	signum, ok := sig.(syscall.Signal)
	if !ok {
		signum = syscall.SIGTERM
	}
	os.Exit(128 + int(signum))
}

func parsePrefixes(raw string) ([]netip.Prefix, error) {
	parts := strings.Split(raw, ",")
	prefixes := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("parse prefix %q: %w", part, err)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

func normalizeRealIPHeader(header string) (string, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "X-Real-IP", nil
	}
	switch {
	case strings.EqualFold(header, "X-Real-IP"):
		return "X-Real-IP", nil
	case strings.EqualFold(header, "X-Forwarded-For"):
		return "X-Forwarded-For", nil
	default:
		return "", fmt.Errorf("unsupported header %q", header)
	}
}

func buildRepository(cfg config.Config) (repository.Repository, *sql.DB, error) {
	switch {
	case cfg.DatabaseDSN != "":
		db, err := database.Open(cfg.DatabaseDSN)
		if err != nil {
			return nil, nil, err
		}

		if err := migrations.Up(db); err != nil {
			db.Close()
			return nil, nil, err
		}

		return repository.NewPostgres(db), db, nil

	case cfg.FileStoragePath != "":
		repo, err := repository.NewFile(cfg.FileStoragePath)
		if err != nil {
			return nil, nil, err
		}
		return repo, nil, nil

	default:
		return repository.NewMemory(), nil, nil
	}
}
