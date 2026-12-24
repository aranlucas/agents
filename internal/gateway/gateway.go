// Command gateway is the single deployable Go ADK HTTP service: it mounts
// every registered agent's AG-UI routes behind the shared auth's access
// tokens, and persists sessions, pending client-tool calls, and artifacts in
// SQLite. See README.md.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/agents/grocery"
	"github.com/aranlucas/agents/internal/agui"
	"github.com/aranlucas/agents/internal/app"
	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/common"
	"github.com/aranlucas/agents/internal/config"
	"github.com/aranlucas/agents/internal/observability"
	"github.com/aranlucas/agents/internal/userfacts"

	"github.com/joho/godotenv"
	"google.golang.org/adk/v2/artifact"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/session/compaction"
)

const healthCheckTimeout = 3 * time.Second

const (
	// GatewayScope is the scope the shared auth grants for this gateway's
	// resource; every access token must carry it.
	GatewayScope = "agents:access"
	// KrogerScope is the shopping MCP's access scope.
	KrogerScope = "mcp:tools"
	// krogerTokenHeader carries the caller's shopping MCP access token on
	// agent runs, for the Kroger tools to call the MCP as that user.
	krogerTokenHeader = "X-Kroger-Access-Token"
)

// ClaimsVerifier verifies an access token for another resource.
type ClaimsVerifier interface {
	Claims(context.Context, string) (auth.Claims, error)
}

type startupTimer struct {
	enabled bool
	start   time.Time
	last    time.Time
}

func newStartupTimer() startupTimer {
	start := time.Now()
	// Tracing is enabled from config.Config.StartupTrace once it is loaded.
	return startupTimer{start: start, last: start}
}

func (timer *startupTimer) mark(phase string) {
	if !timer.enabled {
		return
	}
	now := time.Now()
	log.Printf("startup phase=%s elapsed=%s delta=%s", phase, now.Sub(timer.start), now.Sub(timer.last))
	timer.last = now
}

// Dependencies are the gateway's externally-constructed collaborators.
// Production values are built in main(); tests supply fakes so route
// composition can be exercised without a database or a real model provider.
type Dependencies struct {
	Compaction *compaction.Config
	Registry   *agentruntime.Registry
	Sessions   session.Service
	// Artifacts, when set, exposes the shared SQLite artifact service to
	// every agent's tools and callbacks through the ADK runner.
	Artifacts artifact.Service
	Pending   agui.PendingTools
	Verifier  auth.TokenVerifier
	// KrogerTokens verifies the shopping MCP tokens callers attach to agent
	// runs. Without it the gateway drops them and runs without Kroger tools.
	KrogerTokens ClaimsVerifier
	// Database gates /ready on the migrated schema.
	Database common.HealthChecker
	Now      func() time.Time
}

