package travel

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestTRVLRejectsNonTLSRemoteEndpoint(t *testing.T) {
	_, err := NewTRVL("http://example.com/mcp", "token", nil).Tools(testReadonlyContext{Context: t.Context()})
	if err == nil {
		t.Fatal("non-TLS remote endpoint accepted")
	}
}

func TestTRVLDiscoveryWaitHonorsCancellationAndClose(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	set := NewTRVL(server.URL, "token", server.Client())
	defer func() { _ = set.Close() }()
	owner, cancelOwner := context.WithCancel(t.Context())
	defer cancelOwner()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = set.Tools(testReadonlyContext{Context: owner})
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("discovery did not start")
	}
	waiter, cancelWaiter := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancelWaiter()
	returned := make(chan error, 1)
	go func() { _, err := set.Tools(testReadonlyContext{Context: waiter}); returned <- err }()
	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("wait error = %v", err)
		}
	case <-time.After(time.Second):
		t.Error("waiter remained blocked behind another discovery")
	}
	cancelOwner()
	close(release)
	<-done
	if err := set.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := set.Tools(testReadonlyContext{Context: t.Context()}); !errors.Is(err, mcp.ErrConnectionClosed) {
		t.Fatalf("closed cache returned tools: %v", err)
	}
}

// trvlFixture serves one MCP tool and records the Authorization header of
// every request. With reject set it answers 401, as production TRVL does to a
// missing or wrong token.
func trvlFixture(t *testing.T, reject bool) (*httptest.Server, func() []string) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "trvl-fixture", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "search_flights", Description: "fixture"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, map[string]any, error) {
		return nil, map[string]any{"ok": true}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	var mu sync.Mutex
	var authorizations []string
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		mu.Unlock()
		if reject {
			w.Header().Set("WWW-Authenticate", `Bearer scope="trvl:read"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	return httpServer, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(authorizations)
	}
}

func TestTRVLSendsTokenAsBearerHeader(t *testing.T) {
	server, authorizations := trvlFixture(t, false)
	set := NewTRVL(server.URL, "trvl-secret", server.Client())
	t.Cleanup(func() { _ = set.Close() })

	tools, err := set.Tools(testReadonlyContext{Context: t.Context()})
	if err != nil || len(tools) != 1 {
		t.Fatalf("tools = %v, err = %v", tools, err)
	}
	if err := set.Health(t.Context()); err != nil {
		t.Fatalf("health with an accepted token = %v", err)
	}
	seen := authorizations()
	if len(seen) == 0 {
		t.Fatal("no request reached TRVL")
	}
	for _, header := range seen {
		if header != "Bearer trvl-secret" {
			t.Fatalf("Authorization = %q, want the configured bearer token on every request", header)
		}
	}
}

func TestTRVLWithoutTokenRunsWithoutTRVLTools(t *testing.T) {
	server, authorizations := trvlFixture(t, false)
	set := NewTRVL(server.URL, " ", server.Client())

	tools, err := set.Tools(testReadonlyContext{Context: t.Context()})
	if err != nil || len(tools) != 0 {
		t.Fatalf("tools = %v, err = %v; want no TRVL tools and no run failure", tools, err)
	}
	if err := set.Health(t.Context()); !errors.Is(err, ErrTRVLTokenMissing) {
		t.Fatalf("health = %v, want ErrTRVLTokenMissing", err)
	}
	if seen := authorizations(); len(seen) != 0 {
		t.Fatalf("sent %d unauthenticated requests to TRVL", len(seen))
	}
}

func TestTRVLRejectedTokenFailsHealthButNotRuns(t *testing.T) {
	server, authorizations := trvlFixture(t, true)
	set := NewTRVL(server.URL, "stale-token", server.Client())
	t.Cleanup(func() { _ = set.Close() })

	// Health probes TRVL itself, so it turns red before any travel run.
	if err := set.Health(t.Context()); !errors.Is(err, ErrTRVLUnauthorized) {
		t.Fatalf("health = %v, want ErrTRVLUnauthorized", err)
	}
	probed := len(authorizations())
	if probed == 0 {
		t.Fatal("health did not contact TRVL")
	}
	if err := set.Health(t.Context()); !errors.Is(err, ErrTRVLUnauthorized) {
		t.Fatalf("repeated health = %v, want ErrTRVLUnauthorized", err)
	}
	if again := len(authorizations()); again != probed {
		t.Fatalf("repeated health check contacted TRVL again (%d -> %d requests)", probed, again)
	}
	tools, err := set.Tools(testReadonlyContext{Context: t.Context()})
	if err != nil || len(tools) != 0 {
		t.Fatalf("tools = %v, err = %v; a rejected token must not fail the travel run", tools, err)
	}
}

type testReadonlyContext struct{ context.Context }

func (testReadonlyContext) UserContent() *genai.Content          { return nil }
func (testReadonlyContext) InvocationID() string                 { return "invocation" }
func (testReadonlyContext) AgentName() string                    { return AppName }
func (testReadonlyContext) ReadonlyState() session.ReadonlyState { return agentState{} }
func (testReadonlyContext) UserID() string                       { return "user" }
func (testReadonlyContext) AppName() string                      { return AppName }
func (testReadonlyContext) SessionID() string                    { return "thread" }
func (testReadonlyContext) Branch() string                       { return "" }

type agentState struct{}

func (agentState) Get(string) (any, error) { return nil, session.ErrStateKeyNotExist }
func (agentState) All() iter.Seq2[string, any] {
	return func(func(string, any) bool) {}
}
