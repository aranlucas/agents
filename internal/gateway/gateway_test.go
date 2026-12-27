package gateway

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/agents/fitness"
	"github.com/aranlucas/agents/internal/agents/travel"
	"github.com/aranlucas/agents/internal/agui"
	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/auth/authtest"
	"github.com/aranlucas/agents/internal/config"
	"google.golang.org/adk/v2/agent"

	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestRunRejectsDevelopmentProfileOnRailway(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("APP_ENV", "development")
	t.Setenv("RAILWAY_SERVICE_ID", "test-service")
	t.Setenv("GROQ_API_KEY", "")
	t.Setenv("ZEROROUTER_API_KEY", "")

	err := Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "APP_ENV must be production on Railway") {
		t.Fatalf("expected Railway profile rejection at startup, got %v", err)
	}
}

func TestGatewayMountsEveryRegistryEntry(t *testing.T) {
	routes := []string{"travel", "research"}
	entries := make([]agentruntime.Entry, 0, len(routes))
	for _, route := range routes {
		built := newStubAgent(t, route+"_contract_agent")
		entries = append(entries, agentruntime.Entry{Route: route, AppName: built.Name(), Agent: built})
	}
	registry, err := agentruntime.NewRegistry(entries...)
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.InMemoryService()
	for _, entry := range entries {
		if _, err := sessions.Create(t.Context(), &session.CreateRequest{
			AppName: entry.AppName, UserID: "user-a", SessionID: "contract-thread",
			State: map[string]any{"route_marker": entry.Route},
		}); err != nil {
			t.Fatal(err)
		}
	}
	handler, err := New(config.Config{HTTP: config.HTTP{}}, Dependencies{Registry: registry, Sessions: sessions, Verifier: acceptingVerifier{}, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range routes {
		for _, suffix := range []string{"/health", "/agui/capabilities"} {
			assertRoute(t, handler, http.MethodGet, "/"+route+suffix, http.StatusOK)
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/"+route+"/agents/state", strings.NewReader(`{"threadId":"contract-thread"}`))
		request.Header.Set("Authorization", "Bearer test")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		var state struct {
			ThreadExists bool              `json:"threadExists"`
			State        map[string]string `json:"state"`
		}
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &state) != nil ||
			!state.ThreadExists || state.State["route_marker"] != route {
			t.Fatalf("POST /%s/agents/state=%d %s", route, recorder.Code, recorder.Body.String())
		}
		assertSuggestionRoute(t, handler, "/agent/"+route+"/suggest", "test", http.StatusOK)
		request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/agent/"+route+"/run", strings.NewReader(`{"threadId":"contract-thread","runId":"runtime-run","messages":[]}`))
		request.Header.Set("Authorization", "Bearer test")
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "RUN_FINISHED") {
			t.Fatalf("POST /agent/%s/run=%d %s", route, recorder.Code, recorder.Body.String())
		}
	}
	assertRoute(t, handler, http.MethodGet, "/travel/agents/sessions", http.StatusNotFound)
}

// fakeModel is a minimal model.LLM double; the routing tests below only need
// a model that answers "ok".
type fakeModel struct{}

func (fakeModel) Name() string { return "fake-model" }

func (fakeModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (fakeModel) GenerateContent(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "ok"}}}, TurnComplete: true}, nil)
	}
}

// fakeHealth is a common.HealthChecker double so tests never touch a real database.
type fakeHealth struct{ err error }

func (f fakeHealth) Health(context.Context) error { return f.err }

// publicAppName is the stub agent that exercises the gateway's public
// (unauthenticated) route handling.
const publicAppName = "public_agent"

func newStubAgent(t *testing.T, name string) agent.Agent {
	t.Helper()
	built, err := llmagent.New(llmagent.Config{Name: name, Instruction: "test", Model: fakeModel{}})
	if err != nil {
		t.Fatalf("build %s: %v", name, err)
	}
	return built
}

