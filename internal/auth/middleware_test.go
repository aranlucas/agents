package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/auth/authtest"
)

func TestPublicRouteUsesAnonymousIdentity(t *testing.T) {
	handler := RequireIdentity(map[string]bool{"/resume/agui": true}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := FromContext(r.Context())
		if !ok || !identity.Public || identity.UserID != "anonymous" {
			t.Fatalf("identity = %#v, %v", identity, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestPublicRoutePrefixUsesAnonymousIdentity(t *testing.T) {
	handler := RequireIdentity(map[string]bool{"/agent/resume/stop/*": true}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := FromContext(r.Context())
		if !ok || !identity.Public {
			t.Fatalf("identity = %#v, %v", identity, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/agent/resume/stop/thread-123", nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestPublicRouteUsesVerifiedIdentityWhenBearerTokenIsPresent(t *testing.T) {
	verifier := tokenVerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{Subject: "user-a", UserID: "user-a"}, nil
	})
	handler := RequireIdentity(map[string]bool{"/resume/agui": true}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := FromContext(r.Context())
		if !ok || identity.Public || identity.UserID != "user-a" {
			t.Fatalf("identity = %#v, %v", identity, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}), verifier)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", nil)
	request.Header.Set("Authorization", "Bearer session-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestProtectedRouteAcceptsFirstSuccessfulVerifier(t *testing.T) {
	first := tokenVerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, errors.New("not a gateway token")
	})
	second := tokenVerifierFunc(func(_ context.Context, token string) (Identity, error) {
		if token != "second-token" {
			return Identity{}, errors.New("not a second-verifier token")
		}
		return Identity{Subject: "user-b", UserID: "user-b"}, nil
	})
	handler := RequireIdentity(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := FromContext(r.Context())
		if !ok || identity.UserID != "user-b" {
			t.Fatalf("identity = %#v, %v", identity, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}), first, second)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/agent/grocery/run", nil)
	request.Header.Set("Authorization", "Bearer second-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d", recorder.Code)
	}
}

type tokenVerifierFunc func(context.Context, string) (Identity, error)

func (f tokenVerifierFunc) Verify(ctx context.Context, token string) (Identity, error) {
	return f(ctx, token)
}

func TestProtectedRouteRejectsSignedOutAndInvalidTokens(t *testing.T) {
	server := authtest.NewServer(t)
	verifier := newTestVerifier(t, server)
	wrongAudience := authtest.Claims("user-a", time.Now())
	wrongAudience["aud"] = "https://another-resource.test"
	handler := RequireIdentity(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := FromContext(r.Context())
		if !ok || identity.Public || identity.Subject != "user-a" || identity.UserID != "user-a" {
			t.Errorf("identity = %#v, %v", identity, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}), verifier)

	for name, authorization := range map[string]string{
		"signed out":     "",
		"basic scheme":   "Basic dXNlcjpwYXNz",
		"empty bearer":   "Bearer ",
		"malformed":      "Bearer not-a-jwt",
		"wrong audience": "Bearer " + server.Sign(t, wrongAudience),
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/travel/agui", nil)
			if authorization != "" {
				request.Header.Set("Authorization", authorization)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusUnauthorized || recorder.Body.String() != "{\"detail\":\"Unauthorized\"}" {
				t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/travel/agui", nil)
	request.Header.Set("Authorization", "Bearer "+server.Token(t, "user-a"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("signed-in status = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestProtectedRouteFailsClosedWithoutVerifier(t *testing.T) {
	server := authtest.NewServer(t)
	handler := RequireIdentity(nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached a protected handler without a verifier")
	}))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/travel/agui", nil)
	request.Header.Set("Authorization", "Bearer "+server.Token(t, "user-a"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestCORSAllowsOnlyConfiguredOrigin(t *testing.T) {
	handler := CORS([]string{"https://app.example"}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	allowed := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/travel/agui", nil)
	allowed.Header.Set("Origin", "https://app.example")
	allowed.Header.Set("Access-Control-Request-Method", http.MethodPost)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, allowed)
	if recorder.Code != http.StatusNoContent || recorder.Header().Get("Access-Control-Allow-Origin") != "https://app.example" || recorder.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("allowed response = %d %#v", recorder.Code, recorder.Header())
	}
	if got := recorder.Header().Get("Access-Control-Allow-Headers"); got != "Authorization, Baggage, Content-Type, Sentry-Trace, X-Kroger-Access-Token" {
		t.Fatalf("allowed headers = %q", got)
	}
	methods := strings.Split(recorder.Header().Get("Access-Control-Allow-Methods"), ",")
	if !slices.ContainsFunc(methods, func(method string) bool { return strings.TrimSpace(method) == http.MethodPost }) {
		t.Fatalf("AG-UI POST missing from allowed methods: %v", methods)
	}
	blocked := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/travel/agui", nil)
	blocked.Header.Set("Origin", "https://attacker.example")
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, blocked)
	if recorder.Code != http.StatusForbidden || recorder.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("blocked response = %d %#v", recorder.Code, recorder.Header())
	}
}

func TestCORSWildcardReflectsAnyOriginForCredentialedRequests(t *testing.T) {
	handler := CORS([]string{"*"}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))

	for _, method := range []string{http.MethodOptions, http.MethodPost} {
		request := httptest.NewRequestWithContext(t.Context(), method, "/grocery/agui", nil)
		request.Header.Set("Origin", "https://agents-lucas.vercel.app")
		recorder := httptest.NewRecorder()

		handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusNoContent {
			t.Fatalf("%s status = %d", method, recorder.Code)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Origin"); got != "https://agents-lucas.vercel.app" {
			t.Fatalf("%s allow origin = %q", method, got)
		}
		if got := recorder.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("%s allow credentials = %q", method, got)
		}
	}
}
