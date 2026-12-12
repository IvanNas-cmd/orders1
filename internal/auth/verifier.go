package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	defaultAudience           = "orders"
	defaultLeeway             = 30 * time.Second
	maxLeeway                 = time.Minute
	defaultMinRefreshInterval = time.Minute
	defaultHTTPTimeout        = 5 * time.Second
	maxDiscoveryBodyBytes     = 1 << 20 // 1 MB
)

var (
	ErrInvalidToken = errors.New("invalid token")
	ErrUnknownKID   = errors.New("unknown key id")
)

// TokenVerifier проверяет raw Bearer token и возвращает Principal.
type TokenVerifier interface {
	Verify(ctx context.Context, rawToken string) (Principal, error)
}

// VerifierConfig задаёт параметры OIDC/JWT верификатора.
type VerifierConfig struct {
	Issuer             string
	DiscoveryURL       string // опционально: внутренний URL провайдера (например, http://keycloak:8080/realms/orders)
	Audience           string
	AllowedAlgs        []string
	Leeway             time.Duration
	MinRefreshInterval time.Duration
	HTTPClient         *http.Client
	Clock              func() time.Time
}

// OIDCVerifier проверяет JWT по ключам из JWKS, полученным через OIDC discovery.
type OIDCVerifier struct {
	issuer             string
	discoveryURL       string
	audience           string
	allowedAlgs        []string
	leeway             time.Duration
	minRefreshInterval time.Duration
	httpClient         *http.Client
	clock              func() time.Time

	mu          sync.RWMutex
	jwksURI     string
	keys        map[string]crypto.PublicKey
	lastRefresh time.Time
}

// NewOIDCVerifier создаёт верификатор OIDC-токенов.
func NewOIDCVerifier(cfg VerifierConfig) (*OIDCVerifier, error) {
	if strings.TrimSpace(cfg.Issuer) == "" {
		return nil, errors.New("OIDC issuer is required")
	}

	discoveryURL := strings.TrimRight(cfg.DiscoveryURL, "/")
	issuer := strings.TrimRight(cfg.Issuer, "/")
	if discoveryURL == "" {
		discoveryURL = issuer
	}

	audience := cfg.Audience
	if audience == "" {
		audience = defaultAudience
	}

	allowedAlgs := cfg.AllowedAlgs
	if len(allowedAlgs) == 0 {
		allowedAlgs = []string{"RS256", "ES256"}
	}

	leeway := cfg.Leeway
	if leeway <= 0 {
		leeway = defaultLeeway
	}
	if leeway > maxLeeway {
		leeway = maxLeeway
	}

	minRefresh := cfg.MinRefreshInterval
	if minRefresh <= 0 {
		minRefresh = defaultMinRefreshInterval
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}

	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}

	return &OIDCVerifier{
		issuer:             issuer,
		discoveryURL:       discoveryURL,
		audience:           audience,
		allowedAlgs:        allowedAlgs,
		leeway:             leeway,
		minRefreshInterval: minRefresh,
		httpClient:         client,
		clock:              clock,
		keys:               make(map[string]crypto.PublicKey),
	}, nil
}

type tokenClaims struct {
	jwt.RegisteredClaims
	Role        string `json:"role,omitempty"`
	RealmAccess struct {
		Roles []string `json:"roles"`
	} `json:"realm_access,omitempty"`
}

// Verify проверяет подпись, алгоритм, iss, aud, exp, nbf и извлекает Principal.
func (v *OIDCVerifier) Verify(ctx context.Context, rawToken string) (Principal, error) {
	if strings.TrimSpace(rawToken) == "" {
		return Principal{}, ErrInvalidToken
	}

	var claims tokenClaims
	keyFunc := func(tok *jwt.Token) (any, error) {
		kid, _ := tok.Header["kid"].(string)
		if kid == "" {
			return nil, fmt.Errorf("%w: missing kid header", ErrInvalidToken)
		}
		return v.resolveKey(ctx, kid)
	}

	parsed, err := jwt.ParseWithClaims(
		rawToken,
		&claims,
		keyFunc,
		jwt.WithValidMethods(v.allowedAlgs),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(v.leeway),
		jwt.WithTimeFunc(v.clock),
	)
	if err != nil || !parsed.Valid {
		return Principal{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}

	if claims.Subject == "" {
		return Principal{}, fmt.Errorf("%w: missing sub claim", ErrInvalidToken)
	}

	role, ok := extractRole(claims)
	if !ok {
		return Principal{}, fmt.Errorf("%w: unsupported or missing role", ErrInvalidToken)
	}

	return Principal{
		Subject: claims.Subject,
		Role:    role,
	}, nil
}

func extractRole(c tokenClaims) (Role, bool) {
	switch Role(c.Role) {
	case RoleSupport:
		return RoleSupport, true
	case RoleCustomer:
		return RoleCustomer, true
	}

	hasCustomer := false
	for _, r := range c.RealmAccess.Roles {
		if r == string(RoleSupport) {
			return RoleSupport, true
		}
		if r == string(RoleCustomer) {
			hasCustomer = true
		}
	}
	if hasCustomer {
		return RoleCustomer, true
	}
	return "", false
}

func (v *OIDCVerifier) resolveKey(ctx context.Context, kid string) (crypto.PublicKey, error) {
	v.mu.RLock()
	key, ok := v.keys[kid]
	v.mu.RUnlock()
	if ok {
		return key, nil
	}

	if err := v.refreshJWKS(ctx); err != nil {
		return nil, err
	}

	v.mu.RLock()
	key, ok = v.keys[kid]
	v.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownKID, kid)
	}
	return key, nil
}

