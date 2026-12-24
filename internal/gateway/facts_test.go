package gateway

import (
	"bytes"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/auth/authtest"
	"github.com/aranlucas/agents/internal/config"
	"github.com/aranlucas/agents/internal/storage"
)

// factsGateway is the production composition with a scripted model that keeps
// what each request showed it.
type factsGateway struct {
	t        *testing.T
	url      string
	script   string
	database string
	issuer   *authtest.Server
	tokenIss string
	mu       sync.Mutex
	system   string
	messages string
	tools    string
}

func newFactsGateway(t *testing.T, legacyUserIDs string) *factsGateway {
	t.Helper()
	dir := t.TempDir()
	g := &factsGateway{t: t, script: filepath.Join(dir, "model.json"), database: filepath.Join(dir, "agents.db"), issuer: authtest.NewServer(t)}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = g.record(body)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err == nil {
			err = verifyModel(w, r, g.script)
		}
		if err != nil {
			t.Errorf("scripted model: %v", err)
		}
	}))
	t.Cleanup(model.Close)
	keys, err := auth.NewKeySet(g.issuer.JWKSURL(), g.issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"APP_ENV": "development", "MODEL_BASE_URL": model.URL + "/v1",
		"GROQ_API_KEY": "dummy-groq", "ZEROROUTER_API_KEY": "dummy-zerorouter",
		"DATABASE_PATH": g.database, "AUTH_AUDIENCE": authtest.Audience, "LEGACY_USER_IDS_BY_SUB": legacyUserIDs,
	}
	cfg, err := config.Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	g.tokenIss = cfg.Auth.Issuer
	startup := newStartupTimer()
	handler, closeGateway, err := compose(t.Context(), cfg, keys, &startup)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeGateway)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	g.url = server.URL
	return g
}

// record splits a Chat Completions or Responses request into the text with
// system authority, everything else, and the offered tools.
func (g *factsGateway) record(body []byte) error {
	type item struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
		Output  any    `json:"output"`
	}
	var request struct {
		Instructions string `json:"instructions"`
		Messages     []item `json:"messages"`
		Input        []item `json:"input"`
		Tools        any    `json:"tools"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	var system, messages strings.Builder
	system.WriteString(request.Instructions)
	for _, entry := range append(request.Messages, request.Input...) {
		text, err := json.Marshal([]any{entry.Content, entry.Output})
		if err != nil {
			return err
		}
		if entry.Role == "system" || entry.Role == "developer" {
			system.Write(text)
		} else {
			messages.Write(text)
		}
	}
	tools, err := json.Marshal(request.Tools)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.system, g.messages, g.tools = system.String(), messages.String(), string(tools)
	return nil
}

// say sends one message in a new conversation. The model runs script, then
// answers. It returns the event stream; the last model request is in g.
func (g *factsGateway) say(user, route, message, script string) string {
	g.t.Helper()
	if err := os.WriteFile(g.script, []byte(script), 0o600); err != nil {
		g.t.Fatal(err)
	}
	id := time.Now().Format("150405.000000000")
	body, err := json.Marshal(map[string]any{
		"threadId": "thread-" + id, "runId": "run-" + id,
		"messages": []any{map[string]any{"id": "m-" + id, "role": "user", "content": message}},
	})
	if err != nil {
		g.t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(g.t.Context(), http.MethodPost, g.url+"/agent/"+route, bytes.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	claims := authtest.Claims(user, time.Now())
	claims["iss"] = g.tokenIss
	request.Header.Set("Authorization", "Bearer "+g.issuer.Sign(g.t, claims))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	stream, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		g.t.Fatalf("%s %s = %d %s (%v)", user, route, response.StatusCode, stream, err)
	}
	return string(stream)
}

const (
	rememberShellfish = `{"calls":[{"name":"remember_fact","arguments":{"fact":"Allergic to shellfish","quote":"I'm allergic to shellfish"}}]}`
	justAnswer        = `{"text":"Hello."}`
)

func TestFactToldToOneAgentReachesTheOthers(t *testing.T) {
	g := newFactsGateway(t, "alice=user_2alice")
	g.say("alice", "wellness/run", "Please remember I’m allergic to shellfish.", rememberShellfish)

	for _, route := range []string{"grocery", "travel", "fitness", "wellness"} {
		g.say("alice", route+"/run", "Hi", justAnswer)
		if !strings.Contains(g.messages, "Allergic to shellfish") || !strings.Contains(g.messages, "wellness") {
			t.Errorf("%s did not see the fact: %s", route, g.messages)
		}
		if strings.Contains(g.system, "Allergic to shellfish") {
			t.Errorf("%s got the stored text with system authority", route)
		}
	}
	g.say("bob", "grocery/run", "Hi", justAnswer)
	if strings.Contains(g.messages, "shellfish") {
		t.Errorf("bob saw alice's fact: %s", g.messages)
	}

	// The row belongs to the account's existing user ID, like all other data.
	db, err := storage.Open(g.database)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var owner string
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT user_id FROM user_facts").Scan(&owner); err != nil || owner != "user_2alice" {
		t.Errorf("fact owner = %q, %v", owner, err)
	}
}

func TestAnyAgentCanListAndForgetAFactAnotherSaved(t *testing.T) {
	g := newFactsGateway(t, "")
	g.say("alice", "wellness/run", "Remember I'm allergic to shellfish", rememberShellfish)

	if stream := g.say("alice", "travel/run", "What do you remember about me?", `{"calls":[{"name":"list_facts","arguments":{}}]}`); !strings.Contains(stream, "Allergic to shellfish") {
		t.Errorf("travel did not list the fact: %s", stream)
	}
	forget := `{"calls":[{"name":"forget_facts","arguments":{"ids":[1]}}]}`
	if stream := g.say("bob", "travel/run", "Forget that", forget); !strings.Contains(stream, "fact_not_found") {
		t.Errorf("bob's forget: %s", stream)
	}
	g.say("alice", "travel/run", "Forget that", forget)
	g.say("alice", "grocery/run", "Hi", justAnswer)
	if strings.Contains(g.messages, "shellfish") {
		t.Errorf("grocery still sees the forgotten fact: %s", g.messages)
	}
}

func TestSuggestionsSeeFactsButCannotSaveThem(t *testing.T) {
	g := newFactsGateway(t, "")
	g.say("alice", "grocery/suggest", "Remember I'm allergic to shellfish", rememberShellfish)
	if strings.Contains(g.tools, "remember_fact") || strings.Contains(g.tools, "forget_facts") {
		t.Error("a suggestion was offered tools that change saved facts")
	}
	g.say("alice", "grocery/run", "Hi", justAnswer)
	if strings.Contains(g.messages, "Allergic to shellfish") {
		t.Fatalf("a suggestion saved a fact: %s", g.messages)
	}

	g.say("alice", "grocery/run", "Remember I'm allergic to shellfish", rememberShellfish)
	g.say("alice", "grocery/suggest", "Suggest something", justAnswer)
	if !strings.Contains(g.messages, "Allergic to shellfish") {
		t.Errorf("a suggestion ignored the saved fact: %s", g.messages)
	}
}
