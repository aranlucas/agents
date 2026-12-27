package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/auth/authtest"
	"github.com/golang-jwt/jwt/v5"
)

func newTestVerifier(t *testing.T, server *authtest.Server) *Verifier {
	t.Helper()
	keys, err := NewKeySet(server.JWKSURL(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewVerifier(keys, Requirements{Issuer: authtest.Issuer, Audience: authtest.Audience, Scope: authtest.Scope})
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func TestVerifierAcceptsSharedAuthAccessToken(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := newTestVerifier(t, server)

	identity, err := verifier.Verify(t.Context(), server.Token(t, "user-a"))
	if err != nil {
		t.Fatal(err)
	}
	if identity != (Identity{Subject: "user-a", UserID: "user-a"}) {
		t.Fatalf("identity = %#v", identity)
	}

	// Without openid the shared auth sets aud to the resource alone.
	claims := authtest.Claims("user-a", time.Now())
	claims["aud"] = authtest.Audience
	claims["scope"] = authtest.Scope
	got, err := verifier.Claims(t.Context(), server.Sign(t, claims))
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "user-a" {
		t.Fatalf("claims = %#v", got)
	}
}

func TestVerifierRejectsInvalidAccessTokens(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := newTestVerifier(t, server)
	signingKey := authtest.Key(t, 0)
	otherKey := authtest.Key(t, 2)
	withClaims := func(change func(jwt.MapClaims)) string {
		claims := authtest.Claims("user-a", time.Now())
		change(claims)
		return server.Sign(t, claims)
	}
	withHeader := func(header map[string]any) string {
		return authtest.SignRS256(t, signingKey, header, authtest.Claims("user-a", time.Now()))
	}

	for name, token := range map[string]string{
		"empty":                "",
		"not a JWT":            "not-a-jwt",
		"oversized":            strings.Repeat("a", maximumTokenBytes+1),
		"wrong issuer":         withClaims(func(c jwt.MapClaims) { c["iss"] = "https://auth.other.test/api/auth" }),
		"missing issuer":       withClaims(func(c jwt.MapClaims) { delete(c, "iss") }),
		"wrong audience":       withClaims(func(c jwt.MapClaims) { c["aud"] = "https://ai-meal-planner-mcp.test/mcp" }),
		"userinfo audience":    withClaims(func(c jwt.MapClaims) { c["aud"] = authtest.Issuer + "/oauth2/userinfo" }),
		"missing audience":     withClaims(func(c jwt.MapClaims) { delete(c, "aud") }),
		"expired":              withClaims(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() }),
		"missing expiry":       withClaims(func(c jwt.MapClaims) { delete(c, "exp") }),
		"issued in the future": withClaims(func(c jwt.MapClaims) { c["iat"] = time.Now().Add(time.Hour).Unix() }),
		"not yet valid":        withClaims(func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(time.Hour).Unix() }),
		"missing scope":        withClaims(func(c jwt.MapClaims) { c["scope"] = "openid profile email offline_access" }),
		"scope prefix only":    withClaims(func(c jwt.MapClaims) { c["scope"] = authtest.Scope + "-extra" }),
		"no scope claim":       withClaims(func(c jwt.MapClaims) { delete(c, "scope") }),
		"missing subject":      withClaims(func(c jwt.MapClaims) { delete(c, "sub") }),
		"anonymous thread":     withClaims(func(c jwt.MapClaims) { c["sub"] = "anon:thread-123" }),
		"blank subject":        withClaims(func(c jwt.MapClaims) { c["sub"] = " " }),
		"oversized subject":    withClaims(func(c jwt.MapClaims) { c["sub"] = strings.Repeat("u", 257) }),
		"sender-constrained":   withClaims(func(c jwt.MapClaims) { c["cnf"] = map[string]any{"jkt": "thumbprint"} }),
		"bad signature":        authtest.SignRS256(t, otherKey, map[string]any{"kid": "key-0", "typ": "at+jwt"}, authtest.Claims("user-a", time.Now())),
		"ID token type":        withHeader(map[string]any{"kid": "key-0", "typ": "JWT"}),
		"missing type":         withHeader(map[string]any{"kid": "key-0"}),
		"missing key ID":       withHeader(map[string]any{"typ": "at+jwt"}),
		"unsigned":             unsignedToken(t),
		"HMAC with public key": hmacWithPublicKey(t, &signingKey.PublicKey),
	} {
		t.Run(name, func(t *testing.T) {
			if identity, err := verifier.Verify(t.Context(), token); err == nil {
				t.Fatalf("invalid token accepted as %#v", identity)
			}
		})
	}
}

func TestVerifierAcceptsMediaTypeSpellingOfAccessTokenType(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := newTestVerifier(t, server)
	token := authtest.SignRS256(t, authtest.Key(t, 0), map[string]any{"kid": "key-0", "typ": "application/AT+JWT"}, authtest.Claims("user-a", time.Now()))
	if _, err := verifier.Verify(t.Context(), token); err != nil {
		t.Fatal(err)
	}
}

func TestVerifierChecksTheConfiguredResource(t *testing.T) {
	server := authtest.NewServer(t)
	keys, err := NewKeySet(server.JWKSURL(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	shopping, err := NewVerifier(keys, Requirements{Issuer: authtest.Issuer, Audience: "https://shopping.test/mcp", Scope: "mcp:tools"})
	if err != nil {
		t.Fatal(err)
	}
	// A gateway token must never pass as a token for another resource.
	if _, err := shopping.Claims(t.Context(), server.Token(t, "user-a")); err == nil {
		t.Fatal("gateway token accepted for the shopping resource")
	}
	claims := authtest.Claims("user-a", time.Now())
	claims["aud"] = "https://shopping.test/mcp"
	claims["scope"] = "mcp:tools offline_access"
	got, err := shopping.Claims(t.Context(), server.Sign(t, claims))
	if err != nil || got.Subject != "user-a" {
		t.Fatalf("claims = %#v, %v", got, err)
	}
}

func TestNewVerifierRequiresEveryCheck(t *testing.T) {
	server := authtest.NewServer(t)
	keys, err := NewKeySet(server.JWKSURL(), server.Client())
	if err != nil {
		t.Fatal(err)
	}
	valid := Requirements{Issuer: authtest.Issuer, Audience: authtest.Audience, Scope: authtest.Scope}
	for name, requirements := range map[string]Requirements{
		"issuer":   {Audience: valid.Audience, Scope: valid.Scope},
		"audience": {Issuer: valid.Issuer, Scope: valid.Scope},
		"scope":    {Issuer: valid.Issuer, Audience: valid.Audience},
	} {
		if _, err := NewVerifier(keys, requirements); err == nil {
			t.Errorf("verifier without %s was built", name)
		}
	}
	if _, err := NewVerifier(nil, valid); err == nil {
		t.Error("verifier without keys was built")
	}
}

func TestKeySetCachesKeysAndFollowsRotation(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := newTestVerifier(t, server)
	now := time.Now()
	verifier.keys.now = func() time.Time { return now }

	for range 2 {
		if _, err := verifier.Verify(t.Context(), server.Token(t, "user-a")); err != nil {
			t.Fatal(err)
		}
	}
	if server.Requests() != 1 {
		t.Fatalf("JWKS requests = %d, want one cached fetch", server.Requests())
	}

	server.Rotate(t)
	rotated := server.Token(t, "user-a")
	// An unknown kid is attacker-controlled before the signature is checked,
	// so it cannot force a refetch more than once per interval.
	if _, err := verifier.Verify(t.Context(), rotated); err == nil {
		t.Fatal("token signed by an unpublished key accepted")
	}
	if server.Requests() != 1 {
		t.Fatalf("JWKS requests = %d, want no refetch inside the interval", server.Requests())
	}
	now = now.Add(forcedRefreshInterval)
	if _, err := verifier.Verify(t.Context(), rotated); err != nil {
		t.Fatalf("rotated key not picked up: %v", err)
	}
	if server.Requests() != 2 {
		t.Fatalf("JWKS requests = %d, want one refetch", server.Requests())
	}
}

func TestKeySetSkipsKeysItCannotUseSafely(t *testing.T) {
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	strong := authtest.Key(t, 0)
	encryption := authtest.JWK("encryption", &strong.PublicKey)
	encryption["use"] = "enc"
	other := authtest.JWK("other-alg", &strong.PublicKey)
	other["alg"] = "RS512"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.MarshalWrite(w, map[string]any{"keys": []any{
			authtest.JWK("weak", &weak.PublicKey),
			encryption,
			other,
			map[string]any{"kty": "EC", "kid": "ec", "crv": "P-256", "x": "AA", "y": "AA"},
			map[string]any{"kty": "RSA", "kid": "broken", "n": "!!", "e": "AQAB"},
		}})
	}))
	t.Cleanup(server.Close)
	keys, err := NewKeySet(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, kid := range []string{"weak", "encryption", "other-alg", "ec", "broken"} {
		if _, err := keys.key(t.Context(), kid); err == nil {
			t.Errorf("key %q was usable", kid)
		}
	}
}

func TestNewKeySetRequiresHTTPSOutsideLoopback(t *testing.T) {
	for _, raw := range []string{"", "http://auth.example.com/api/auth/jwks", "ftp://auth.example.com/jwks", "https:///jwks"} {
		if _, err := NewKeySet(raw, nil); err == nil {
			t.Errorf("JWKS URL %q accepted", raw)
		}
	}
	for _, raw := range []string{"https://auth.example.com/api/auth/jwks", "http://127.0.0.1:8787/api/auth/jwks", "http://localhost:8787/api/auth/jwks"} {
		if _, err := NewKeySet(raw, nil); err != nil {
			t.Errorf("JWKS URL %q rejected: %v", raw, err)
		}
	}
}

func TestLegacyUserIDsKeepRowsKeyedByClerkUserIDs(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := WithLegacyUserIDs(newTestVerifier(t, server), map[string]string{"user-a": "user_2legacyClerkID"})

	mapped, err := verifier.Verify(t.Context(), server.Token(t, "user-a"))
	if err != nil {
		t.Fatal(err)
	}
	if mapped != (Identity{Subject: "user-a", UserID: "user_2legacyClerkID"}) {
		t.Fatalf("mapped identity = %#v", mapped)
	}
	unmapped, err := verifier.Verify(t.Context(), server.Token(t, "user-b"))
	if err != nil {
		t.Fatal(err)
	}
	if unmapped != (Identity{Subject: "user-b", UserID: "user-b"}) {
		t.Fatalf("unmapped identity = %#v", unmapped)
	}
	if _, err := verifier.Verify(t.Context(), "not-a-jwt"); err == nil {
		t.Fatal("mapping accepted an invalid token")
	}
}

func unsignedToken(t *testing.T) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodNone, authtest.Claims("user-a", time.Now()))
	token.Header["kid"] = "key-0"
	token.Header["typ"] = "at+jwt"
	signed, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// hmacWithPublicKey forges the classic algorithm-confusion token: HS256 keyed