// New composes the gateway's HTTP surface: per-agent AG-UI run, state, and
// capability routes registered from every agentruntime.Entry in
// deps.Registry, a root /health, shared-auth access tokens (bypassed only for
// entries marked Public), and the configured browser-origin policy. It mounts the
// one prebuilt AG-UI handler per entry and a shared state handler. Binding
// the agent at construction validates and reuses its ADK runner across runs.
func New(cfg config.Config, deps Dependencies) (http.Handler, error) {
	if deps.Registry == nil {
		return nil, errors.New("agent registry is required")
	}
	if deps.Sessions == nil {
		return nil, errors.New("session service is required")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	stateHandler := agui.StateHandler(deps.Registry, deps.Sessions)

	mux := http.NewServeMux()
	publicRoutes := map[string]bool{
		"/health": true, "/live": true, "/ready": true,
	}

	stream := cfg.Stream
	if stream == (config.StreamSmoothing{}) {
		stream = config.DefaultStreamSmoothing()
	}
	runtime, err := agui.NewCopilotKitRuntime(
		deps.Registry,
		deps.Sessions,
		// The SQLite volume has one replica. Keep in-flight replay local so a
		// dead process cannot leave a lease blocking the next deployment.
		nil,
		func(route string) string { return route },
		agui.WithPendingTools(deps.Pending),
		agui.WithContextCompaction(deps.Compaction),
		agui.WithArtifacts(deps.Artifacts),
		agui.WithStreamSmoothing(stream),
	)
	if err != nil {
		return nil, fmt.Errorf("build CopilotKit runtime: %w", err)
	}
	runtime.Register(mux)
	maps.Copy(publicRoutes, runtime.PublicRoutes())

	for _, entry := range deps.Registry.Entries() {
		base := "/" + entry.Route
		handler, ok := runtime.EntryHandler(entry.Route)
		if !ok {
			return nil, fmt.Errorf("CopilotKit runtime missing handler for %s", entry.Route)
		}
		mux.Handle("POST "+base+"/agui", handler)
		mux.Handle("POST "+base+"/agents/state", stateHandler)
		mux.HandleFunc("GET "+base+"/agui/capabilities", capabilitiesHandler)
		mux.HandleFunc("GET "+base+"/health", agentHealthHandler(entry))

		// Capabilities and health are metadata, not user data: safe to
		// read without identity for every agent, public or not.
		publicRoutes[base+"/agui/capabilities"] = true
		publicRoutes[base+"/health"] = true
		if entry.Public {
			publicRoutes[base+"/agui"] = true
			publicRoutes[base+"/agents/state"] = true
		}
	}

	mux.HandleFunc("GET /session", func(w http.ResponseWriter, r *http.Request) {
		identity, ok := auth.FromContext(r.Context())
		if !ok || identity.Subject == "" {
			writeGatewayJSONError(w, http.StatusUnauthorized, "missing_subject")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if err := common.WriteJSON(w, http.StatusOK, map[string]string{"sub": identity.Subject}); err != nil {
			log.Printf("write session: %v", err)
		}
	})
	mux.HandleFunc("GET /live", livenessHandler(deps))
	mux.HandleFunc("GET /ready", rootHealthHandler(deps))
	// Keep /health as a readiness alias for existing monitors and clients.
	mux.HandleFunc("GET /health", rootHealthHandler(deps))
	var verifiers []auth.TokenVerifier
	if deps.Verifier != nil {
		verifiers = append(verifiers, deps.Verifier)
	}
	// auth.RequireIdentity fails closed: any path absent from publicRoutes
	// gets a 401, including paths no agent ever registered. That is the
	// right default for a genuinely mounted-but-protected route, but it
	// would also turn a plain typo'd or unscoped path (e.g. bare
	// /agents/state, with no agent prefix) into a 401 instead of a 404 —
	// leaking route-existence information from the outermost middleware
	// before mux ever sees the request. Route unmatched paths straight to
	// mux (its normal 404) and only push matched paths through the auth
	// gate.
	protected := auth.RequireIdentity(publicRoutes, withKrogerToken(deps.KrogerTokens, mux), verifiers...)
	routed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			mux.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
	return auth.CORS(cfg.HTTP.Origins, routed), nil
}

// withKrogerToken admits the caller's shopping MCP token on /session and eligible runs,
// and only once the shared auth's signature, the shopping MCP audience, expiry
// and scope check out and the token belongs to the signed-in user. Kroger
// tokens themselves never reach the gateway: the shopping MCP gets them from
// the shared auth. Every other request has the header removed.
func withKrogerToken(verifier ClaimsVerifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get(krogerTokenHeader))
		if token == "" {
			next.ServeHTTP(w, withoutKrogerToken(r))
			return
		}
		identity, ok := auth.FromContext(r.Context())
		if verifier == nil || !ok || identity.Public || (!startsAgentRun(r) && r.URL.Path != "/session") {
			next.ServeHTTP(w, withoutKrogerToken(r))
			return
		}
		claims, err := verifier.Claims(r.Context(), token)
		if err != nil || claims.Subject != identity.Subject {
			writeGatewayJSONError(w, http.StatusUnauthorized, "invalid_kroger_token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withoutKrogerToken(r *http.Request) *http.Request {
	if _, present := r.Header[http.CanonicalHeaderKey(krogerTokenHeader)]; !present {
		return r
	}
	clone := r.Clone(r.Context())
	clone.Header.Del(krogerTokenHeader)
	return clone
}

// startsAgentRun reports whether r runs an agent that can call Kroger tools.
// Only runs read the token; state, connect, and stop requests skip its
// verification.
func startsAgentRun(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/grocery/agui", "/wellness/agui",
		"/agent/grocery/run", "/agent/wellness/run",
		"/agent/grocery/suggest", "/agent/wellness/suggest":
		return true
	default:
		return false
	}
}

type agentHealthResponse struct {
	Status string `json:"status"`
	Agent  string `json:"agent"`
}

type rootHealthResponse struct {
	Status  string            `json:"status"`
	Service string            `json:"service"`
	Time    string            `json:"time"`
	Checks  map[string]string `json:"checks"`
}

type livenessResponse struct {
	Status  string `json:"status"`
	Service string `json:"service"`
	Time    string `json:"time"`
}

func writeGatewayJSONError(w http.ResponseWriter, status int, code string) {
	if err := common.WriteJSON(w, status, map[string]string{"error": code}); err != nil {
		log.Printf("write JSON response: %v", err)
	}
}

// capabilitiesHandler advertises only the AG-UI features the Go runtime's
// agui.Handler actually implements (see internal/agui/handler.go and
// converter.go): SSE streaming, STATE_SNAPSHOT/STATE_DELTA, and reasoning
// message events. tools.supported is false because no agent built via this
// vertical slice attaches static or request-scoped client tools yet.
func capabilitiesHandler(w http.ResponseWriter, _ *http.Request) {
	if err := common.WriteJSON(w, http.StatusOK, agui.DefaultAgentCapabilities()); err != nil {
		log.Printf("write JSON response: %v", err)
	}
}

// agentHealthHandler reports one agent's readiness via entry.Health, which
// must never call a model provider. A nil Health always
// reports healthy.
func agentHealthHandler(entry agentruntime.Entry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), healthCheckTimeout)
		defer cancel()
		status, code := "ok", http.StatusOK
		if entry.Health != nil {
			if err := entry.Health(ctx); err != nil {
				status, code = "degraded", http.StatusServiceUnavailable
			}
		}
		if err := common.WriteJSON(w, code, agentHealthResponse{Status: status, Agent: entry.AppName}); err != nil {
			log.Printf("write JSON response: %v", err)
		}
	}
}

