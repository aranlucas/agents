package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/aranlucas/agents/internal/common"
)

type identityContextKey struct{}

// FromContext returns the identity installed by RequireIdentity.
func FromContext(ctx context.Context) (Identity, bool) {
	identity, ok := ctx.Value(identityContextKey{}).(Identity)
	return identity, ok
}

// IsAnonymous reports whether userID belongs to a caller without a verified
// identity. The verifier rejects tokens whose subject looks like one.
func IsAnonymous(userID string) bool {
	return userID == "" || userID == "anonymous" || strings.HasPrefix(userID, "anon:")
}

// RequireIdentity protects every route except the exact public paths. Public
// paths run as the anonymous identity unless the request carries a bearer
// token that verifies. A nil verifier is allowed so construction can fail
// closed while configuration is assembled; protected requests then always
// return 401.
func RequireIdentity(publicRoutes map[string]bool, next http.Handler, verifier TokenVerifier) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		public := publicRoutes[r.URL.Path]
		token, hasToken := bearerToken(r.Header.Get("Authorization"))
		if public && (!hasToken || verifier == nil) {
			identity := Identity{UserID: "anonymous", Public: true}
			next.ServeHTTP(w, withIdentity(r, identity))
			return
		}
		if !hasToken || verifier == nil {
			writeUnauthorized(w)
			return
		}
		identity, err := verifier.Verify(r.Context(), token)
		if err != nil {
			writeUnauthorized(w)
			return
		}
		next.ServeHTTP(w, withIdentity(r, identity))
	})
}

func withIdentity(r *http.Request, identity Identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityContextKey{}, identity))
}

func bearerToken(header string) (string, bool) {
	parts := strings.Fields(header)
	returnValue := ""
	if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
		returnValue = parts[1]
	}
	return returnValue, returnValue != ""
}

func writeUnauthorized(w http.ResponseWriter) {
	common.WriteJSONAndLogError(w, http.StatusUnauthorized, map[string]string{"detail": "Unauthorized"})
}

// CORS emits credentialed browser headers for configured exact origins. A
// wildcard policy reflects the request origin because browsers reject
// Access-Control-Allow-Origin: * on credentialed requests.
func CORS(origins []string, next http.Handler) http.Handler {
	allowed := make(map[string]bool, len(origins))
	allowAll := false
	for _, origin := range origins {
		if origin = strings.TrimSpace(origin); origin == "*" {
			allowAll = true
		} else if origin != "" {
			allowed[origin] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		originAllowed := origin != "" && (allowAll || allowed[origin])
		if originAllowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Baggage, Content-Type, Sentry-Trace, X-Kroger-Access-Token")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			if !originAllowed {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