// with the RSA public key's bytes.
func hmacWithPublicKey(t *testing.T, key *rsa.PublicKey) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, authtest.Claims("user-a", time.Now()))
	token.Header["kid"] = "key-0"
	token.Header["typ"] = "at+jwt"
	signed, err := token.SignedString(key.N.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestRejectRS384WithTrustedRSAKey(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := newTestVerifier(t, server)
	token := jwt.NewWithClaims(jwt.SigningMethodRS384, authtest.Claims("user-a", time.Now()))
	token.Header["kid"] = "key-0"
	token.Header["typ"] = "at+jwt"
	raw, err := token.SignedString(authtest.Key(t, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = verifier.Verify(t.Context(), raw); err == nil {
		t.Fatal("accepted RS384")
	}
}

func TestKeySetBacksOffAfterAFailedFetch(t *testing.T) {
	var requests atomic.Int32
	var down atomic.Bool
	down.Store(true)
	strong := authtest.Key(t, 0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.MarshalWrite(w, map[string]any{"keys": []any{authtest.JWK("live", &strong.PublicKey)}})
	}))
	t.Cleanup(server.Close)
	keys, err := NewKeySet(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	keys.now = func() time.Time { return now }

	for range 5 {
		if _, err := keys.key(t.Context(), "live"); err == nil {
			t.Fatal("key returned while the key service is down")
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("JWKS requests during the outage = %d, want 1", got)
	}

	now = now.Add(failedRefreshBackoff)
	if _, err := keys.key(t.Context(), "live"); err == nil {
		t.Fatal("key returned while the key service is down")
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("JWKS requests after the backoff = %d, want one retry", got)
	}

	down.Store(false)
	now = now.Add(failedRefreshBackoff)
	if _, err := keys.key(t.Context(), "live"); err != nil {
		t.Fatalf("key not fetched after recovery: %v", err)
	}
}

func TestKeySetCoalescesConcurrentFetches(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	keys, err := NewKeySet(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { _, _ = keys.key(context.Background(), "live") })
	}
	wg.Wait()
	if got := requests.Load(); got != 1 {
		t.Fatalf("JWKS requests from 20 concurrent validations = %d, want 1", got)
	}
}
