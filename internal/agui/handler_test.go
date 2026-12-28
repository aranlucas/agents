package agui

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aranlucas/agents/internal/config"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/providererrors"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/getsentry/sentry-go"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// ---- golden test ----------------------------------------------------------

func TestHandlerStreamsResumeGoldenEvents(t *testing.T) {
	h := newTestGateway(t, &fakeModel{}, &fakeIDs{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", bytes.NewReader(readFixture(t, "conversation-request.json")))
	req.Header.Set("Accept", "text/event-stream")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Content-Type") != "text/event-stream" || rr.Header().Get("X-Accel-Buffering") != "no" || !rr.Flushed {
		t.Fatalf("SSE response was not configured for incremental flushing: headers=%v flushed=%t", rr.Header(), rr.Flushed)
	}
	assertSSEEqual(t, rr.Body.Bytes(), readFixture(t, "conversation-events.jsonl"))
}

// ---- malformed input --------------------------------------------------

func TestHandlerRejectsMalformedInput(t *testing.T) {
	h := newTestGateway(t, &fakeModel{}, &fakeIDs{})

	cases := map[string]string{
		"not json":           `{not valid json`,
		"multiple documents": `{"threadId":"thread-1","runId":"run-1"}{"threadId":"thread-2","runId":"run-2"}`,
		"missing threadId":   `{"runId":"run-1","messages":[]}`,
		"missing runId":      `{"threadId":"thread-1","messages":[]}`,
		"oversized":          `{"threadId":"thread-1","runId":"run-1"}` + strings.Repeat(" ", maxRunInputBytes),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
			}
			var payload map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if payload["error"] != "invalid_agui_input" {
				t.Fatalf("error = %q", payload["error"])
			}
			if strings.Contains(rr.Body.String(), "RUN_STARTED") {
				t.Fatalf("stream should not have started: %s", rr.Body.String())
			}
		})
	}
}