// livenessHandler reports only process responsiveness. Database and agent
// checks belong to /ready so an upstream outage does not make the process look
// dead to operators or image smokes.
func livenessHandler(deps Dependencies) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if err := common.WriteJSON(w, http.StatusOK, livenessResponse{
			Status: "ok", Service: "agents-gateway", Time: deps.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			log.Printf("write JSON response: %v", err)
		}
	}
}

// rootHealthHandler checks the database schema through healthCheckTimeout. It
// never calls a model provider or echoes credentials.
func rootHealthHandler(deps Dependencies) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), healthCheckTimeout)
		defer cancel()

		checks := common.ReadyChecks(ctx, map[string]common.HealthChecker{"database": deps.Database})

		status, code := "ok", http.StatusOK
		for _, value := range checks {
			if value != "ok" {
				status, code = "degraded", http.StatusServiceUnavailable
			}
		}

		if err := common.WriteJSON(w, code, rootHealthResponse{
			Status: status, Service: "agents-gateway",
			Time: deps.Now().UTC().Format(time.RFC3339), Checks: checks,
		}); err != nil {
			log.Printf("write JSON response: %v", err)
		}
	}
}

// Run serves the gateway until ctx is canceled. Every agent is built before
// the listener opens, so a construction failure fails the deploy instead of
// the first request that needs that agent.
func Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	startup := newStartupTimer()
	// Load local development values without overriding explicitly exported env vars.
	if err := godotenv.Load(".env"); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("load .env: %v", err)
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "development") {
		for _, key := range []string{"RAILWAY_ENVIRONMENT_ID", "RAILWAY_ENVIRONMENT_NAME", "RAILWAY_PROJECT_ID", "RAILWAY_SERVICE_ID"} {
			_ = os.Unsetenv(key)
		}
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	if err := app.ValidateProviders(cfg.Providers); err != nil {
		return fmt.Errorf("validate model providers: %w", err)
	}
	startup.enabled = cfg.StartupTrace
	startup.mark("config")
	flushSentry, err := observability.SetupSentry(observability.Config{
		ServiceName: "agents-gateway", ServiceVersion: cfg.Version,
		Environment: string(cfg.Environment), DSN: cfg.SentryDSN,
	})
	if err != nil {
		return fmt.Errorf("configure Sentry: %w", err)
	}
	defer flushSentry()
	startup.mark("sentry")

	keys, err := auth.NewKeySet(cfg.Auth.JWKSURL(), nil)
	if err != nil {
		return fmt.Errorf("configure shared-auth signing keys: %w", err)
	}
	handler, closeGateway, err := compose(ctx, cfg, keys, &startup)
	if err != nil {
		return err
	}
	defer closeGateway()

	server := &http.Server{
		Addr:    ":" + cfg.HTTP.Port,
		Handler: observability.WrapSentry(handler),
		// Long enough that a slow client filling headers can't hold a
		// connection open indefinitely, short enough not to mask a hung
		// upstream. WriteTimeout is generous because AG-UI runs stream SSE
		// for the lifetime of one agent turn.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", server.Addr)
	if err != nil {
		return fmt.Errorf("gateway listener failed: %w", err)
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		log.Printf("shutting down agents gateway")
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("gateway server shutdown failed: %v", err)
		}
	}()
	log.Printf("agents gateway listening on :%s", cfg.HTTP.Port)
	startup.mark("listening")
	serveErr := server.Serve(listener)
	cancel()
	<-shutdownDone
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		observability.CaptureError(context.Background(), serveErr)
		return fmt.Errorf("gateway server failed: %w", serveErr)
	}
	return nil
}