func newGateway(t *testing.T) http.Handler {
	t.Helper()
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{
		Route:   "public",
		AppName: publicAppName,
		Agent:   newStubAgent(t, publicAppName),
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("build registry: %v", err)
	}
	sessions := session.InMemoryService()
	// assertRoute's POST fixture body always carries threadId
	// "route-test-thread"; pre-create the matching session for the user that
	// acceptingVerifier signs in, so /public/agents/state exercises its
	// normal "thread exists" path instead of the missing-thread defaults path.
	if _, err := sessions.Create(t.Context(), &session.CreateRequest{
		AppName: publicAppName, UserID: "user-a", SessionID: "route-test-thread",
	}); err != nil {
		t.Fatalf("seed route-test-thread session: %v", err)
	}

	cfg := config.Config{HTTP: config.HTTP{Origins: []string{"http://localhost:3000"}}}
	handler, err := New(cfg, Dependencies{
		Registry: registry,
		Sessions: sessions,
		Verifier: acceptingVerifier{},
		Database: fakeHealth{},
		Now:      time.Now,
	})
	if err != nil {
		t.Fatalf("build gateway: %v", err)
	}
	return handler
}

func TestGatewayRegistersOnlyScopedStateRoutes(t *testing.T) {
	h := newGateway(t)
	assertRoute(t, h, http.MethodGet, "/info", http.StatusOK)
	assertRoute(t, h, http.MethodGet, "/public/health", http.StatusOK)
	assertRoute(t, h, http.MethodGet, "/public/agui/capabilities", http.StatusOK)
	assertSuggestionRoute(t, h, "/agent/public/run", "test", http.StatusOK)
	assertSuggestionRoute(t, h, "/agent/public/connect", "test", http.StatusOK)
	assertRouteAs(t, h, http.MethodPost, "/agent/public/stop/route-test-thread", "test", http.StatusOK)
	assertSuggestionRoute(t, h, "/agent/public/suggest", "test", http.StatusOK)
	assertRouteAs(t, h, http.MethodPost, "/public/agents/state", "test", http.StatusOK)
	assertRoute(t, h, http.MethodPost, "/agents/state", http.StatusNotFound)
	// Only metadata is anonymous. Every agent route needs a token.
	assertSuggestionRoute(t, h, "/agent/public/run", "", http.StatusUnauthorized)
	assertSuggestionRoute(t, h, "/agent/public/suggest", "", http.StatusUnauthorized)
	assertRoute(t, h, http.MethodPost, "/agent/public/stop/route-test-thread", http.StatusUnauthorized)
	assertRoute(t, h, http.MethodPost, "/public/agents/state", http.StatusUnauthorized)
	assertRoute(t, h, http.MethodPost, "/public/agui", http.StatusUnauthorized)
}

func TestGatewayRejectsUnauthenticatedNonPublicRoute(t *testing.T) {
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{
		Route: "travel", AppName: "travel_agent", Agent: newStubAgent(t, "travel_agent"), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("build registry: %v", err)
	}
	cfg := config.Config{HTTP: config.HTTP{Origins: []string{"http://localhost:3000"}}}
	handler, err := New(cfg, Dependencies{Registry: registry, Sessions: session.InMemoryService(), Now: time.Now})
	if err != nil {
		t.Fatalf("build gateway: %v", err)
	}
	assertRoute(t, handler, http.MethodPost, "/travel/agui", http.StatusUnauthorized)
	assertSuggestionRoute(t, handler, "/agent/travel/run", "", http.StatusUnauthorized)
	assertSuggestionRoute(t, handler, "/agent/travel/connect", "", http.StatusUnauthorized)
	assertRoute(t, handler, http.MethodPost, "/agent/travel/stop/thread-123", http.StatusUnauthorized)
	assertSuggestionRoute(t, handler, "/agent/travel/suggest", "", http.StatusUnauthorized)
	assertRoute(t, handler, http.MethodGet, "/threads?agentId=travel", http.StatusUnauthorized)
	assertRoute(t, handler, http.MethodPost, "/travel/agents/state", http.StatusUnauthorized)
	// Capabilities and health are metadata, not user data: never gated.
	assertRoute(t, handler, http.MethodGet, "/travel/health", http.StatusOK)
	assertRoute(t, handler, http.MethodGet, "/travel/agui/capabilities", http.StatusOK)
}

