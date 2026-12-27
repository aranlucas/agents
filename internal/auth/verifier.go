// Package auth verifies the shared auth's access tokens and applies the
// browser-origin policy.
package auth

import (
	"context"
	"crypto/rsa"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aranlucas/agents/internal/common"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	defaultJWKSMaxAge = 5 * time.Minute
	maximumJWKSMaxAge = time.Hour
	maximumJWKSBody   = 1 << 20
	maximumTokenBytes = 16 << 10
	maximumSubject    = 256
	minimumRSABits    = 2048
	clockLeeway       = 0
	// forcedRefreshInterval bounds JWKS fetches for unknown key IDs.
	forcedRefreshInterval = 30 * time.Second
	// failedRefreshBackoff keeps an outage at the key service from turning
	// every token validation into another remote fetch.
	failedRefreshBackoff = 5 * time.Second
)

var errInvalidToken = errors.New("invalid bearer token")

// Identity is the verified request principal.
type Identity struct {
	// Subject is the shared-auth user ID, the token's sub. It is empty for
	// anonymous requests to public routes.
	Subject string
	// UserID keys the user's rows. It equals Subject unless
	// WithLegacyUserIDs maps Subject to the Clerk user ID that keyed the
	// user's rows before the move to the shared auth.
	UserID string
	Public bool
}

// TokenVerifier verifies a bearer token and returns its immutable identity.
type TokenVerifier interface {
	Verify(context.Context, string) (Identity, error)
}

// Claims are the verified access-token claims the gateway relies on.
type Claims struct {
	Subject string
}

// Requirements describe the access tokens one resource accepts.
type Requirements struct {
	// Issuer must equal the token's iss: the shared auth's issuer.
	Issuer string
	// Audience must appear in the token's aud: the resource identifier the
	// client named when it requested the token.
	Audience string
	// Scope must appear in the token's space-separated scope claim.
	Scope string
}

// Verifier checks the shared auth's RS256 JWT access tokens for one resource.
type Verifier struct {
	keys         *KeySet
	requirements Requirements
	now          func() time.Time
}

// NewVerifier builds a verifier that enforces every requirement.
func NewVerifier(keys *KeySet, requirements Requirements) (*Verifier, error) {
	switch {
	case keys == nil:
		return nil, errors.New("signing keys are required")
	case strings.TrimSpace(requirements.Issuer) == "":
		return nil, errors.New("token issuer is required")
	case strings.TrimSpace(requirements.Audience) == "":
		return nil, errors.New("token audience is required")
	case strings.TrimSpace(requirements.Scope) == "":
		return nil, errors.New("token scope is required")
	}
	return &Verifier{keys: keys, requirements: requirements, now: time.Now}, nil
}

// Verify implements TokenVerifier. The identity's UserID is the subject.
func (v *Verifier) Verify(ctx context.Context, token string) (Identity, error) {
	claims, err := v.Claims(ctx, token)
	if err != nil {
		return Identity{}, err
	}
	return Identity{Subject: claims.Subject, UserID: claims.Subject}, nil
}

// accessTokenClaims are the non-registered claims the shared auth issues.
type accessTokenClaims struct {
	Scope string `json:"scope"`
	// Confirmation binds the token to a client key (RFC 7800). This gateway
	// cannot check proof of possession, so it rejects bound tokens rather than
	// accepting them as bearer tokens.
	Confirmation any `json:"cnf"`
}

// Claims verifies the signature against the shared auth's published keys, then
// the token type (RFC 9068), issuer, audience, expiry and scope.
func (v *Verifier) Claims(ctx context.Context, raw string) (Claims, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maximumTokenBytes {
		return Claims{}, errInvalidToken
	}
	token, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(token.Headers) != 1 {
		return Claims{}, errInvalidToken
	}
	header := token.Headers[0]
	if header.KeyID == "" || !accessTokenType(header.ExtraHeaders[jose.HeaderType]) {
		return Claims{}, errInvalidToken
	}
	key, err := v.keys.key(ctx, header.KeyID)
	if err != nil {
		return Claims{}, errInvalidToken
	}
	var registered jwt.Claims
	var extra accessTokenClaims
	if token.Claims(key, &registered, &extra) != nil {
		return Claims{}, errInvalidToken
	}
	expected := jwt.Expected{Issuer: v.requirements.Issuer, AnyAudience: jwt.Audience{v.requirements.Audience}, Time: v.now()}
	if registered.Expiry == nil || !expected.Time.Before(registered.Expiry.Time()) || registered.ValidateWithLeeway(expected, clockLeeway) != nil {
		return Claims{}, errInvalidToken
	}
	subject := registered.Subject
	if subject == "anonymous" || strings.HasPrefix(subject, "anon:") || strings.HasPrefix(subject, "user_") || subject == "" || subject != strings.TrimSpace(subject) || len(subject) > maximumSubject {
		return Claims{}, errInvalidToken
	}
	scopes := strings.Fields(extra.Scope)
	if !slices.Contains(scopes, v.requirements.Scope) || extra.Confirmation != nil {
		return Claims{}, errInvalidToken
	}
	return Claims{Subject: subject}, nil
}

