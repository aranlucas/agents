package gateway

import (
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/auth/authtest"
	"github.com/aranlucas/agents/internal/config"
)

// newFakeModelServer is an OpenAI-compatible Chat Completions server. Its
// first answer calls set_trip_meta; once the request carries that tool's
// result, it answers with text.
func newFakeModelServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer dummy-zerorouter" || r.Header.Get("X-Zerorouter-Omit-Trace") != "1" {
			t.Errorf("unexpected model request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var request struct {
			Messages []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil || len(request.Messages) == 0 {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		chunks := []string{
			`{"id":"chat-1","model":"fake","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"set_trip_meta","arguments":"{\"destination\":\"Lisbon\",\"start_date\":\"2027-05-01\",\"end_date\":\"2027-05-04\",\"travelers\":2,\"budget_usd\":1500,\"headline\":\"Long weekend\"}"}}]},"finish_reason":"tool_calls"}]}`,
		}
		if last := request.Messages[len(request.Messages)-1]; last.Role == "tool" && last.ToolCallID == "call-1" {
			chunks = []string{
				`{"id":"chat-2","model":"fake","choices":[{"index":0,"delta":{"role":"assistant","content":"Lisbon is set."},"finish_reason":"stop"}]}`,
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range append(chunks, "[DONE]") {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
	}))
	t.Cleanup(server.Close)
	return server, requests
}

// TestGatewayCompletesToolCallConversation runs the production composition
// (configuration, migrated SQLite file, authored agents, provider client, and
// token verifier) over HTTP. Only the model provider and the shared auth's
// signing keys are local fakes.
func TestGatewayCompletesToolCallConversation(t *testing.T) {
	model, modelRequests := newFakeModelServer(t)
	issuer := authtest.NewServer(t)
	keys, err := auth.NewKeySet(issuer.JWKSURL(), issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"APP_ENV": "development", "MODEL_BASE_URL": model.URL + "/v1",
		"GROQ_API_KEY": "dummy-groq", "ZEROROUTER_API_KEY": "dummy-zerorouter",
		"DATABASE_PATH": filepath.Join(t.TempDir(), "agents.db"), "AUTH_AUDIENCE": authtest.Audience,
	}
	cfg, err := config.Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	startup := newStartupTimer()
	handler, closeGateway, err := compose(t.Context(), cfg, keys, &startup)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeGateway)
	gateway := httptest.NewServer(handler)
	t.Cleanup(gateway.Close)

	claims := authtest.Claims("user-a", time.Now())
	claims["iss"] = cfg.Auth.Issuer
	token := issuer.Sign(t, claims)
	call := func(method, path, body string) string {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, gateway.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := gateway.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		payload, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d %s (%v)", method, path, response.StatusCode, payload, err)
		}
		return string(payload)
	}

	call(http.MethodGet, "/ready", "")
	stream := call(http.MethodPost, "/agent/travel/run", `{"threadId":"trip","runId":"run-1","messages":[{"id":"m1","role":"user","content":"Plan Lisbon"}]}`)
	for _, want := range []string{"RUN_STARTED", "TOOL_CALL_START", "set_trip_meta", "TOOL_CALL_RESULT", "Lisbon is set.", "RUN_FINISHED"} {
		if !strings.Contains(stream, want) {
			t.Errorf("run stream is missing %s:\n%s", want, stream)
		}
	}
	if got := modelRequests.Load(); got != 2 {
		t.Errorf("model requests = %d, want the tool call and the answer", got)
	}

	var saved struct {
		ThreadExists bool `json:"threadExists"`
		State        struct {
			Destination string `json:"destination"`
			Travelers   int    `json:"travelers"`
		} `json:"state"`
	}
	if err := json.Unmarshal([]byte(call(http.MethodPost, "/travel/agents/state", `{"threadId":"trip"}`)), &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.ThreadExists || saved.State.Destination != "Lisbon" || saved.State.Travelers != 2 {
		t.Errorf("the tool call was not saved: %#v", saved)
	}
}