func TestRuntimeInfoAdvertisesConcreteAgents(t *testing.T) {
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/info", nil)
	recorder := httptest.NewRecorder()
	newGateway(t).ServeHTTP(recorder, request)

	var response struct {
		Version string `json:"version"`
		Agents  map[string]struct {
			ClassName    string                 `json:"className"`
			Capabilities agui.AgentCapabilities `json:"capabilities"`
		} `json:"agents"`
		AudioFileTranscriptionEnabled bool   `json:"audioFileTranscriptionEnabled"`
		Mode                          string `json:"mode"`
		ThreadEndpoints               struct {
			List             bool `json:"list"`
			Inspect          bool `json:"inspect"`
			Mutations        bool `json:"mutations"`
			RealtimeMetadata bool `json:"realtimeMetadata"`
		} `json:"threadEndpoints"`
		Suggestions             bool `json:"suggestions"`
		A2UIEnabled             bool `json:"a2uiEnabled"`
		OpenGenerativeUIEnabled bool `json:"openGenerativeUIEnabled"`
		TelemetryDisabled       bool `json:"telemetryDisabled"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	public, ok := response.Agents["public"]
	if recorder.Code != http.StatusOK || response.Version != agui.CopilotKitRuntimeVersion || !response.Suggestions || response.Mode != "sse" || len(response.Agents) != 1 || !ok || public.ClassName != "ADKGoAgent" {
		t.Fatalf("response = %d %#v", recorder.Code, response)
	}
	if !public.Capabilities.Transport.Streaming || !public.Capabilities.State.PersistentState || !public.Capabilities.Tools.ClientProvided {
		t.Fatalf("capabilities = %#v", public.Capabilities)
	}
	if !response.ThreadEndpoints.List || response.ThreadEndpoints.Inspect || response.ThreadEndpoints.Mutations || response.ThreadEndpoints.RealtimeMetadata {
		t.Fatalf("only read-only thread listing must be enabled: %#v", response.ThreadEndpoints)
	}
	if response.AudioFileTranscriptionEnabled || response.A2UIEnabled || response.OpenGenerativeUIEnabled || response.TelemetryDisabled {
		t.Fatalf("unsupported runtime capabilities were advertised: %#v", response)
	}
}

type acceptingVerifier struct{}

func (acceptingVerifier) Verify(context.Context, string) (auth.Identity, error) {
	return auth.Identity{Subject: "user-a", UserID: "user-a"}, nil
}

// TestGatewayAcceptsOnlySharedAuthTokensForItsAudience runs the production
// verifier against an in-process JWKS with keys generated for the test.
func TestGatewayAcceptsOnlySharedAuthTokensForItsAudience(t *testing.T) {
	issuer := authtest.NewServer(t)
	keys, err := auth.NewKeySet(issuer.JWKSURL(), issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := auth.NewVerifier(keys, auth.Requirements{Issuer: authtest.Issuer, Audience: authtest.Audience, Scope: GatewayScope})
	if err != nil {
		t.Fatal(err)
	}
	built := newStubAgent(t, "travel_agent")
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{Route: "travel", AppName: built.Name(), Agent: built, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.InMemoryService()
	// The legacy mapping keeps this user's Clerk-keyed thread reachable.
	if _, err := sessions.Create(t.Context(), &session.CreateRequest{
		AppName: built.Name(), UserID: "user_2legacy", SessionID: "legacy-thread", State: map[string]any{"route_marker": "legacy"},
	}); err != nil {
		t.Fatal(err)
	}
	handler, err := New(config.Config{}, Dependencies{
		Registry: registry, Sessions: sessions, Now: time.Now,
		Verifier: auth.WithLegacyUserIDs(verifier, map[string]string{"user-a": "user_2legacy"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		subject string
		status  int
	}{{"", 401}, {"user_2legacy", 401}, {"anonymous", 401}, {"user-a", 200}} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/session", nil)
		if tc.subject != "" {
			request.Header.Set("Authorization", "Bearer "+issuer.Token(t, tc.subject))
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != tc.status || (tc.status == 200 && strings.TrimSpace(recorder.Body.String()) != `{"sub":"user-a"}`) {
			t.Errorf("session %q: %d %s", tc.subject, recorder.Code, recorder.Body.String())
		}
	}
	readState := func(token string) (int, string) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/travel/agents/state", strings.NewReader(`{"threadId":"legacy-thread"}`))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}
	wrongAudience := authtest.Claims("user-a", time.Now())
	wrongAudience["aud"] = "https://ai-meal-planner-mcp.test/mcp"
	wrongAudience["scope"] = "mcp:tools " + GatewayScope
	missingScope := authtest.Claims("user-a", time.Now())
	missingScope["scope"] = "openid profile email offline_access"

	for name, token := range map[string]string{
		"signed out":     "",
		"wrong audience": issuer.Sign(t, wrongAudience),
		"missing scope":  issuer.Sign(t, missingScope),
	} {
		if code, body := readState(token); code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d %s", name, code, body)
		}
	}
	code, body := readState(issuer.Token(t, "user-a"))
	if code != http.StatusOK || !strings.Contains(body, `"threadExists":true`) || !strings.Contains(body, `"route_marker":"legacy"`) {
		t.Fatalf("mapped user: status = %d %s", code, body)
	}
	// Another signed-in user is allowed in, but not into this user's thread.
	code, body = readState(issuer.Token(t, "user-b"))
	if code != http.StatusOK || !strings.Contains(body, `"threadExists":false`) || strings.Contains(body, "route_marker") {
		t.Fatalf("other user: status = %d %s", code, body)
	}
}

// fakeKrogerTokens stands in for the shopping-resource verifier: it maps each
// valid token to the subject the shared auth issued it to.
type fakeKrogerTokens struct {
	subjects map[string]string
	checked  []string
}

func (f *fakeKrogerTokens) Claims(_ context.Context, token string) (auth.Claims, error) {
	f.checked = append(f.checked, token)
	subject, ok := f.subjects[token]
	if !ok {
		return auth.Claims{}, errors.New("invalid token")
	}
	return auth.Claims{Subject: subject}, nil
}

func newKrogerTokens() *fakeKrogerTokens {
	return &fakeKrogerTokens{subjects: map[string]string{"kroger-user-a": "user-a", "kroger-user-b": "user-b"}}
}

func serveKroger(t *testing.T, tokens ClaimsVerifier, method, path, krogerToken string, next http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	handler := auth.RequireIdentity(nil, withKrogerToken(tokens, next), acceptingVerifier{})
	request := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	request.Header.Set("Authorization", "Bearer gateway-token")
	if krogerToken != "" {
		request.Header.Set(krogerTokenHeader, krogerToken)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestKrogerTokenReachesAgentRunsOnlyAfterVerification(t *testing.T) {
	for _, path := range []string{"/grocery/agui", "/agent/grocery/run", "/agent/grocery/suggest", "/wellness/agui", "/agent/wellness/run", "/agent/wellness/suggest"} {
		t.Run(path, func(t *testing.T) {
			tokens := newKrogerTokens()
			recorder := serveKroger(t, tokens, http.MethodPost, path, "kroger-user-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(krogerTokenHeader); got != "kroger-user-a" {
					t.Errorf("Kroger token = %q", got)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			if recorder.Code != http.StatusNoContent {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if !slices.Equal(tokens.checked, []string{"kroger-user-a"}) {
				t.Fatalf("checked=%v", tokens.checked)
			}
		})
	}
}

func TestKrogerTokenIsRejectedUnlessIssuedToTheCaller(t *testing.T) {
	for name, token := range map[string]string{
		"another user's token": "kroger-user-b",
		"invalid token":        "forged",
	} {
		t.Run(name, func(t *testing.T) {
			recorder := serveKroger(t, newKrogerTokens(), http.MethodPost, "/grocery/agui", token, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("run started with a rejected Kroger token")
			}))
			if recorder.Code != http.StatusUnauthorized || recorder.Body.String() != "{\"error\":\"invalid_kroger_token\"}" {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

// Only agent runs read the Kroger token. Other requests never see it, and a
// verifier outage can't break state, reconnect, or stop requests.
func TestKrogerTokenIsStrippedOutsideAgentRuns(t *testing.T) {
	for _, request := range []struct{ method, path string }{
		{http.MethodPost, "/grocery/agents/state"},
		{http.MethodPost, "/wellness/agents/state"},
		{http.MethodPost, "/agent/grocery/connect"},
		{http.MethodPost, "/agent/wellness/stop/thread-1"},
		{http.MethodPost, "/travel/agui"},
		{http.MethodPost, "/agent/travel/run"},
		{http.MethodGet, "/grocery/agui/capabilities"},
		{http.MethodGet, "/wellness/health"},
	} {
		t.Run(request.method+" "+request.path, func(t *testing.T) {
			tokens := newKrogerTokens()
			recorder := serveKroger(t, tokens, request.method, request.path, "kroger-user-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(krogerTokenHeader); got != "" {
					t.Errorf("Kroger token forwarded: %q", got)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			if recorder.Code != http.StatusNoContent {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			if len(tokens.checked) != 0 {
				t.Fatalf("unexpected verification of %v", tokens.checked)
			}
		})
	}
}

func TestKrogerTokenIsStrippedWithoutVerifier(t *testing.T) {
	recorder := serveKroger(t, nil, http.MethodPost, "/grocery/agui", "kroger-user-a", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(krogerTokenHeader); got != "" {
			t.Errorf("unverified Kroger token forwarded: %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestAgentRunsWithoutKrogerTokenRunWithoutKroger(t *testing.T) {
	tokens := newKrogerTokens()
	recorder := serveKroger(t, tokens, http.MethodPost, "/grocery/agui", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(krogerTokenHeader); got != "" {
			t.Errorf("Kroger token = %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	if recorder.Code != http.StatusNoContent || len(tokens.checked) != 0 {
		t.Fatalf("status=%d checked=%v", recorder.Code, tokens.checked)
	}
}

func TestGatewayFitnessAGUIRoute(t *testing.T) {
	fitnessAgent, err := fitness.New(fakeModel{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{Route: "fitness", AppName: fitness.AppName, Agent: fitnessAgent, StateDefaults: fitness.StateDefaults, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	sessions := session.InMemoryService()
	if _, err := sessions.Create(t.Context(), &session.CreateRequest{AppName: fitness.AppName, UserID: "user-a", SessionID: "fitness-thread", State: fitness.StateDefaults()}); err != nil {
		t.Fatal(err)
	}
	handler, err := New(config.Config{HTTP: config.HTTP{}}, Dependencies{Registry: registry, Sessions: sessions, Verifier: acceptingVerifier{}, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/fitness/agui", strings.NewReader(`{"threadId":"fitness-thread","runId":"run-1","state":{},"messages":[{"id":"m1","role":"user","content":"Plan my week"}],"tools":[],"context":[],"forwardedProps":{}}`))
	request.Header.Set("Authorization", "Bearer test")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "RUN_STARTED") || !strings.Contains(recorder.Body.String(), "RUN_FINISHED") {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestGatewayTravelRouteUsesExistingAGUIContract(t *testing.T) {
	travelAgent, err := travel.New(fakeModel{})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{Route: "travel", AppName: travel.AppName, Agent: travelAgent, StateDefaults: travel.StateDefaults, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(config.Config{HTTP: config.HTTP{}}, Dependencies{Registry: registry, Sessions: session.InMemoryService(), Verifier: acceptingVerifier{}, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/travel/agui/capabilities", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"persistentState":true`) || !strings.Contains(recorder.Body.String(), `"clientProvided":true`) {
		t.Fatalf("response = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestGatewayRootHealthChecksDatabaseWithoutCredentials(t *testing.T) {
	h := newGateway(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ready", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	checks, ok := got["checks"].(map[string]any)
	if !ok || checks["database"] != "ok" {
		t.Fatalf("checks = %#v", got["checks"])
	}
	for _, forbidden := range []string{"token", "secret", "key", "credential"} {
		if strings.Contains(strings.ToLower(rr.Body.String()), forbidden) {
			t.Fatalf("health response leaked a credential-shaped field: %s", rr.Body.String())
		}
	}
	assertRoute(t, h, http.MethodGet, "/health", http.StatusOK)
	assertRoute(t, h, http.MethodGet, "/live", http.StatusOK)
}

func TestGatewayRootHealthReportsDegradedOnFailingCheck(t *testing.T) {
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{
		Route: "public", AppName: publicAppName, Agent: newStubAgent(t, publicAppName), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{HTTP: config.HTTP{Origins: nil}}
	handler, err := New(cfg, Dependencies{
		Registry: registry, Sessions: session.InMemoryService(),
		Database: fakeHealth{err: context.DeadlineExceeded}, Now: time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertRoute(t, handler, http.MethodGet, "/ready", http.StatusServiceUnavailable)
	assertRoute(t, handler, http.MethodGet, "/health", http.StatusServiceUnavailable)
	assertRoute(t, handler, http.MethodGet, "/live", http.StatusOK)
}

func assertRoute(t *testing.T, h http.Handler, method, path string, want int) {
	t.Helper()
	assertRouteAs(t, h, method, path, "", want)
}

func assertRouteAs(t *testing.T, h http.Handler, method, path, token string, want int) {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"threadId":"route-test-thread"}`)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, rr.Code, want, rr.Body.String())
	}
}

func assertSuggestionRoute(t *testing.T, h http.Handler, path, token string, want int) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"threadId":"route-test-thread","runId":"route-test-run","messages":[]}`))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != want {
		t.Fatalf("POST %s = %d, want %d: %s", path, rr.Code, want, rr.Body.String())
	}
}

func TestSessionChecksShoppingOwner(t *testing.T) {
	for token, status := range map[string]int{"kroger-user-a": 200, "kroger-user-b": 401, "forged": 401} {
		recorder := serveKroger(t, newKrogerTokens(), http.MethodGet, "/session", token, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		if recorder.Code != status {
			t.Errorf("%s: %d", token, recorder.Code)
		}
	}
}

func TestGatewayCanRunImmediatelyAfterInterruptedDeployment(t *testing.T) {
	db, sessions := openMigratedDB(t, filepath.Join(t.TempDir(), "sessions.db"))
	a := newStubAgent(t, "travel_agent")
	// A previous gateway version left a live lease row behind.
	if _, err := db.SQL().ExecContext(t.Context(),
		"INSERT INTO agui_active_runs VALUES (?, 'user-a', 'interrupted', 'previous', 'active', 0, 1, 1, ?)",
		a.Name(), time.Now().Add(4*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	registry, err := agentruntime.NewRegistry(agentruntime.Entry{Route: "travel", AppName: a.Name(), Agent: a})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(config.Config{}, Dependencies{Registry: registry, Sessions: sessions, Verifier: acceptingVerifier{}, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"connect", "run"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/agent/travel/"+endpoint, strings.NewReader(`{"threadId":"interrupted","runId":"replacement","messages":[{"id":"m","role":"user","content":"hello"}]}`))
		ctx, cancel := context.WithTimeout(req.Context(), 3*time.Second)
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Bearer test")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		cancel()
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "RUN_FINISHED") {
			t.Fatalf("%s returned %d %s", endpoint, w.Code, w.Body.String())
		}
	}
}
