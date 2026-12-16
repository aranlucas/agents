// Package authtest issues access tokens shaped like the shared auth's from an
// in-process JWKS endpoint, with keys generated for the test run. Tests never
// call the real authorization server.
package authtest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	json "encoding/json/v2"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The issuer, audience and scope a valid test token carries.
const (
	Issuer   = "https://auth.test/api/auth"
	Audience = "https://agents.test"
	Scope    = "agents:access"
)

// Generating RSA keys is slow, so every test in a package shares this pool.
var keyPool = [3]func() (*rsa.PrivateKey, error){
	sync.OnceValues(generateKey), sync.OnceValues(generateKey), sync.OnceValues(generateKey),
}

func generateKey() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) }

// Key returns the pooled test key at index 0, 1 or 2.
func Key(t testing.TB, index int) *rsa.PrivateKey {
	t.Helper()
	key, err := keyPool[index]()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Server serves a JWKS document and signs tokens with the keys it publishes.
type Server struct {
	*httptest.Server
	requests atomic.Int32
	mu       sync.Mutex
	keys     map[string]*rsa.PrivateKey
	current  string
}

// NewServer publishes pooled key 0 as "key-0".
func NewServer(t testing.TB) *Server {
	t.Helper()
	server := &Server{keys: map[string]*rsa.PrivateKey{"key-0": Key(t, 0)}, current: "key-0"}
	server.Server = httptest.NewServer(http.HandlerFunc(server.serveJWKS))
	t.Cleanup(server.Close)
	return server
}

// JWKSURL is the endpoint a key set reads.
func (s *Server) JWKSURL() string { return s.URL + "/jwks" }

// Requests counts JWKS fetches.
func (s *Server) Requests() int { return int(s.requests.Load()) }

// Rotate publishes pooled key 1 as "key-1" next to the current key and signs
// new tokens with it, as a signing-key rotation does.
func (s *Server) Rotate(t testing.TB) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys["key-1"] = Key(t, 1)
	s.current = "key-1"
}

func (s *Server) serveJWKS(w http.ResponseWriter, _ *http.Request) {
	s.requests.Add(1)
	s.mu.Lock()
	keys := make([]any, 0, len(s.keys))
	for kid, key := range s.keys {
		keys = append(keys, JWK(kid, &key.PublicKey))
	}
	s.mu.Unlock()
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.MarshalWrite(w, map[string]any{"keys": keys})
}

// JWK encodes an RS256 public key the way the shared auth publishes it.
func JWK(kid string, key *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": kid, "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

// Claims are a valid access token's claims for subject. Like the shared auth
// when openid is also requested, aud lists the resource and userinfo.
func Claims(subject string, now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss":       Issuer,
		"aud":       []string{Audience, Issuer + "/oauth2/userinfo"},
		"sub":       subject,
		"azp":       "test-client",
		"client_id": "test-client",
		"scope":     "openid profile email offline_access " + Scope,
		"sid":       "session-" + subject,
		"iat":       now.Unix(),
		"exp":       now.Add(15 * time.Minute).Unix(),
		"jti":       strconv.FormatInt(now.UnixNano(), 36),
	}
}

// Token returns a valid access token for subject.
func (s *Server) Token(t testing.TB, subject string) string {
	t.Helper()
	return s.Sign(t, Claims(subject, time.Now()))
}

// Sign signs claims with the current key and the shared auth's header.
func (s *Server) Sign(t testing.TB, claims jwt.MapClaims) string {
	t.Helper()
	s.mu.Lock()
	kid, key := s.current, s.keys[s.current]
	s.mu.Unlock()
	return SignRS256(t, key, map[string]any{"kid": kid, "typ": "at+jwt"}, claims)
}

// SignRS256 signs claims with key and exactly the given extra header fields.
func SignRS256(t testing.TB, key *rsa.PrivateKey, header map[string]any, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	delete(token.Header, "typ")
	maps.Copy(token.Header, header)
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}
