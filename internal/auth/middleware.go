package auth

import (
	"context"
	"net/http"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/gulmix/orders/internal/controllers/http/response"
)

// HTTPMiddleware проверяет заголовок Authorization: Bearer <token> на защищённых путях.
func HTTPMiddleware(verifier TokenVerifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawToken, ok := extractBearer(r.Header.Get("Authorization"))
		if !ok {
			writeUnauthorized(w, r, "missing bearer token")
			return
		}

		principal, err := verifier.Verify(r.Context(), rawToken)
		if err != nil {
			writeUnauthorized(w, r, "invalid or expired token")
			return
		}

		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
	})
}

func writeUnauthorized(w http.ResponseWriter, r *http.Request, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	response.Error(w, r, http.StatusUnauthorized, response.CodeUnauthorized, msg)
}

func extractBearer(header string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return "", false
	}
	return token, true
}

func isGRPCReflectionMethod(fullMethod string) bool {
	return strings.HasPrefix(fullMethod, "/grpc.reflection.")
}

func authenticateGRPCContext(ctx context.Context, verifier TokenVerifier) (context.Context, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing authorization metadata")
	}

	vals := md.Get("authorization")
	if len(vals) == 0 {
		return nil, status.Error(codes.Unauthenticated, "missing authorization token")
	}

	rawToken, ok := extractBearer(vals[0])
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "invalid authorization header format")
	}

	principal, err := verifier.Verify(ctx, rawToken)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid or expired token")
	}

	return WithPrincipal(ctx, principal), nil
}

// UnaryServerInterceptor проверяет Bearer-токен из метаданных authorization в gRPC.
func UnaryServerInterceptor(verifier TokenVerifier) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if isGRPCReflectionMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		authedCtx, err := authenticateGRPCContext(ctx, verifier)
		if err != nil {
			return nil, err
		}
		return handler(authedCtx, req)
	}
}

type authedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *authedServerStream) Context() context.Context {
	return s.ctx
}

// StreamServerInterceptor проверяет Bearer-токен для потоковых gRPC-вызовов (WatchOrder).
func StreamServerInterceptor(verifier TokenVerifier) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if isGRPCReflectionMethod(info.FullMethod) {
			return handler(srv, ss)
		}
		authedCtx, err := authenticateGRPCContext(ss.Context(), verifier)
		if err != nil {
			return err
		}
		return handler(srv, &authedServerStream{ServerStream: ss, ctx: authedCtx})
	}
}