// accessTokenType accepts RFC 9068's "at+jwt" type in either spelling. It
// keeps ID tokens, which share the issuer and keys, out of the gateway.
func accessTokenType(value any) bool {
	typ, ok := value.(string)
	typ = strings.ToLower(typ)
	return ok && (typ == "at+jwt" || typ == "application/at+jwt")
}

// WithLegacyUserIDs maps shared-auth subjects to the Clerk user IDs that keyed
// their rows before the move to the shared auth, so existing data stays with
// its owner without rewriting any row. Other subjects key their own rows.
func WithLegacyUserIDs(next TokenVerifier, bySubject map[string]string) TokenVerifier {
	if len(bySubject) == 0 {
		return next
	}
	return legacyUserIDs{next: next, bySubject: maps.Clone(bySubject)}
}

type legacyUserIDs struct {
	next      TokenVerifier
	bySubject map[string]string
}

func (l legacyUserIDs) Verify(ctx context.Context, token string) (Identity, error) {
	identity, err := l.next.Verify(ctx, token)
	if err != nil {
		return Identity{}, err
	}
	if userID, ok := l.bySubject[identity.Subject]; ok {
		identity.UserID = userID
	}
	return identity, nil
}

// KeySet caches the shared auth's signing keys from its JWKS endpoint and
// follows key rotation with bounded refetches.
type KeySet struct {
	url       string
	client    *http.Client
	now       func() time.Time
	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	expires   time.Time
	refreshed time.Time
	failedAt  time.Time
	failure   error
}

// NewKeySet reads keys from jwksURL. It must use HTTPS; loopback HTTP is
// accepted only for local fixtures.
func NewKeySet(jwksURL string, client *http.Client) (*KeySet, error) {
	parsed, err := url.Parse(strings.TrimSpace(jwksURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && (parsed.Scheme != "http" || !common.IsLocalHost(parsed.Hostname()))) {
		return nil, errors.New("invalid JWKS URL")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &KeySet{url: parsed.String(), client: client, now: time.Now}, nil
}

func (k *KeySet) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if now.Before(k.expires) {
		if key := k.keys[kid]; key != nil {
			return key, nil
		}
		// An attacker controls kid before signature verification. Bound forced
		// refreshes so arbitrary values cannot amplify requests to the JWKS.
		if now.Sub(k.refreshed) < forcedRefreshInterval {
			return nil, errors.New("unknown signing key")
		}
	}
	if k.failure != nil && now.Sub(k.failedAt) < failedRefreshBackoff {
		return nil, k.failure
	}
	if err := k.refreshLocked(ctx, now); err != nil {
		// A canceled caller says nothing about the key service.
		if ctx.Err() == nil {
			k.failedAt, k.failure = now, err
		}
		return nil, err
	}
	k.failure = nil
	key := k.keys[kid]
	if key == nil {
		return nil, errors.New("unknown signing key")
	}
	return key, nil
}

func (k *KeySet) refreshLocked(ctx context.Context, now time.Time) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return errors.New("create JWKS request")
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return errors.New("fetch JWKS")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("JWKS returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maximumJWKSBody+1))
	if err != nil || len(body) > maximumJWKSBody {
		return errors.New("invalid JWKS response")
	}
	var document struct {
		Keys []jsontext.Value `json:"keys"`
	}
	if json.Unmarshal(body, &document) != nil {
		return errors.New("invalid JWKS response")
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, raw := range document.Keys {
		// Decode keys one at a time so a key this gateway can't use, such as
		// a newly added algorithm, doesn't hide the keys it can.
		var key jose.JSONWebKey
		if json.Unmarshal(raw, &key) != nil || key.KeyID == "" || (key.Algorithm != "" && key.Algorithm != string(jose.RS256)) || (key.Use != "" && key.Use != "sig") {
			continue
		}
		if public, ok := key.Key.(*rsa.PublicKey); ok && public.N.BitLen() >= minimumRSABits {
			keys[key.KeyID] = public
		}
	}
	if len(keys) == 0 {
		return errors.New("JWKS has no usable signing keys")
	}
	k.keys = keys
	k.refreshed = now
	k.expires = now.Add(cacheMaxAge(resp.Header.Get("Cache-Control")))
	return nil
}

func cacheMaxAge(value string) time.Duration {
	for directive := range strings.SplitSeq(value, ",") {
		name, raw, found := strings.Cut(strings.TrimSpace(directive), "=")
		if !found || strings.ToLower(name) != "max-age" {
			continue
		}
		seconds, err := strconv.Atoi(strings.Trim(raw, `"`))
		if err == nil && seconds > 0 {
			return min(time.Duration(seconds)*time.Second, maximumJWKSMaxAge)
		}
	}
	return defaultJWKSMaxAge
}
