package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/voidrunr/go-url-shortener/api/shortener"
	"github.com/voidrunr/go-url-shortener/internal/audit"
	"github.com/voidrunr/go-url-shortener/internal/auth"
	"github.com/voidrunr/go-url-shortener/internal/config"
	"github.com/voidrunr/go-url-shortener/internal/grpcserver"
	"github.com/voidrunr/go-url-shortener/internal/handler"
	"github.com/voidrunr/go-url-shortener/internal/repository"
	"github.com/voidrunr/go-url-shortener/internal/service"
)

const (
	testSecret  = "test-secret"
	testBaseURL = "https://sho.rt"
)

type tlsTestServer struct {
	pool     *x509.CertPool
	serveErr <-chan error
	addr     string
}

func newTLSServer(t *testing.T) *tlsTestServer {
	t.Helper()

	svc := service.New(repository.NewMemory(), testBaseURL, 1)
	signer, err := auth.NewSigner(testSecret, time.Hour)
	require.NoError(t, err)
	verifier, err := auth.NewVerifier(testSecret)
	require.NoError(t, err)
	emitter := audit.NewEmitter()

	logger := zerolog.Nop()
	httpHandler := handler.New(svc,
		handler.WithAuth(signer),
		handler.WithBaseURL(testBaseURL),
		handler.WithLogger(logger),
		handler.WithAudit(emitter),
	).Router()

	grpcServer := grpc.NewServer(grpc.ChainUnaryInterceptor(
		grpcserver.UnaryLogger(logger),
		grpcserver.UnaryRecovery(logger),
	))
	pb.RegisterShortenerServiceServer(grpcServer, grpcserver.New(svc, signer, verifier, testBaseURL, emitter, logger))

	srv, err := newServer(config.Config{ServerAddress: "127.0.0.1:0", EnableHTTPS: true}, httpHandler, grpcServer)
	require.NoError(t, err)

	listener, err := net.Listen("tcp", srv.Addr)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(srv.TLSConfig.Certificates[0].Certificate[0])
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.ServeTLS(listener, "", "")
	}()

	server := &tlsTestServer{addr: listener.Addr().String(), pool: pool, serveErr: serveErr}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		shutdownServers(ctx, srv, grpcServer, zerolog.Nop())
		svc.Close()
		assert.NoError(t, emitter.Close())
		select {
		case err := <-serveErr:
			assert.ErrorIs(t, err, http.ErrServerClosed)
		case <-time.After(5 * time.Second):
			t.Error("TLS server did not stop")
		}
	})
	return server
}

func (s *tlsTestServer) httpClient(t *testing.T, h2 bool) *http.Client {
	t.Helper()

	tlsConfig := &tls.Config{RootCAs: s.pool}
	if !h2 {
		tlsConfig.NextProtos = []string{"http/1.1"}
	}
	transport := &http.Transport{
		TLSClientConfig:   tlsConfig,
		ForceAttemptHTTP2: h2,
	}
	t.Cleanup(transport.CloseIdleConnections)

	return &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *tlsTestServer) grpcClient(t *testing.T) pb.ShortenerServiceClient {
	t.Helper()

	conn, err := grpc.NewClient(s.addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: s.pool,
	})))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, conn.Close())
	})
	return pb.NewShortenerServiceClient(conn)
}

