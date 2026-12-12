package internal_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/gulmix/orders/internal"
	ordersv1 "github.com/gulmix/orders/internal/api/orders/v1"
	"github.com/gulmix/orders/internal/auth"
	grpcOrderCtrl "github.com/gulmix/orders/internal/controllers/grpc/order"
	healthController "github.com/gulmix/orders/internal/controllers/http/health"
	orderController "github.com/gulmix/orders/internal/controllers/http/order"
	orderRepo "github.com/gulmix/orders/internal/repositories/order"
	orderService "github.com/gulmix/orders/internal/services/order"
)

type fakeOIDCProvider struct {
	server    *httptest.Server
	issuer    string
	jwksHits  atomic.Int64
	mu        sync.RWMutex
	rsaKey    *rsa.PrivateKey
	rsaKID    string
	ecKey     *ecdsa.PrivateKey
	ecKID     string
	publishEC bool
}

func newFakeOIDCProvider(t *testing.T) *fakeOIDCProvider {
	t.Helper()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}

	p := &fakeOIDCProvider{
		rsaKey: rsaKey,
		rsaKID: "k1-rsa",
		ecKey:  ecKey,
		ecKID:  "k2-ec",
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":   p.issuer,
			"jwks_uri": p.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		p.jwksHits.Add(1)
		p.mu.RLock()
		defer p.mu.RUnlock()

		keys := []map[string]any{
			{
				"kty": "RSA",
				"kid": p.rsaKID,
				"use": "sig",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(p.rsaKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.rsaKey.E)).Bytes()),
			},
		}
		if p.publishEC {
			rawEC, _ := p.ecKey.PublicKey.Bytes()
			coordLen := (len(rawEC) - 1) / 2
			keys = append(keys, map[string]any{
				"kty": "EC",
				"kid": p.ecKID,
				"use": "sig",
				"alg": "ES256",
				"crv": "P-256",
				"x":   base64.RawURLEncoding.EncodeToString(rawEC[1 : 1+coordLen]),
				"y":   base64.RawURLEncoding.EncodeToString(rawEC[1+coordLen:]),
			})
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	})

	p.server = httptest.NewServer(mux)
	p.issuer = p.server.URL
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeOIDCProvider) signRS256(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = p.rsaKID
	signed, err := tok.SignedString(p.rsaKey)
	if err != nil {
		t.Fatalf("sign RS256: %v", err)
	}
	return signed
}

func (p *fakeOIDCProvider) signES256(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = p.ecKID
	signed, err := tok.SignedString(p.ecKey)
	if err != nil {
		t.Fatalf("sign ES256: %v", err)
	}
	return signed
}

