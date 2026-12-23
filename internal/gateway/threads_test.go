package gateway

import (
	"context"
	json "encoding/json/v2"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/agui"
	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/config"
	"github.com/aranlucas/agents/internal/storage"

	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/artifact"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// tokenIsUser signs a caller in as the user their token names.
type tokenIsUser struct{}

func (tokenIsUser) Verify(_ context.Context, token string) (auth.Identity, error) {
	return auth.Identity{Subject: token, UserID: token}, nil
}

type threadGateway struct {
	http.Handler
	db        *storage.DB
	sessions  *storage.SessionService
	artifacts *storage.ArtifactService
	pending   *storage.PendingStore
}

// newThreadGateway serves travel and fitness agents that answer with llm, on
// a temporary SQLite file.
func newThreadGateway(t *testing.T, llm model.LLM) *threadGateway {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	sessions, err := db.NewSessionService()
	if err != nil {
		t.Fatal(err)
	}
	g := &threadGateway{db: db, sessions: sessions, artifacts: storage.NewArtifactService(db), pending: storage.NewPendingStore(db, time.Now)}
	var entries []agentruntime.Entry
	for _, route := range []string{"travel", "fitness"} {
		built, err := llmagent.New(llmagent.Config{Name: route + "_agent", Instruction: "test", Model: llm})
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, agentruntime.Entry{Route: route, AppName: built.Name(), Agent: built, Timeout: 20 * time.Second})
	}
	registry, err := agentruntime.NewRegistry(entries...)
	if err != nil {
		t.Fatal(err)
	}
	g.Handler, err = New(config.Config{}, Dependencies{
		Registry: registry, Sessions: sessions, Artifacts: g.artifacts, Pending: g.pending, Verifier: tokenIsUser{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// seed stores one row in every table that holds thread data.
func (g *threadGateway) seed(t *testing.T, app, user, thread string) {
	t.Helper()
	ctx := t.Context()
	created, err := g.sessions.Create(ctx, &session.CreateRequest{AppName: app, UserID: user, SessionID: thread, State: map[string]any{"session_name": thread}})
	if err != nil {
		t.Fatal(err)
	}
	event := session.NewEvent(ctx, "invocation")
	event.Author = app
	if err := g.sessions.AppendEvent(ctx, created.Session, event); err != nil {
		t.Fatal(err)
	}
	if _, err := g.artifacts.Save(ctx, &artifact.SaveRequest{AppName: app, UserID: user, SessionID: thread, FileName: "plan.md", Part: genai.NewPartFromText("plan")}); err != nil {
		t.Fatal(err)
	}
	if err := g.pending.Register(ctx, agui.ToolScope{AppName: app, UserID: user, ThreadID: thread}, "call-1", "confirm", nil); err != nil {
		t.Fatal(err)
	}
	key := agui.ActiveRunKey{AppName: app, UserID: user, ThreadID: thread}
	if err := g.sessions.BeginActiveRun(ctx, key, "run-1", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := g.sessions.AppendActiveRunEvent(ctx, key, "run-1", 0, []byte(`{"type":"RUN_STARTED"}`), false); err != nil {
		t.Fatal(err)
	}
}

// rows counts the thread's rows per table.
func (g *threadGateway) rows(t *testing.T, app, user, thread string) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for table, column := range map[string]string{
		"sessions": "id", "events": "session_id", "artifacts": "session_id",
		"pending_client_tools": "thread_id", "agui_active_runs": "thread_id", "agui_active_run_events": "thread_id",
	} {
		var count int
		if err := g.db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table+" WHERE app_name = ? AND user_id = ? AND "+column+" = ?", app, user, thread).Scan(&count); err != nil {
			t.Fatal(err)
		}
		counts[table] = count
	}
	return counts
}

func (g *threadGateway) assertRows(t *testing.T, app, user, thread string, want int) {
	t.Helper()
	for table, count := range g.rows(t, app, user, thread) {
		if count != want {
			t.Errorf("%s has %d rows for %s/%s/%s, want %d", table, count, app, user, thread, want)
		}
	}
}

func (g *threadGateway) call(t *testing.T, user, method, path, body string) (int, string) {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if user != "" {
		request.Header.Set("Authorization", "Bearer "+user)
	}
	recorder := httptest.NewRecorder()
	g.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func (g *threadGateway) deleteTrip(t *testing.T, user string, wantDeleted bool) {
	t.Helper()
	code, body := g.call(t, user, http.MethodDelete, "/threads/trip", `{"agentId":"travel"}`)
	var response struct {
		ThreadID string `json:"threadId"`
		Deleted  bool   `json:"deleted"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil || code != http.StatusOK || response.ThreadID != "trip" || response.Deleted != wantDeleted {
		t.Fatalf("%s deletes trip: %d %s, want deleted=%t", user, code, body, wantDeleted)
	}
}

func TestDeleteThreadRemovesOnlyThatThreadAndCanRepeat(t *testing.T) {
	g := newThreadGateway(t, fakeModel{})
	g.seed(t, "travel_agent", "user-a", "trip")
	g.seed(t, "travel_agent", "user-a", "other")
	g.seed(t, "fitness_agent", "user-a", "trip")
	g.seed(t, "travel_agent", "user-b", "trip")

	g.deleteTrip(t, "user-a", true)
	g.assertRows(t, "travel_agent", "user-a", "trip", 0)
	g.deleteTrip(t, "user-a", false)

	g.assertRows(t, "travel_agent", "user-a", "other", 1)
	g.assertRows(t, "fitness_agent", "user-a", "trip", 1)
	g.assertRows(t, "travel_agent", "user-b", "trip", 1)
}

func TestDeleteThreadDoesNotFindAnotherUsersThread(t *testing.T) {
	g := newThreadGateway(t, fakeModel{})
	g.seed(t, "travel_agent", "user-a", "trip")
	g.deleteTrip(t, "user-b", false)
	g.assertRows(t, "travel_agent", "user-a", "trip", 1)
}

func TestDeleteThreadRejectsInvalidRequests(t *testing.T) {
	g := newThreadGateway(t, fakeModel{})
	g.seed(t, "travel_agent", "user-a", "trip")
	for _, tc := range []struct {
		user, body string
		status     int
	}{
		{"", `{"agentId":"travel"}`, http.StatusUnauthorized},
		{"user-a", ``, http.StatusBadRequest},
		{"user-a", `{}`, http.StatusBadRequest},
		{"user-a", `{"agentId":"unknown"}`, http.StatusBadRequest},
	} {
		if code, body := g.call(t, tc.user, http.MethodDelete, "/threads/trip", tc.body); code != tc.status {
			t.Errorf("user %q body %q: %d %s, want %d", tc.user, tc.body, code, body, tc.status)
		}
	}
	g.assertRows(t, "travel_agent", "user-a", "trip", 1)
}

// A deletion that failed after the session was removed leaves other rows
// behind; asking again must still clear them.
func TestDeleteThreadClearsRowsLeftWithoutASession(t *testing.T) {
	g := newThreadGateway(t, fakeModel{})
	g.seed(t, "travel_agent", "user-a", "trip")
	if _, err := g.db.SQL().ExecContext(t.Context(), "DELETE FROM sessions WHERE user_id = 'user-a'"); err != nil {
		t.Fatal(err)
	}
	g.deleteTrip(t, "user-a", false)
	g.assertRows(t, "travel_agent", "user-a", "trip", 0)
}

// lingeringModel blocks until its run is canceled, then saves once more, as a
// tool that was already running would.
type lingeringModel struct {
	fakeModel
	started chan struct{}
	save    func()
}

func (m *lingeringModel) GenerateContent(ctx context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		close(m.started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		m.save()
		yield(nil, ctx.Err())
	}
}

func TestDeleteThreadStopsActiveRunBeforeDeleting(t *testing.T) {
	llm := &lingeringModel{started: make(chan struct{})}
	g := newThreadGateway(t, llm)
	llm.save = func() {
		if _, err := g.artifacts.Save(context.WithoutCancel(t.Context()), &artifact.SaveRequest{
			AppName: "travel_agent", UserID: "user-a", SessionID: "trip", FileName: "late.md", Part: genai.NewPartFromText("late"),
		}); err != nil {
			t.Error(err)
		}
	}
	run := make(chan string, 1)
	go func() {
		_, body := g.call(t, "user-a", http.MethodPost, "/agent/travel/run", `{"threadId":"trip","runId":"run-1","messages":[{"id":"m1","role":"user","content":"hello"}]}`)
		run <- body
	}()
	select {
	case <-llm.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run never reached the model")
	}

	g.deleteTrip(t, "user-a", true)
	select {
	case body := <-run:
		if !strings.Contains(body, "RUN_ERROR") || !strings.Contains(body, "canceled") {
			t.Errorf("the run was not stopped: %s", body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run is still active after its thread was deleted")
	}
	g.assertRows(t, "travel_agent", "user-a", "trip", 0)
}

func TestListThreadsWithoutAgentIDCoversEveryAgent(t *testing.T) {
	g := newThreadGateway(t, fakeModel{})
	g.seed(t, "travel_agent", "user-a", "trip")
	g.seed(t, "fitness_agent", "user-a", "workout")
	g.seed(t, "travel_agent", "user-b", "private")
	for path, want := range map[string][]string{
		"/threads":                 {"fitness/workout", "travel/trip"},
		"/threads?agentId=fitness": {"fitness/workout"},
	} {
		code, body := g.call(t, "user-a", http.MethodGet, path, "")
		var response struct {
			Threads []struct {
				ID      string `json:"id"`
				AgentID string `json:"agentId"`
			} `json:"threads"`
		}
		if err := json.Unmarshal([]byte(body), &response); err != nil || code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, code, body)
		}
		var got []string
		for _, thread := range response.Threads {
			got = append(got, thread.AgentID+"/"+thread.ID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("GET %s lists %v, want %v", path, got, want)
		}
	}
	if code, body := g.call(t, "user-a", http.MethodGet, "/threads?agentId=unknown", ""); code != http.StatusBadRequest {
		t.Errorf("unknown agent = %d %s", code, body)
	}
}