func TestSessionNameFromInput(t *testing.T) {
	cases := map[string]struct {
		input *types.RunAgentInput
		route string
		want  string
	}{
		"first prompt": {
			input: &types.RunAgentInput{Messages: []types.Message{{Role: types.RoleUser, Content: "  Plan   a trip to Japan  "}}},
			route: "travel", want: "Plan a trip to Japan",
		},
		"synthetic ready": {
			input: &types.RunAgentInput{Messages: []types.Message{{Role: types.RoleUser, Content: "ready"}}},
			route: "oral-boards", want: "Oral boards session",
		},
		"no user prompt": {
			input: &types.RunAgentInput{}, route: "travel", want: "Travel session",
		},
		"long prompt": {
			input: &types.RunAgentInput{Messages: []types.Message{{Role: types.RoleUser, Content: strings.Repeat("a", 70)}}},
			route: "travel", want: strings.Repeat("a", 63) + "…",
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			if got := sessionNameFromInput(test.input, test.route); got != test.want {
				t.Fatalf("sessionNameFromInput() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRestoreSessionPersistsNameInSessionState(t *testing.T) {
	sessions := newFakeSessionService()
	handler := &ADKHandler{sessions: sessions}
	entry := agentruntime.Entry{
		Route: "travel", AppName: "travel_agent",
		StateDefaults: func() map[string]any { return map[string]any{"itinerary": ""} },
	}
	created, err := handler.restoreSession(t.Context(), entry, "user-1", "thread-1", &types.RunAgentInput{
		Messages: []types.Message{{Role: types.RoleUser, Content: "Plan Japan"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	name, err := created.State().Get(sessionNameStateKey)
	if err != nil || name != "Plan Japan" {
		t.Fatalf("session name = %#v, err = %v", name, err)
	}
}

type getOverrideSessionService struct {
	session.Service
	getErr      error
	createCalls int
}

func requestWithSentryHub(t *testing.T, req *http.Request) (*http.Request, *sentry.MockTransport) {
	t.Helper()
	transport := &sentry.MockTransport{}
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:       "https://public@example.com/1",
		Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	hub := sentry.NewHub(client, sentry.NewScope())
	return req.WithContext(sentry.SetHubOnContext(req.Context(), hub)), transport
}

func (s *getOverrideSessionService) Get(context.Context, *session.GetRequest) (*session.GetResponse, error) {
	return nil, s.getErr
}

func (s *getOverrideSessionService) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	s.createCalls++
	return s.Service.Create(ctx, req)
}

func TestRestoreSessionCreatesOnlyWhenNotFound(t *testing.T) {
	entry := agentruntime.Entry{
		Route: "travel", AppName: "travel_agent",
		StateDefaults: func() map[string]any { return map[string]any{"itinerary": ""} },
	}

	t.Run("wrapped not found", func(t *testing.T) {
		sessions := &getOverrideSessionService{
			Service: newFakeSessionService(),
			getErr:  fmt.Errorf("database lookup: %w", session.ErrNotFound),
		}
		handler := &ADKHandler{sessions: sessions}
		created, err := handler.restoreSession(t.Context(), entry, "user-1", "thread-1", &types.RunAgentInput{})
		if err != nil {
			t.Fatal(err)
		}
		if created.ID() != "thread-1" || sessions.createCalls != 1 {
			t.Fatalf("session = %q, create calls = %d", created.ID(), sessions.createCalls)
		}
	})

	t.Run("ADK session service", func(t *testing.T) {
		sessions := session.InMemoryService()
		handler := &ADKHandler{sessions: sessions}
		created, err := handler.restoreSession(t.Context(), entry, "user-1", "thread-1", &types.RunAgentInput{})
		if err != nil {
			t.Fatal(err)
		}
		if created.ID() != "thread-1" {
			t.Fatalf("session = %q", created.ID())
		}
	})
}

func TestHandlerReturns500OnSessionGetFailure(t *testing.T) {
	backendErr := errors.New("database unavailable")
	sessions := &getOverrideSessionService{Service: newFakeSessionService(), getErr: backendErr}
	captured := &fakeCapturingModel{}
	a, err := llmagent.New(llmagent.Config{Name: "resume_agent", Instruction: "test", Model: captured})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewEntryHandler(agentruntime.Entry{
		Route: "resume", AppName: "resume_agent", Agent: a, Timeout: time.Second,
	}, sessions)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"threadId":"thread-error","runId":"run-error","messages":[]}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	req, transport := requestWithSentryHub(t, req)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	if rr.Body.String() != "{\"error\":\"session_unavailable\"}" {
		t.Fatalf("body = %q", rr.Body.String())
	}
	if sessions.createCalls != 0 {
		t.Fatalf("create calls = %d, want 0", sessions.createCalls)
	}
	if captured.request() != nil {
		t.Fatal("model was invoked after session restore failure")
	}
	if len(transport.Events()) != 1 {
		t.Fatalf("captured events = %d, want 1", len(transport.Events()))
	}
	event := transport.Events()[0]
	if event.Tags["operation"] != "session.restore" || event.Tags["agent.app_name"] != "resume_agent" || event.Tags["agent.route"] != "resume" || event.Tags["error.code"] != "session_unavailable" {
		t.Fatalf("captured tags = %#v", event.Tags)
	}
	if event.Contexts["operation"]["run_id"] != "run-error" || event.Contexts["operation"]["thread_id"] != "thread-error" {
		t.Fatalf("captured context = %#v", event.Contexts["operation"])
	}
}

func TestHandlerCapturesSessionSnapshotFailure(t *testing.T) {
	sessions := newFakeSessionService()
	_, err := sessions.Create(t.Context(), &session.CreateRequest{
		AppName: "resume_agent", UserID: "anon:thread-state-error", SessionID: "thread-state-error",
		State: map[string]any{"invalid": make(chan int)},
	})
	if err != nil {
		t.Fatal(err)
	}
	captured := &fakeCapturingModel{}
	a, err := llmagent.New(llmagent.Config{Name: "resume_agent", Instruction: "test", Model: captured})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewEntryHandler(agentruntime.Entry{
		Route: "resume", AppName: "resume_agent", Agent: a, Timeout: time.Second,
	}, sessions)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"threadId":"thread-state-error","runId":"run-state-error","messages":[]}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	req, transport := requestWithSentryHub(t, req)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError || rr.Body.String() != "{\"error\":\"session_unavailable\"}" {
		t.Fatalf("response = %d %q", rr.Code, rr.Body.String())
	}
	if captured.request() != nil {
		t.Fatal("model was invoked after session snapshot failure")
	}
	if len(transport.Events()) != 1 {
		t.Fatalf("captured events = %d, want 1", len(transport.Events()))
	}
	event := transport.Events()[0]
	if event.Tags["operation"] != "session.snapshot" || event.Tags["agent.app_name"] != "resume_agent" || event.Tags["agent.route"] != "resume" || event.Tags["error.code"] != "session_unavailable" {
		t.Fatalf("captured tags = %#v", event.Tags)
	}
	if event.Contexts["operation"]["run_id"] != "run-state-error" || event.Contexts["operation"]["thread_id"] != "thread-state-error" {
		t.Fatalf("captured context = %#v", event.Contexts["operation"])
	}
}

func TestStatelessHandlerStreamsWithoutArtificialPacing(t *testing.T) {
	a, err := llmagent.New(llmagent.Config{
		Name: "resume_agent", Instruction: "test", Model: &fakeSuggestionToolModel{},
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := agentruntime.Entry{Route: "resume", AppName: "resume_agent", Agent: a}
	stateless, err := NewStatelessEntryHandler(entry)
	if err != nil {
		t.Fatal(err)
	}
	if stateless.smoothing.Enabled || stateless.smoothing.ChunkDelay != 0 {
		t.Fatal("stateless streams must not add typewriter pacing")
	}
	conversational, err := NewEntryHandler(entry, session.InMemoryService())
	if err != nil {
		t.Fatal(err)
	}
	if conversational.smoothing != config.DefaultStreamSmoothing() {
		t.Fatal("conversational pacing changed")
	}
	custom := config.StreamSmoothing{Enabled: true, Chunking: "word", CharsPerChunk: 32, ChunkDelay: time.Millisecond}
	overridden, err := NewStatelessEntryHandler(entry, WithStreamSmoothing(custom))
	if err != nil {
		t.Fatal(err)
	}
	if overridden.smoothing != custom {
		t.Fatal("explicit pacing option was ignored")
	}
}

func TestStatelessHandlerUsesEphemeralSession(t *testing.T) {
	pending := newFakePending()
	a, err := llmagent.New(llmagent.Config{
		Name: "resume_agent", Instruction: "test", Model: &fakeSuggestionToolModel{},
		Toolsets: []tool.Toolset{NewAGUIToolset(pending)},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewStatelessEntryHandler(agentruntime.Entry{
		Route: "resume", AppName: "resume_agent", Agent: a, Timeout: time.Second,
	}, WithPendingTools(pending))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(types.RunAgentInput{
		ThreadID: "thread-suggest",
		RunID:    "run-suggest",
		Messages: []types.Message{{Role: types.RoleUser, Content: "Suggest what the user could say next."}},
		Tools:    []types.Tool{{Name: "copilotkitSuggest", Parameters: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", bytes.NewReader(payload))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"toolCallName":"copilotkitSuggest"`) {
		t.Fatalf("suggestion frontend tool was not emitted: %s", rr.Body.String())
	}
	listed, err := handler.sessions.List(t.Context(), &session.ListRequest{
		AppName: "resume_agent", UserID: "anon:thread-suggest",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Sessions) != 0 {
		t.Fatalf("ephemeral sessions remaining = %d, want 0", len(listed.Sessions))
	}
}

func TestStatelessHandlerStopsWritingAfterClientDisconnect(t *testing.T) {
	a, err := llmagent.New(llmagent.Config{Name: "resume_agent", Instruction: "test", Model: &fakeCapturingModel{}})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewStatelessEntryHandler(agentruntime.Entry{
		Route: "resume", AppName: "resume_agent", Agent: a, Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(`{"threadId":"thread-write-failure","runId":"run-write-failure","messages":[{"id":"user-1","role":"user","content":"suggest"}]}`))
	response := &failingStreamWriter{header: make(http.Header)}

	handler.ServeHTTP(response, request)

	if response.writes != 1 {
		t.Fatalf("response writes = %d, want one attempted write", response.writes)
	}
}

func TestHandlerCompletesWithoutModelInput(t *testing.T) {
	tests := map[string][]types.Message{
		"empty history":      nil,
		"trailing assistant": {{ID: "assistant-1", Role: types.RoleAssistant, Content: "Already answered."}},
	}
	for name, messages := range tests {
		t.Run(name, func(t *testing.T) {
			captured := &fakeCapturingModel{}
			handler := newTestGateway(t, captured, &fakeIDs{})
			payload, err := json.Marshal(types.RunAgentInput{
				ThreadID: "thread-no-input",
				RunID:    "run-no-input",
				Messages: messages,
				Tools: []types.Tool{{
					Name: "unused_client_tool", Parameters: map[string]any{"type": "object"},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", bytes.NewReader(payload))
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
			}
			out := rr.Body.String()
			started := strings.Index(out, "RUN_STARTED")
			snapshot := strings.Index(out, "STATE_SNAPSHOT")
			finished := strings.Index(out, "RUN_FINISHED")
			if started < 0 || snapshot < started || finished < snapshot {
				t.Fatalf("incomplete or unordered terminal stream: %s", out)
			}
			if strings.Contains(out, "RUN_ERROR") {
				t.Fatalf("unexpected RUN_ERROR: %s", out)
			}
			if captured.request() != nil {
				t.Fatal("model was invoked without fresh input")
			}
		})
	}
}

// ---- tool-result resume ------------------------------------------------

func TestHandlerResumesFromPendingClientToolResult(t *testing.T) {
	pending := newFakePending()
	ids := &fakeIDs{}
	h := newTestGateway(t, &fakeModel{}, ids, WithPendingTools(pending))

	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-resume", ThreadID: "thread-resume"}
	if err := pending.Register(t.Context(), scope, "call-9", "remember_fact", jsontext.Value(`{"note":"blue"}`)); err != nil {
		t.Fatalf("register pending: %v", err)
	}

	body := `{
		"threadId": "thread-resume",
		"runId": "run-resume",
		"state": {},
		"messages": [
			{"id": "tool-result-1", "role": "tool", "toolCallId": "call-9", "content": "{\"ok\":true}"}
		],
		"tools": [],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	out := rr.Body.String()
	if !strings.Contains(out, `"delta":"Got it"`) {
		t.Fatalf("expected streamed resume text, got: %s", out)
	}
	if !strings.Contains(out, "RUN_FINISHED") {
		t.Fatalf("expected RUN_FINISHED, got: %s", out)
	}
	if strings.Contains(out, "RUN_ERROR") {
		t.Fatalf("unexpected RUN_ERROR: %s", out)
	}
}

// ---- reasoning text -----------------------------------------------------

func TestHandlerStreamsReasoningText(t *testing.T) {
	ids := &fakeIDs{}
	h := newTestGateway(t, &fakeReasoningModel{}, ids)

	body := `{
		"threadId": "thread-reason",
		"runId": "run-reason",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "Think it through."}],
		"tools": [],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	out := rr.Body.String()
	for _, want := range []string{"REASONING_START", "REASONING_MESSAGE_START", `"delta":"thinking..."`, "REASONING_MESSAGE_END", "REASONING_END", `"delta":"Here is the answer."`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output: %s", want, out)
		}
	}
}

func TestHandlerRecoversStreamingPanicAsSanitizedTerminalRunError(t *testing.T) {
	h := newTestGateway(t, &fakePanicModel{}, &fakeIDs{}, WithStreamSmoothing(config.StreamSmoothing{Enabled: false}))
	body := `{"threadId":"thread-panic","runId":"run-panic","messages":[{"id":"user-1","role":"user","content":"start"}]}`
	recorder := httptest.NewRecorder()
	request, transport := requestWithSentryHub(t, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body)))
	h.ServeHTTP(recorder, request)

	frames := parseSSEFrames(t, recorder.Body.Bytes())
	assertAGUISequence(t, frames)
	out := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(out, "RUN_ERROR") || strings.Contains(out, "RUN_FINISHED") {
		t.Fatalf("panic stream = %d %s", recorder.Code, out)
	}
	if strings.Contains(out, "panic-secret-value") || strings.Contains(out, "goroutine") {
		t.Fatalf("panic details leaked to client: %s", out)
	}
	if len(transport.Events()) != 1 {
		t.Fatalf("captured panic events = %d, want 1", len(transport.Events()))
	}
	captured := transport.Events()[0]
	if captured.Tags["operation"] != "agent.run" || captured.Tags["agent.route"] != "resume" || captured.Tags["error.code"] != "internal_error" {
		t.Fatalf("captured panic tags = %#v", captured.Tags)
	}
}

// ---- sanitized RUN_ERROR -------------------------------------------------

func TestHandlerEndsWithSanitizedRunErrorOnUpstreamFailure(t *testing.T) {
	const secret = "sk-super-secret-provider-key-should-never-leak"
	ids := &fakeIDs{}
	h := newTestGateway(t, &fakeErrorModel{err: fmt.Errorf("upstream 401 for api key %s", secret)}, ids)

	body := `{
		"threadId": "thread-error",
		"runId": "run-error",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "Hello"}],
		"tools": [],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	out := rr.Body.String()
	if strings.Contains(out, secret) {
		t.Fatalf("leaked secret in RUN_ERROR output: %s", out)
	}
	if !strings.Contains(out, "RUN_ERROR") {
		t.Fatalf("expected RUN_ERROR: %s", out)
	}
	if strings.Contains(out, "RUN_FINISHED") {
		t.Fatalf("must not emit RUN_FINISHED after RUN_ERROR: %s", out)
	}
}

func TestHandlerTurnsADKResponseErrorIntoSanitizedTerminalRunError(t *testing.T) {
	const secret = "provider-secret-message"
	h := newTestGateway(t, &fakeADKResponseErrorModel{message: secret}, &fakeIDs{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(`{"threadId":"thread-adk-error","runId":"run-adk-error","messages":[{"id":"user-1","role":"user","content":"hello"}]}`))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	frames := parseSSEFrames(t, rr.Body.Bytes())
	assertAGUISequence(t, frames)
	body := rr.Body.String()
	if strings.Contains(body, secret) || strings.Contains(body, "RUN_FINISHED") || !strings.Contains(body, "RUN_ERROR") {
		t.Fatalf("ADK response error stream was not sanitized and terminal: %s", body)
	}
}

func TestHandlerCapturesActionableProviderFailure(t *testing.T) {
	providerError := &fakeProviderError{
		metadata: providererrors.Metadata{Provider: "zerorouter", Model: "auto", Status: http.StatusNotFound, Kind: providererrors.NotFound},
	}
	h := newTestGateway(t, &fakeErrorModel{err: providerError}, &fakeIDs{})
	body := `{
		"threadId": "thread-provider-error",
		"runId": "run-provider-error",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "Hello"}],
		"tools": [],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	req, transport := requestWithSentryHub(t, req)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	frames := parseSSEFrames(t, rr.Body.Bytes())
	last, ok := frames[len(frames)-1].(map[string]any)
	if !ok || last["type"] != "RUN_ERROR" || last["code"] != "provider_not_found" || last["message"] != "the agent's model is temporarily unavailable" {
		t.Fatalf("last frame = %#v; body=%s", frames[len(frames)-1], rr.Body.String())
	}
	if len(transport.Events()) != 1 {
		t.Fatalf("captured events = %d, want one", len(transport.Events()))
	}
	event := transport.Events()[0]
	if event.Tags["error.code"] != "provider_not_found" || event.Tags["provider.name"] != "zerorouter" ||
		event.Tags["provider.model"] != "auto" || event.Tags["provider.status_code"] != "404" {
		t.Fatalf("captured tags = %#v", event.Tags)
	}
	wantFingerprint := []string{
		"agent.run", "resume", "provider", "zerorouter", "auto", "not_found", "404",
	}
	if !reflect.DeepEqual(event.Fingerprint, wantFingerprint) {
		t.Fatalf("fingerprint = %#v, want %#v", event.Fingerprint, wantFingerprint)
	}
}

func TestStopDuringChunkDelayClosesLiveAndReplayedText(t *testing.T) {
	for name, llm := range map[string]model.LLM{
		"one-shot": &fakeCapturingModel{},
		"partial":  &fakeReasoningModel{},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				active := newActiveRuns()
				h := newTestGateway(t, llm, &fakeIDs{}, withActiveRuns(active), WithStreamSmoothing(config.StreamSmoothing{
					Enabled: true, Chunking: "char", CharsPerChunk: 1, ChunkDelay: time.Second,
				}))
				body := `{"threadId":"thread","runId":"run","messages":[{"id":"user","role":"user","content":"hello"}]}`
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
				live := httptest.NewRecorder()
				go h.ServeHTTP(live, req)
				// Stop while the second chunk is waiting on the fake clock.
				synctest.Wait()
				key := runKey{AppName: "resume_agent", AgentRoute: "resume", UserID: "anon:thread", ThreadID: "thread"}
				run := active.lookup(key)
				if run == nil || !active.stop(key) {
					t.Fatalf("no active run during chunk delay: %s", live.Body)
				}
				replay := httptest.NewRecorder()
				emitter := newReplayAwareEmitter(replay, nil)
				if err := run.replay(t.Context(), func(data []byte) error {
					return emitter.emitEncoded(t.Context(), data)
				}); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(live.Body.Bytes(), replay.Body.Bytes()) {
					t.Fatalf("live and replay differ: %s vs %s", live.Body, replay.Body)
				}
				frames := parseSSEFrames(t, live.Body.Bytes())
				assertAGUISequence(t, frames)
				want := []string{"TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT", "TEXT_MESSAGE_END", "RUN_ERROR"}
				if len(frames) < len(want) {
					t.Fatalf("incomplete stream: %s", live.Body)
				}
				for i, frame := range frames[len(frames)-len(want):] {
					if frame.(map[string]any)["type"] != want[i] {
						t.Fatalf("expected stream to end with %v: %s", want, live.Body)
					}
				}
				if frames[len(frames)-1].(map[string]any)["code"] != "canceled" {
					t.Fatalf("expected one chunk closed before cancellation: %s", live.Body)
				}
			})
		})
	}
}

func TestHandlerTimeoutStillEmitsOneTerminalRunError(t *testing.T) {
	ids := &fakeIDs{}
	h := newTestGatewayWithToolsetsAndTimeout(t, &fakeTimeoutModel{}, ids, nil, 20*time.Millisecond)

	body := `{
		"threadId": "thread-timeout",
		"runId": "run-timeout",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "Wait forever"}],
		"tools": [],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}

	frames := parseSSEFrames(t, rr.Body.Bytes())
	terminalCount := 0
	for _, frame := range frames {
		event, ok := frame.(map[string]any)
		if !ok {
			continue
		}
		if event["type"] == "RUN_ERROR" || event["type"] == "RUN_FINISHED" {
			terminalCount++
		}
	}
	last, ok := frames[len(frames)-1].(map[string]any)
	if !ok || last["type"] != "RUN_ERROR" || last["code"] != "timeout" {
		t.Fatalf("last frame = %#v, want timeout RUN_ERROR; body=%s", frames[len(frames)-1], rr.Body.String())
	}
	if terminalCount != 1 {
		t.Fatalf("terminal event count = %d, want 1; body=%s", terminalCount, rr.Body.String())
	}
}

// ---- AG-UI client tools reach the running agent (Finding 1a) -------------

// TestHandlerWiresRequestClientToolsIntoRunningAgent proves that an AG-UI
// request's tools declarations become callable tools for that run: the
// agent under test has no static "highlight_row" tool, only a
// AGUIToolset resolving it dynamically from the request's
// declared tools. If the handler failed to overlay the client tools state
// key before Runner.Run, ADK would fail to find "highlight_row" when the
// fake model calls it and the stream would end in RUN_ERROR instead of
// carrying TOOL_CALL_START/ARGS/END.
func TestHandlerWiresRequestClientToolsIntoRunningAgent(t *testing.T) {
	pending := newFakePending()
	ids := &fakeIDs{}
	h := newTestGatewayWithToolsets(t, &fakeClientToolModel{}, ids, []tool.Toolset{NewAGUIToolset(pending)}, WithPendingTools(pending))

	body := `{
		"threadId": "thread-highlight",
		"runId": "run-highlight",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "Highlight row 42."}],
		"tools": [{"name": "highlight_row", "description": "Highlight a table row in the UI.", "parameters": {"type": "object", "properties": {"row": {"type": "string"}}}}],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	out := rr.Body.String()
	for _, want := range []string{
		`"type":"TOOL_CALL_START"`,
		`"type":"TOOL_CALL_ARGS"`,
		`"type":"TOOL_CALL_END"`,
		`"toolCallId":"call-highlight-1"`,
		`"toolCallName":"highlight_row"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in output: %s", want, out)
		}
	}
	if strings.Contains(out, "RUN_ERROR") {
		t.Fatalf("unexpected RUN_ERROR (client tool wiring failed): %s", out)
	}
	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-highlight", ThreadID: "thread-highlight"}
	if _, ok := pending.pending[key(scope, "call-highlight-1")]; !ok {
		t.Fatalf("expected call-highlight-1 to be registered in the pending store")
	}
}

// TestHandlerRejectsClientToolsWithoutPendingStore proves the handler
// fails a request declaring client tools before starting the SSE stream
// when it has no PendingTools configured — silently running without the
// declared tools would be worse than a clear 400.
func TestHandlerRejectsClientToolsWithoutPendingStore(t *testing.T) {
	ids := &fakeIDs{}
	h := newTestGateway(t, &fakeClientToolModel{}, ids) // no WithPendingTools

	body := `{
		"threadId": "thread-no-pending",
		"runId": "run-no-pending",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "Highlight row 42."}],
		"tools": [{"name": "highlight_row", "description": "Highlight a table row in the UI.", "parameters": {"type": "object", "properties": {}}}],
		"context": [],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "RUN_STARTED") {
		t.Fatalf("stream should not have started: %s", rr.Body.String())
	}
}

// ---- AG-UI context reaches the model (Finding 1b) -------------------------

// TestHandlerForwardsAGUIContextToModel proves input.context entries
// reach the model's request, not just session state.
func TestHandlerForwardsAGUIContextToModel(t *testing.T) {
	ids := &fakeIDs{}
	captured := &fakeCapturingModel{}
	h := newTestGateway(t, captured, ids)

	body := `{
		"threadId": "thread-context",
		"runId": "run-context",
		"state": {},
		"messages": [{"id": "user-1", "role": "user", "content": "What page am I on?"}],
		"tools": [],
		"context": [{"description": "current_page", "value": "/dashboard/settings"}],
		"forwardedProps": null
	}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/resume/agui", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	req2 := captured.request()
	if req2 == nil {
		t.Fatal("model never received a request")
	}
	var found bool
	for _, content := range req2.Contents {
		if content == nil {
			continue
		}
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			if strings.Contains(part.Text, "current_page") && strings.Contains(part.Text, "/dashboard/settings") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("AG-UI context not present in model request contents: %#v", req2.Contents)
	}
}

// ---- test gateway construction -------------------------------------------

func newTestGateway(t *testing.T, m model.LLM, ids events.IDGenerator, opts ...Option) http.Handler {
	t.Helper()
	return newTestGatewayWithToolsets(t, m, ids, nil, opts...)
}

// newTestGatewayWithToolsets is newTestGateway plus the ability to attach
// extra tool.Toolsets (e.g. an AGUIToolset) to the agent at
// construction time — the same thing production agent wiring must do to
// support AG-UI client tools (see client_tools.go's
// AGUIToolset doc comment).
func newTestGatewayWithToolsets(t *testing.T, m model.LLM, ids events.IDGenerator, toolsets []tool.Toolset, opts ...Option) http.Handler {
	t.Helper()
	return newTestGatewayWithToolsetsAndTimeout(t, m, ids, toolsets, 5*time.Second, opts...)
}

func newTestGatewayWithToolsetsAndTimeout(t *testing.T, m model.LLM, ids events.IDGenerator, toolsets []tool.Toolset, timeout time.Duration, opts ...Option) http.Handler {
	t.Helper()
	a, err := llmagent.New(llmagent.Config{
		Name:        "resume_agent",
		Instruction: "test resume agent",
		Model:       m,
		Tools:       []tool.Tool{rememberTool(t)},
		Toolsets:    toolsets,
	})
	if err != nil {
		t.Fatalf("build agent: %v", err)
	}
	entry := agentruntime.Entry{
		Route:   "resume",
		AppName: "resume_agent",
		Agent:   a,
		Timeout: timeout,
	}
	sessions := newFakeSessionService()
	allOpts := append([]Option{WithIDGenerator(ids), WithStreamSmoothing(config.StreamSmoothing{Enabled: false})}, opts...)
	handler, err := NewEntryHandler(entry, sessions, allOpts...)
	if err != nil {
		t.Fatalf("build AG-UI handler: %v", err)
	}
	return handler
}

// ---- fake tool ------------------------------------------------------------

type rememberArgs struct {
	Note string `json:"note"`
}

type rememberResult struct {
	OK bool `json:"ok"`
}

func rememberTool(t *testing.T) tool.Tool {
	t.Helper()
	built, err := functiontool.New[rememberArgs, rememberResult](functiontool.Config{
		Name:        "remember_fact",
		Description: "Persist a fact to session state.",
	}, func(ctx agent.Context, args rememberArgs) (rememberResult, error) {
		if err := ctx.State().Set("favorite_color", args.Note); err != nil {
			return rememberResult{}, err
		}
		return rememberResult{OK: true}, nil
	})
	if err != nil {
		t.Fatalf("build remember_fact tool: %v", err)
	}
	return built
}

// ---- fake models ------------------------------------------------------------

// fakeModel simulates a two-turn tool round trip: the first call
// (fresh contents, no FunctionResponse yet) asks to call remember_fact; the
// second call (contents include a FunctionResponse) streams a short
// confirmation.
type fakeModel struct{}

func (m *fakeModel) Name() string { return "fake-resume-model" }

func (*fakeModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if hasFunctionResponse(req.Contents) {
			if !yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "Got it"}}}, Partial: true}, nil) {
				return
			}
			yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "Got it, saved!"}}}, TurnComplete: true}, nil)
			return
		}
		yield(&model.LLMResponse{
			Content: &genai.Content{Role: "model", Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "remember_fact", Args: map[string]any{"note": "blue"}},
			}}},
			TurnComplete: true,
		}, nil)
	}
}

// fakeReasoningModel streams a reasoning delta followed by a plain-text answer.
type fakeReasoningModel struct{}

func (m *fakeReasoningModel) Name() string { return "fake-reasoning-model" }

func (*fakeReasoningModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeReasoningModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if !yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "thinking...", Thought: true}}}, Partial: true}, nil) {
			return
		}
		if !yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "Here is the answer."}}}, Partial: true}, nil) {
			return
		}
		yield(&model.LLMResponse{
			Content: &genai.Content{Role: "model", Parts: []*genai.Part{
				{Text: "thinking...", Thought: true},
				{Text: "Here is the answer."},
			}},
			TurnComplete: true,
		}, nil)
	}
}

// fakeErrorModel always fails, simulating an upstream provider failure.
type fakeErrorModel struct{ err error }

func (m *fakeErrorModel) Name() string { return "fake-error-model" }

func (*fakeErrorModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeErrorModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(nil, m.err)
	}
}

type fakeADKResponseErrorModel struct{ message string }

func (*fakeADKResponseErrorModel) Name() string { return "fake-adk-response-error" }

func (*fakeADKResponseErrorModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeADKResponseErrorModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{ErrorCode: "429", ErrorMessage: m.message}, nil)
	}
}

type fakePanicModel struct{}

func (*fakePanicModel) Name() string { return "fake-panic" }

func (*fakePanicModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (*fakePanicModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "started"}}}, Partial: true}, nil)
		panic("panic-secret-value")
	}
}

type fakeProviderError struct{ metadata providererrors.Metadata }

func (*fakeProviderError) Error() string { return "safe provider failure" }

func (e *fakeProviderError) ProviderFailure() providererrors.Metadata { return e.metadata }

// fakeTimeoutModel waits for the handler's per-entry execution deadline and
// then returns that context error. The handler must use a separate terminal
// write context or the SSE encoder will reject the final RUN_ERROR frame.
type fakeTimeoutModel struct{}

func (*fakeTimeoutModel) Name() string { return "fake-timeout-model" }

func (*fakeTimeoutModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (*fakeTimeoutModel) GenerateContent(ctx context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		<-ctx.Done()
		yield(nil, ctx.Err())
	}
}

// fakeClientToolModel emits a function call for a tool name that has no
// static ADK tool — only an AGUIToolset resolving the
// request's AG-UI tool declarations can make this callable. Used to prove
// input.Tools actually reaches the running agent (Finding 1a). Mirrors
// fakeModel's two-turn shape: the wrapped client proxy tool
// returns a non-nil {"status":"pending",...} acknowledgment immediately
// (see client_tools.go), so the *next* LLM turn already has a
// FunctionResponse in its contents — a well-behaved model responds to the
// user instead of reissuing the identical call.
type fakeClientToolModel struct{}

func (m *fakeClientToolModel) Name() string { return "fake-client-tool-model" }

func (*fakeClientToolModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeClientToolModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if hasFunctionResponse(req.Contents) {
			yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "Highlighting row 42."}}}, TurnComplete: true}, nil)
			return
		}
		yield(&model.LLMResponse{
			Content: &genai.Content{Role: "model", Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{ID: "call-highlight-1", Name: "highlight_row", Args: map[string]any{"row": "42"}},
			}}},
			TurnComplete: true,
		}, nil)
	}
}

type fakeSuggestionToolModel struct{}

func (m *fakeSuggestionToolModel) Name() string { return "fake-suggestion-tool-model" }

func (*fakeSuggestionToolModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeSuggestionToolModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if hasFunctionResponse(req.Contents) {
			yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "Suggestions ready."}}}, TurnComplete: true}, nil)
			return
		}
		yield(&model.LLMResponse{
			Content: &genai.Content{Role: "model", Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{ID: "call-suggest-1", Name: "copilotkitSuggest", Args: map[string]any{
					"suggestions": []any{map[string]any{"title": "Ask about Lucas", "message": "What has Lucas shipped?"}},
				}},
			}}},
			TurnComplete: true,
		}, nil)
	}
}

// fakeCapturingModel records the LLMRequest it receives (so a test can
// assert on req.Contents) and returns a short fixed reply.
type fakeCapturingModel struct {
	mu  sync.Mutex
	got *model.LLMRequest
}

func (m *fakeCapturingModel) Name() string { return "fake-capturing-model" }

func (m *fakeCapturingModel) request() *model.LLMRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.got
}

func (*fakeCapturingModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *fakeCapturingModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	m.mu.Lock()
	m.got = req
	m.mu.Unlock()
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "ok"}}}, TurnComplete: true}, nil)
	}
}

func hasFunctionResponse(contents []*genai.Content) bool {
	for _, content := range contents {
		if content == nil {
			continue
		}
		for _, part := range content.Parts {
			if part != nil && part.FunctionResponse != nil {
				return true
			}
		}
	}
	return false
}

// ---- fake pending client-tool store ---------------------------------------

type fakePendingRecord struct {
	name string
	args jsontext.Value
}

type fakePending struct {
	mu      sync.Mutex
	pending map[string]fakePendingRecord
}

func newFakePending() *fakePending {
	return &fakePending{pending: make(map[string]fakePendingRecord)}
}

func (p *fakePending) Register(ctx context.Context, scope ToolScope, callID, toolName string, args jsontext.Value) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending[key(scope, callID)] = fakePendingRecord{name: toolName, args: append(jsontext.Value(nil), args...)}
	return nil
}

func (p *fakePending) RegisterBatch(ctx context.Context, scope ToolScope, calls []PendingToolCall) error {
	for _, call := range calls {
		if err := p.Register(ctx, scope, call.CallID, call.ToolName, call.Args); err != nil {
			return err
		}
	}
	return nil
}

func (p *fakePending) ClaimBatch(_ context.Context, _ auth.Identity, scope ToolScope, results []PendingToolResult) ([]*genai.FunctionResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	responses := make([]*genai.FunctionResponse, 0, len(results))
	for _, result := range results {
		record, ok := p.pending[key(scope, result.CallID)]
		if !ok {
			return nil, ErrPendingToolNotFound
		}
		var response map[string]any
		if json.Unmarshal(result.Payload, &response) != nil || response == nil {
			return nil, ErrPendingToolNotFound
		}
		response["_agui_request"] = record.args
		responses = append(responses, &genai.FunctionResponse{ID: result.CallID, Name: record.name, Response: response})
	}
	for _, result := range results {
		delete(p.pending, key(scope, result.CallID))
	}
	return responses, nil
}

func key(scope ToolScope, callID string) string {
	return scope.AppName + "\x00" + scope.ThreadID + "\x00" + callID
}

// ---- fake session service --------------------------------------------------

type fakeState struct {
	mu     sync.RWMutex
	values map[string]any
}

func newFakeState(initial map[string]any) *fakeState {
	values := make(map[string]any, len(initial))
	maps.Copy(values, initial)
	return &fakeState{values: values}
}

func (s *fakeState) Get(key string) (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.values[key]
	if !ok {
		return nil, session.ErrStateKeyNotExist
	}
	return value, nil
}

func (s *fakeState) Set(key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	return nil
}

func (s *fakeState) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		s.mu.RLock()
		copied := make(map[string]any, len(s.values))
		maps.Copy(copied, s.values)
		s.mu.RUnlock()
		for k, v := range copied {
			if !yield(k, v) {
				return
			}
		}
	}
}

type fakeSession struct {
	id, appName, userID string
	state               *fakeState
	mu                  sync.RWMutex
	events              []*session.Event
	updated             time.Time
}

func (s *fakeSession) ID() string             { return s.id }
func (s *fakeSession) AppName() string        { return s.appName }
func (s *fakeSession) UserID() string         { return s.userID }
func (s *fakeSession) State() session.State   { return s.state }
func (s *fakeSession) Events() session.Events { return (*fakeEvents)(s) }
func (s *fakeSession) LastUpdateTime() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.updated
}

type fakeEvents fakeSession

func (e *fakeEvents) All() iter.Seq[*session.Event] {
	return func(yield func(*session.Event) bool) {
		e.mu.RLock()
		events := append([]*session.Event(nil), e.events...)
		e.mu.RUnlock()
		for _, event := range events {
			if !yield(event) {
				return
			}
		}
	}
}
func (e *fakeEvents) Len() int { e.mu.RLock(); defer e.mu.RUnlock(); return len(e.events) }
func (e *fakeEvents) At(i int) *session.Event {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.events[i]
}

// fakeSessionService is an in-memory session.Service double. It returns ADK's
// not-found sentinel like the production storage.SessionService. It separates
// the persisted backing state from the in-flight session's state so a
// temp: key applied mid-invocation never leaks into a later Get.
type fakeSessionService struct {
	mu        sync.Mutex
	persisted map[string]map[string]any
	events    map[string][]*session.Event
}

func newFakeSessionService() *fakeSessionService {
	return &fakeSessionService{persisted: make(map[string]map[string]any), events: make(map[string][]*session.Event)}
}

// seedEvents installs a session's event history directly, bypassing
// AppendEvent, so tests can exercise message reconstruction (see
// messages.go's eventsToMessages) without driving a full agent run. The
// session must already exist (via Create) for the corresponding Get to
// succeed.
func (f *fakeSessionService) seedEvents(app, user, id string, events ...*session.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events[sessionKey(app, user, id)] = events
}

func sessionKey(app, user, id string) string { return app + "\x00" + user + "\x00" + id }

func (f *fakeSessionService) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := req.SessionID
	if id == "" {
		id = fmt.Sprintf("session-%d", len(f.persisted)+1)
	}
	k := sessionKey(req.AppName, req.UserID, id)
	state := make(map[string]any, len(req.State))
	maps.Copy(state, req.State)
	f.persisted[k] = state
	sess := &fakeSession{id: id, appName: req.AppName, userID: req.UserID, state: newFakeState(state), updated: time.Now()}
	return &session.CreateResponse{Session: sess}, nil
}

func (f *fakeSessionService) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := sessionKey(req.AppName, req.UserID, req.SessionID)
	state, ok := f.persisted[key]
	if !ok {
		return nil, session.ErrNotFound
	}
	events := append([]*session.Event(nil), f.events[key]...)
	sess := &fakeSession{id: req.SessionID, appName: req.AppName, userID: req.UserID, state: newFakeState(state), events: events, updated: time.Now()}
	return &session.GetResponse{Session: sess}, nil
}

func (f *fakeSessionService) List(ctx context.Context, req *session.ListRequest) (*session.ListResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := &session.ListResponse{}
	prefix := req.AppName + "\x00" + req.UserID + "\x00"
	for key, state := range f.persisted {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		id := strings.TrimPrefix(key, prefix)
		result.Sessions = append(result.Sessions, &fakeSession{
			id: id, appName: req.AppName, userID: req.UserID,
			state: newFakeState(state), events: append([]*session.Event(nil), f.events[key]...), updated: time.Now(),
		})
	}
	return result, nil
}

func (f *fakeSessionService) Delete(ctx context.Context, req *session.DeleteRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.persisted, sessionKey(req.AppName, req.UserID, req.SessionID))
	return nil
}

func (f *fakeSessionService) AppendEvent(ctx context.Context, curSession session.Session, event *session.Event) error {
	if event.Partial {
		return nil
	}
	fs, ok := curSession.(*fakeSession)
	if !ok {
		return fmt.Errorf("unexpected session type %T", curSession)
	}
	sessKey := sessionKey(fs.appName, fs.userID, fs.id)
	f.mu.Lock()
	persisted, ok := f.persisted[sessKey]
	f.mu.Unlock()
	if !ok {
		return session.ErrNotFound
	}
	for key, value := range event.Actions.StateDelta {
		_ = fs.state.Set(key, value)
		if !strings.HasPrefix(key, session.KeyPrefixTemp) {
			f.mu.Lock()
			persisted[key] = value
			f.mu.Unlock()
		}
	}
	fs.mu.Lock()
	fs.events = append(fs.events, event)
	fs.updated = time.Now()
	fs.mu.Unlock()
	f.mu.Lock()
	f.events[sessKey] = append(f.events[sessKey], event)
	f.mu.Unlock()
	return nil
}

// ---- deterministic ID generator --------------------------------------------

type fakeIDs struct {
	mu sync.Mutex
	n  int
}

func (g *fakeIDs) next(prefix string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	return fmt.Sprintf("%s-%d", prefix, g.n)
}

func (g *fakeIDs) GenerateRunID() string      { return g.next("run") }
func (g *fakeIDs) GenerateMessageID() string  { return g.next("msg") }
func (g *fakeIDs) GenerateToolCallID() string { return g.next("tool") }
func (g *fakeIDs) GenerateThreadID() string   { return g.next("thread") }
func (g *fakeIDs) GenerateStepID() string     { return g.next("step") }

// ---- fixtures ---------------------------------------------------------------

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "agui", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

// assertSSEEqual compares the SSE frames in actual against the JSONL golden
// file expected: each is `data: <json>\n\n` in actual, one JSON object per
// line in expected. Comparison is JSON-semantic (not byte-exact) so it is
// insensitive to Go's deterministic-but-incidental map key/whitespace
// choices while still requiring the exact same event vocabulary and fields.
// SDK constructors add a live millisecond timestamp to every event, so the
// golden asserts that each timestamp is present and valid, then compares the
// stable protocol fields.
func assertSSEEqual(t *testing.T, actual, expected []byte) {
	t.Helper()
	actualFrames := parseSSEFrames(t, actual)
	expectedFrames := parseJSONLFrames(t, expected)
	if len(actualFrames) != len(expectedFrames) {
		t.Fatalf("frame count = %d, want %d\nactual:\n%s\nwant:\n%s", len(actualFrames), len(expectedFrames), actual, expected)
	}
	for i := range expectedFrames {
		actualEvent, ok := actualFrames[i].(map[string]any)
		if !ok {
			t.Fatalf("frame %d is not a JSON object: %#v", i, actualFrames[i])
		}
		timestamp, ok := actualEvent["timestamp"].(float64)
		if !ok || timestamp <= 0 {
			t.Fatalf("frame %d has invalid SDK timestamp: %#v", i, actualEvent["timestamp"])
		}
		delete(actualEvent, "timestamp")
		if !reflect.DeepEqual(actualFrames[i], expectedFrames[i]) {
			t.Fatalf("frame %d mismatch:\n got: %#v\nwant: %#v\n\nfull actual:\n%s", i, actualFrames[i], expectedFrames[i], actual)
		}
	}
}

func parseSSEFrames(t *testing.T, data []byte) []any {
	t.Helper()
	var frames []any
	for chunk := range bytes.SplitSeq(data, []byte("\n\n")) {
		chunk = bytes.TrimSpace(chunk)
		if len(chunk) == 0 {
			continue
		}
		var payload []byte
		for line := range bytes.SplitSeq(chunk, []byte("\n")) {
			if candidate, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				payload = candidate
				break
			}
		}
		if payload == nil {
			t.Fatalf("frame missing data prefix: %s", chunk)
		}
		var value any
		if err := json.Unmarshal(payload, &value); err != nil {
			t.Fatalf("decode frame %s: %v", payload, err)
		}
		frames = append(frames, value)
	}
	return frames
}

func parseJSONLFrames(t *testing.T, data []byte) []any {
	t.Helper()
	var frames []any
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(line, &value); err != nil {
			t.Fatalf("decode fixture line %s: %v", line, err)
		}
		frames = append(frames, value)
	}
	return frames
}