// compose opens the database, builds every agent, and mounts the gateway's
// routes, verifying access tokens with keys. Call the returned function to
// release its resources once requests have finished.
func compose(ctx context.Context, cfg config.Config, keys *auth.KeySet, startup *startupTimer) (_ http.Handler, _ func(), err error) {
	rt, err := app.Open(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	closeAll := func() { _ = rt.Close() }
	defer func() {
		if err != nil {
			closeAll()
		}
	}()
	startup.mark("database")

	facts, err := userfacts.NewToolset(rt.Facts, rt.Sessions, time.Now)
	if err != nil {
		return nil, nil, fmt.Errorf("build shared fact tools: %w", err)
	}
	specialists, err := app.BuildSpecialists(ctx, rt, agui.NewAGUIToolset(rt.Pending), facts)
	if err != nil {
		return nil, nil, err
	}
	closeAll = func() {
		if err := specialists.Close(); err != nil {
			log.Printf("close specialist MCP connections: %v", err)
		}
		_ = rt.Close()
	}
	registry, err := specialists.Registry()
	if err != nil {
		return nil, nil, fmt.Errorf("build agent registry: %w", err)
	}
	startup.mark("agents")

	gatewayTokens, err := auth.NewVerifier(keys, auth.Requirements{Issuer: cfg.Auth.Issuer, Audience: cfg.Auth.Audience, Scope: GatewayScope})
	if err != nil {
		return nil, nil, fmt.Errorf("configure shared-auth verifier: %w", err)
	}
	krogerTokens, err := auth.NewVerifier(keys, auth.Requirements{
		Issuer: cfg.Auth.Issuer, Audience: grocery.KrogerEndpoint(cfg.Integrations.KrogerMCPURL), Scope: KrogerScope,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("configure Kroger token verifier: %w", err)
	}
	handler, err := New(cfg, Dependencies{
		Compaction: agentruntime.DefaultCompaction(),
		Registry:   registry, Sessions: rt.Sessions, Artifacts: rt.Artifacts, Pending: rt.Pending,
		Verifier:     auth.WithLegacyUserIDs(gatewayTokens, cfg.Auth.LegacyUserIDs),
		KrogerTokens: krogerTokens,
		Database:     rt.DB,
		Now:          time.Now,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("build gateway: %w", err)
	}
	startup.mark("handler")
	return handler, closeAll, nil
}