// refreshJWKS перечитывает JWKS не чаще одного раза в minRefreshInterval.
func (v *OIDCVerifier) refreshJWKS(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	now := v.clock()
	if !v.lastRefresh.IsZero() && now.Sub(v.lastRefresh) < v.minRefreshInterval {
		return nil
	}

	if v.jwksURI == "" {
		uri, err := v.discoverJWKSURI(ctx)
		if err != nil {
			return err
		}
		v.jwksURI = uri
	}

	keys, err := v.fetchJWKS(ctx, v.jwksURI)
	if err != nil {
		return err
	}

	v.keys = keys
	v.lastRefresh = now
	return nil
}

type oidcDiscoveryDoc struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

func (v *OIDCVerifier) discoverJWKSURI(ctx context.Context) (string, error) {
	wellKnown := v.discoveryURL + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return "", fmt.Errorf("create discovery request: %w", err)
	}

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch oidc discovery: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oidc discovery returned status %d", resp.StatusCode)
	}

	var doc oidcDiscoveryDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDiscoveryBodyBytes)).Decode(&doc); err != nil {
		return "", fmt.Errorf("decode oidc discovery: %w", err)
	}
	if doc.JWKSURI == "" {
		return "", errors.New("oidc discovery missing jwks_uri")
	}

	// Если сервис работает внутри compose, jwks_uri может содержать внешний hostname (issuer).
	// Подменяем префикс на внутренний discoveryURL, чтобы контейнер достучался до провайдера.
	jwksURI := doc.JWKSURI
	if v.discoveryURL != v.issuer && strings.HasPrefix(jwksURI, v.issuer) {
		jwksURI = v.discoveryURL + strings.TrimPrefix(jwksURI, v.issuer)
	}

	return jwksURI, nil
}

type jwkSet struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (v *OIDCVerifier) fetchJWKS(ctx context.Context, uri string) (map[string]crypto.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, fmt.Errorf("create jwks request: %w", err)
	}

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch jwks: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks endpoint returned status %d", resp.StatusCode)
	}

	var set jwkSet
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDiscoveryBodyBytes)).Decode(&set); err != nil {
		return nil, fmt.Errorf("decode jwks: %w", err)
	}

	keys := make(map[string]crypto.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kid == "" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		pub, err := parseJWKPublicKey(k)
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}

	return keys, nil
}

func parseJWKPublicKey(k jwkKey) (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, err
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, err
		}
		eInt := 0
		for _, b := range eBytes {
			eInt = eInt<<8 + int(b)
		}
		if eInt <= 0 {
			return nil, errors.New("invalid RSA exponent")
		}
		return &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: eInt,
		}, nil

	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		default:
			return nil, fmt.Errorf("unsupported EC curve: %s", k.Crv)
		}
		xBytes, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, err
		}
		yBytes, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, err
		}
		byteLen := (curve.Params().BitSize + 7) / 8
		if len(xBytes) > byteLen || len(yBytes) > byteLen {
			return nil, errors.New("invalid EC coordinate length")
		}
		uncompressed := make([]byte, 1+2*byteLen)
		uncompressed[0] = 0x04
		copy(uncompressed[1+byteLen-len(xBytes):1+byteLen], xBytes)
		copy(uncompressed[1+2*byteLen-len(yBytes):], yBytes)
		return ecdsa.ParseUncompressedPublicKey(curve, uncompressed)

	default:
		return nil, fmt.Errorf("unsupported kty: %s", k.Kty)
	}
}