func (p *fakeOIDCProvider) rsaPublicPEM(t *testing.T) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&p.rsaKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func TestOIDCAuth_TokenAttacksAndRotation(t *testing.T) {
	provider := newFakeOIDCProvider(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	verifier, err := auth.NewOIDCVerifier(auth.VerifierConfig{
		Issuer:             provider.issuer,
		Audience:           "orders",
		MinRefreshInterval: time.Minute,
		Clock:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOIDCVerifier: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	health := healthController.NewController()
	repo := orderRepo.NewRepository()
	svc := orderService.NewService(repo)
	httpCtrl := orderController.NewController(svc)
	app := internal.InitRoutes(logger, health, httpCtrl, verifier)

	doList := func(authHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/orders", nil)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	assert401 := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401. Body: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
	}

	t.Run("/healthz works without token", func(t *testing.T) {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /healthz without token: status = %d, want 200", rec.Code)
		}
	})

	t.Run("missing token -> 401", func(t *testing.T) {
		assert401(t, doList(""))
	})

	t.Run("alg: none -> 401", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "support",
			"exp":  now.Add(5 * time.Minute).Unix(),
		})
		raw, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("sign none: %v", err)
		}
		assert401(t, doList("Bearer "+raw))
	})

	t.Run("HS256 signed with RSA public key -> 401", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "support",
			"exp":  now.Add(5 * time.Minute).Unix(),
		})
		tok.Header["kid"] = provider.rsaKID
		raw, err := tok.SignedString(provider.rsaPublicPEM(t))
		if err != nil {
			t.Fatalf("sign HS256: %v", err)
		}
		assert401(t, doList("Bearer "+raw))
	})

	t.Run("expired token -> 401", func(t *testing.T) {
		raw := provider.signRS256(t, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "customer",
			"exp":  now.Add(-2 * time.Minute).Unix(),
		})
		assert401(t, doList("Bearer "+raw))
	})

	t.Run("missing exp claim -> 401", func(t *testing.T) {
		raw := provider.signRS256(t, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "customer",
		})
		assert401(t, doList("Bearer "+raw))
	})

	t.Run("wrong aud -> 401", func(t *testing.T) {
		raw := provider.signRS256(t, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "billing",
			"sub":  "cust_a",
			"role": "customer",
			"exp":  now.Add(5 * time.Minute).Unix(),
		})
		assert401(t, doList("Bearer "+raw))
	})

	t.Run("signed by unknown key -> 401", func(t *testing.T) {
		rogueKey, _ := rsa.GenerateKey(rand.Reader, 2048)
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "customer",
			"exp":  now.Add(5 * time.Minute).Unix(),
		})
		tok.Header["kid"] = provider.rsaKID
		raw, _ := tok.SignedString(rogueKey)
		assert401(t, doList("Bearer "+raw))
	})

	t.Run("valid token and JWKS rotation rate-limit (max 1 refresh/min)", func(t *testing.T) {
		validRSA := provider.signRS256(t, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "customer",
			"exp":  now.Add(10 * time.Minute).Unix(),
		})
		if rec := doList("Bearer " + validRSA); rec.Code != http.StatusOK {
			t.Fatalf("valid RS256 token failed: %d %s", rec.Code, rec.Body.String())
		}
		hitsBefore := provider.jwksHits.Load()

		// Провайдер выкатывает новый ключ k2-ec, но прошло только 10 секунд -> rate-limit не даёт долбить JWKS
		provider.mu.Lock()
		provider.publishEC = true
		provider.mu.Unlock()

		validEC := provider.signES256(t, jwt.MapClaims{
			"iss":  provider.issuer,
			"aud":  "orders",
			"sub":  "cust_a",
			"role": "customer",
			"exp":  now.Add(10 * time.Minute).Unix(),
		})
		now = now.Add(10 * time.Second)
		assert401(t, doList("Bearer "+validEC))
		if provider.jwksHits.Load() != hitsBefore {
			t.Errorf("JWKS refreshed too early: hits=%d, want %d", provider.jwksHits.Load(), hitsBefore)
		}

		// Прошла минута -> перечитываем JWKS и принимаем токен на новом ключе k2-ec
		now = now.Add(time.Minute)
		if rec := doList("Bearer " + validEC); rec.Code != http.StatusOK {
			t.Fatalf("rotated ES256 token failed after refresh interval: %d %s", rec.Code, rec.Body.String())
		}
		if provider.jwksHits.Load() != hitsBefore+1 {
			t.Errorf("expected exactly 1 JWKS refresh, got %d", provider.jwksHits.Load()-hitsBefore)
		}
	})
}

