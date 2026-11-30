package grpcserver

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc/metadata"

	"github.com/voidrunr/go-url-shortener/internal/auth"
)

var (
	errNoSigner     = errors.New("gRPC signer is not configured")
	errEmptySubject = errors.New("token subject is empty")
)

func tokenFromContext(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	values := md.Get("authorization")
	if len(values) == 0 {
		return ""
	}
	token := strings.TrimSpace(values[0])
	if len(token) >= 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	return token
}

func (s *Server) verifiedUserID(ctx context.Context) (string, error) {
	token := tokenFromContext(ctx)
	if token == "" || s.verifier == nil {
		return "", auth.ErrInvalid
	}
	userID, err := s.verifier.VerifyToken(token)
	if err != nil {
		return "", err
	}
	if userID == "" {
		return "", errEmptySubject
	}
	return userID, nil
}

func (s *Server) verifiedUserFromContext(ctx context.Context) (string, bool) {
	userID, err := s.verifiedUserID(ctx)
	return userID, err == nil
}

func (s *Server) ownerFromContext(ctx context.Context) (string, string, error) {
	userID, err := s.verifiedUserID(ctx)
	if err == nil {
		return userID, "", nil
	}
	if errors.Is(err, errEmptySubject) {
		return "", "", err
	}
	if s.signer == nil {
		return "", "", errNoSigner
	}
	userID, err = auth.NewUserID()
	if err != nil {
		return "", "", err
	}
	token, err := s.signer.Token(userID)
	if err != nil {
		return "", "", err
	}
	return userID, token, nil
}