func TestServeTLS_HTTP(t *testing.T) {
	tests := []struct {
		name      string
		h2        bool
		wantProto int
	}{
		{name: "http2", h2: true, wantProto: 2},
		{name: "http1", h2: false, wantProto: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTLSServer(t)
			client := server.httpClient(t, tt.h2)
			originalURL := "https://example.org/article"

			body, err := json.Marshal(map[string]string{"url": originalURL})
			require.NoError(t, err)
			resp, err := client.Post("https://"+server.addr+"/api/shorten", "application/json", strings.NewReader(string(body)))
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.wantProto, resp.ProtoMajor)
			assert.Equal(t, http.StatusCreated, resp.StatusCode)
			var shortened struct {
				Result string `json:"result"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&shortened))
			assert.True(t, strings.HasPrefix(shortened.Result, testBaseURL+"/"))

			shortURL, err := neturl.Parse(shortened.Result)
			require.NoError(t, err)
			shortURL.Host = server.addr
			resp, err = client.Get(shortURL.String())
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tt.wantProto, resp.ProtoMajor)
			assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
			assert.Equal(t, originalURL, resp.Header.Get("Location"))
		})
	}
}

func TestServeTLS_GRPC(t *testing.T) {
	server := newTLSServer(t)
	client := server.grpcClient(t)

	signer, err := auth.NewSigner(testSecret, time.Hour)
	require.NoError(t, err)
	cookie, err := signer.Cookie("user-1")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(t.Context(), "authorization", cookie.Value), 5*time.Second)
	defer cancel()

	originalURL := "https://example.org/grpc"
	shortenResp, err := client.ShortenURL(ctx, &pb.URLShortenRequest{Url: originalURL})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(shortenResp.GetResult(), testBaseURL+"/"))

	shortURL, err := neturl.Parse(shortenResp.GetResult())
	require.NoError(t, err)
	expandResp, err := client.ExpandURL(ctx, &pb.URLExpandRequest{Id: strings.TrimPrefix(shortURL.Path, "/")})
	require.NoError(t, err)
	assert.Equal(t, originalURL, expandResp.GetResult())

	listResp, err := client.ListUserURLs(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, listResp.GetUrl(), 1)
	assert.Equal(t, originalURL, listResp.GetUrl()[0].GetOriginalUrl())

	_, err = client.ShortenURL(ctx, &pb.URLShortenRequest{})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestServeTLS_GRPCIssuesToken(t *testing.T) {
	server := newTLSServer(t)
	client := server.grpcClient(t)

	originalURL := "https://example.org/anonymous"
	shortenResp, err := client.ShortenURL(t.Context(), &pb.URLShortenRequest{Url: originalURL})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(shortenResp.GetResult(), testBaseURL+"/"))
	require.NotEmpty(t, shortenResp.GetToken())

	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(t.Context(), "authorization", shortenResp.GetToken()), 5*time.Second)
	defer cancel()
	listResp, err := client.ListUserURLs(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, listResp.GetUrl(), 1)
	assert.Equal(t, originalURL, listResp.GetUrl()[0].GetOriginalUrl())
	assert.Empty(t, listResp.GetToken())
}

func TestInternalServer(t *testing.T) {
	svc := service.New(repository.NewMemory(), testBaseURL, 1)
	t.Cleanup(svc.Close)

	hlr := handler.New(svc, handler.WithTrustedSubnet(netip.MustParsePrefix("127.0.0.1/32")))
	internalSrv := newInternalServer("127.0.0.1:0", hlr.InternalRouter())
	listener, err := net.Listen("tcp", internalSrv.Addr)
	require.NoError(t, err)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- internalSrv.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		assert.NoError(t, internalSrv.Shutdown(ctx))
		select {
		case serveErrValue := <-serveErr:
			assert.ErrorIs(t, serveErrValue, http.ErrServerClosed)
		case <-time.After(5 * time.Second):
			t.Error("internal server did not stop")
		}
	})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listener.Addr().String()+"/api/internal/stats", nil)
	require.NoError(t, err)
	req.Header.Set("X-Real-IP", "127.0.0.1")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	publicReq := httptest.NewRequest(http.MethodGet, "/api/internal/stats", nil)
	publicReq.Header.Set("X-Real-IP", "127.0.0.1")
	publicRec := httptest.NewRecorder()
	hlr.Router().ServeHTTP(publicRec, publicReq)
	assert.Equal(t, http.StatusNotFound, publicRec.Code)
}

type blockingGRPCServer struct {
	gracefulStarted chan struct{}
	gracefulRelease chan struct{}
	stopped         chan struct{}
}

func newBlockingGRPCServer(block bool) *blockingGRPCServer {
	server := &blockingGRPCServer{
		gracefulStarted: make(chan struct{}),
		gracefulRelease: make(chan struct{}),
		stopped:         make(chan struct{}),
	}
	if !block {
		close(server.gracefulRelease)
	}
	return server
}

func (s *blockingGRPCServer) GracefulStop() {
	close(s.gracefulStarted)
	<-s.gracefulRelease
}

func (s *blockingGRPCServer) Stop() {
	select {
	case <-s.stopped:
		return
	default:
	}
	close(s.stopped)
	close(s.gracefulRelease)
}

func TestShutdownServers(t *testing.T) {
	t.Run("graceful", func(t *testing.T) {
		grpcServer := newBlockingGRPCServer(false)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		shutdownServers(ctx, &http.Server{}, grpcServer, zerolog.Nop())

		select {
		case <-grpcServer.gracefulStarted:
		default:
			t.Fatal("GracefulStop was not called")
		}
		select {
		case <-grpcServer.stopped:
			t.Fatal("unexpected Stop call")
		default:
		}
	})

	t.Run("forced", func(t *testing.T) {
		grpcServer := newBlockingGRPCServer(true)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()

		done := make(chan struct{})
		go func() {
			shutdownServers(ctx, &http.Server{}, grpcServer, zerolog.Nop())
			close(done)
		}()

		select {
		case <-grpcServer.gracefulStarted:
		case <-time.After(time.Second):
			t.Fatal("GracefulStop was not called")
		}
		select {
		case <-done:
			t.Fatal("shutdownServers returned before the deadline")
		case <-ctx.Done():
		}
		select {
		case <-grpcServer.stopped:
		case <-time.After(time.Second):
			t.Fatal("Stop was not called")
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("shutdownServers did not return after Stop")
		}
	})
}