func TestResourceAuthorization_IDOR_Roles_And_IdempotencyScope(t *testing.T) {
	provider := newFakeOIDCProvider(t)
	now := time.Now().UTC()

	verifier, err := auth.NewOIDCVerifier(auth.VerifierConfig{
		Issuer:   provider.issuer,
		Audience: "orders",
		Clock:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOIDCVerifier: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	health := healthController.NewController()
	repo := orderRepo.NewRepository()
	svc := orderService.NewService(repo)
	httpCtrl := orderController.NewController(svc)
	app := internal.InitRoutes(logger, health, httpCtrl, verifier)

	// Поднимаем gRPC сервер с bufconn и теми же интерцепторами аутентификации
	lis := bufconn.Listen(1024 * 1024)
	grpcSrv := grpc.NewServer(
		grpc.UnaryInterceptor(auth.UnaryServerInterceptor(verifier)),
		grpc.StreamInterceptor(auth.StreamServerInterceptor(verifier)),
	)
	ordersv1.RegisterOrderServiceServer(grpcSrv, grpcOrderCtrl.NewController(svc))
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient("passthrough://bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	grpcClient := ordersv1.NewOrderServiceClient(conn)

	tokA := provider.signRS256(t, jwt.MapClaims{
		"iss":  provider.issuer,
		"aud":  "orders",
		"sub":  "cust_a",
		"role": "customer",
		"exp":  now.Add(10 * time.Minute).Unix(),
	})
	tokB := provider.signRS256(t, jwt.MapClaims{
		"iss":          provider.issuer,
		"aud":          "orders",
		"sub":          "cust_b",
		"realm_access": map[string]any{"roles": []string{"customer"}},
		"exp":          now.Add(10 * time.Minute).Unix(),
	})
	tokSupport := provider.signRS256(t, jwt.MapClaims{
		"iss":          provider.issuer,
		"aud":          "orders",
		"sub":          "sup_1",
		"realm_access": map[string]any{"roles": []string{"support"}},
		"exp":          now.Add(10 * time.Minute).Unix(),
	})

	postOrder := func(token, body, idemKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	// 1. customer A создаёт заказ на себя -> 201; с чужим customer_id -> 403
	recA := postOrder(tokA, `{"customer_id":"cust_a","items":[{"sku":"book","qty":1,"price_cents":100}]}`, "shared-idem-key")
	if recA.Code != http.StatusCreated {
		t.Fatalf("cust_a create own order: %d %s", recA.Code, recA.Body.String())
	}
	var ordA orderController.OrderResponse
	_ = json.Unmarshal(recA.Body.Bytes(), &ordA)

	recForbidden := postOrder(tokA, `{"customer_id":"cust_b","items":[{"sku":"book","qty":1,"price_cents":100}]}`, "")
	if recForbidden.Code != http.StatusForbidden {
		t.Fatalf("cust_a create for cust_b: status = %d, want 403", recForbidden.Code)
	}

	// 2. customer B создаёт заказ с ТЕМ ЖЕ Idempotency-Key -> отдельный заказ (ключи изолированы по пользователю!)
	recB := postOrder(tokB, `{"customer_id":"cust_b","items":[{"sku":"pen","qty":2,"price_cents":50}]}`, "shared-idem-key")
	if recB.Code != http.StatusCreated {
		t.Fatalf("cust_b create with same idempotency key: %d %s", recB.Code, recB.Body.String())
	}
	if recB.Header().Get("Idempotent-Replayed") != "" {
		t.Errorf("cust_b must NOT get replayed response from cust_a")
	}
	var ordB orderController.OrderResponse
	_ = json.Unmarshal(recB.Body.Bytes(), &ordB)
	if ordB.ID == ordA.ID {
		t.Fatalf("cust_b received cust_a's order ID %q", ordB.ID)
	}

	// 3. IDOR: customer A читает заказ customer B -> 404 (не 403!)
	reqIDOR := httptest.NewRequest(http.MethodGet, "/v1/orders/"+ordB.ID, nil)
	reqIDOR.Header.Set("Authorization", "Bearer "+tokA)
	recIDOR := httptest.NewRecorder()
	app.ServeHTTP(recIDOR, reqIDOR)
	if recIDOR.Code != http.StatusNotFound {
		t.Fatalf("IDOR read: status = %d, want 404", recIDOR.Code)
	}

	// 4. customer A листает список с ?customer_id=cust_b -> видит ТОЛЬКО свои заказы
	reqListA := httptest.NewRequest(http.MethodGet, "/v1/orders?customer_id=cust_b", nil)
	reqListA.Header.Set("Authorization", "Bearer "+tokA)
	recListA := httptest.NewRecorder()
	app.ServeHTTP(recListA, reqListA)
	if recListA.Code != http.StatusOK {
		t.Fatalf("cust_a list: %d %s", recListA.Code, recListA.Body.String())
	}
	var listA orderController.ListOrdersResponse
	_ = json.Unmarshal(recListA.Body.Bytes(), &listA)
	if len(listA.Data) != 1 || listA.Data[0].ID != ordA.ID {
		t.Fatalf("cust_a must see only own order %q, got %+v", ordA.ID, listA.Data)
	}

	// 5. support видит любые заказы и может менять статус через gRPC; customer получает PermissionDenied
	reqSupGet := httptest.NewRequest(http.MethodGet, "/v1/orders/"+ordB.ID, nil)
	reqSupGet.Header.Set("Authorization", "Bearer "+tokSupport)
	recSupGet := httptest.NewRecorder()
	app.ServeHTTP(recSupGet, reqSupGet)
	if recSupGet.Code != http.StatusOK {
		t.Fatalf("support GET cust_b order: status = %d, want 200", recSupGet.Code)
	}

	// gRPC без токена -> Unauthenticated
	_, err = grpcClient.GetOrder(context.Background(), &ordersv1.GetOrderRequest{Id: ordB.ID})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("gRPC without token: code = %v, want Unauthenticated", status.Code(err))
	}

	// gRPC customer пытается сменить статус -> PermissionDenied
	ctxA := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tokA))
	_, err = grpcClient.UpdateOrderStatus(ctxA, &ordersv1.UpdateOrderStatusRequest{
		Id:     ordA.ID,
		Status: ordersv1.OrderStatus_ORDER_STATUS_PAID,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("customer UpdateOrderStatus: code = %v, want PermissionDenied", status.Code(err))
	}

	// gRPC support меняет статус -> OK
	ctxSup := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tokSupport))
	updResp, err := grpcClient.UpdateOrderStatus(ctxSup, &ordersv1.UpdateOrderStatusRequest{
		Id:     ordA.ID,
		Status: ordersv1.OrderStatus_ORDER_STATUS_PAID,
	})
	if err != nil {
		t.Fatalf("support UpdateOrderStatus failed: %v", err)
	}
	if updResp.GetOrder().GetStatus() != ordersv1.OrderStatus_ORDER_STATUS_PAID {
		t.Errorf("got status %v, want PAID", updResp.GetOrder().GetStatus())
	}
}
