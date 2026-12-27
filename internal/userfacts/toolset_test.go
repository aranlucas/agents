package userfacts

import (
	"context"
	json "encoding/json/v2"
	"iter"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

// scriptedModel calls remember_fact once with args, if set, and keeps the last
// request it received.
type scriptedModel struct {
	args map[string]any
	last string
}

func (*scriptedModel) Name() string                     { return "scripted" }
func (*scriptedModel) Capabilities() model.Capabilities { return model.Capabilities{} }

func (m *scriptedModel) GenerateContent(_ context.Context, request *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		encoded, err := json.Marshal(map[string]any{"contents": request.Contents, "tools": request.Config})
		if err != nil {
			yield(nil, err)
			return
		}
		m.last = string(encoded)
		part := genai.NewPartFromText("Done.")
		if m.args != nil {
			part = &genai.Part{FunctionCall: &genai.FunctionCall{ID: "call", Name: "remember_fact", Args: m.args}}
			m.args = nil
		}
		yield(&model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}, TurnComplete: true}, nil)
	}
}

// run sends messages in one conversation. The model calls remember_fact with
// args after the last one. It returns the last request the model received.
func run(t *testing.T, store *Store, now time.Time, user string, args map[string]any, messages ...string) string {
	t.Helper()
	sessions := session.InMemoryService()
	toolset, err := NewToolset(store, sessions, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	llm := &scriptedModel{}
	built, err := llmagent.New(llmagent.Config{Name: "grocery_agent", Model: llm, Instruction: "test", Toolsets: []tool.Toolset{toolset}})
	if err != nil {
		t.Fatal(err)
	}
	runs, err := runner.New(runner.Config{AppName: "grocery_agent", Agent: built, SessionService: sessions, AutoCreateSession: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, message := range messages {
		if i == len(messages)-1 {
			llm.args = args
		}
		for _, err := range runs.Run(t.Context(), user, "thread", genai.NewContentFromText(message, genai.RoleUser), agent.RunConfig{}) {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return llm.last
}

func TestExpiredFactLeavesTheModelInput(t *testing.T) {
	store := newTestStore(t)
	const fact = "Not home until spring break ends"
	// The person said it before the message that led to saving it.
	run(t, store, noon, "alice", map[string]any{
		"fact": fact, "quote": "away 3-9 March", "expires_on": "2027-03-09",
	}, "We're away 3-9 March", "Yes, remember that")
	if got := run(t, store, noon, "alice", nil, "Hi"); !strings.Contains(got, fact) {
		t.Fatalf("saved fact is missing: %s", got)
	}
	if got := run(t, store, noon.AddDate(0, 0, 14), "alice", nil, "Hi"); strings.Contains(got, fact) {
		t.Errorf("expired fact reached the model: %s", got)
	}
}

func TestOnlyWhatThePersonSaidIsSaved(t *testing.T) {
	store := newTestStore(t)
	// "Done." is the agent's own earlier answer.
	// "ofu" and "tofu rec" only occur inside longer words of the person's message.
	for _, quote := range []string{"I am vegan", "Done.", "", "...", "ofu", "tofu rec"} {
		got := run(t, store, noon, "alice", map[string]any{"fact": "Vegan", "quote": quote}, "Hi", "Find me a tofu recipe")
		if !strings.Contains(got, "not_stated") {
			t.Errorf("quote %q was accepted: %s", quote, got)
		}
	}
	if got := factTexts(t, store, "alice", noon); got != "" {
		t.Errorf("saved %q", got)
	}
}

func TestAnonymousCallersHaveNoSharedFacts(t *testing.T) {
	store := newTestStore(t)
	save(t, store, "anon:thread", NewFact{Fact: "Leaked"})
	if got := run(t, store, noon, "anon:thread", nil, "Hi"); strings.Contains(got, "Leaked") || strings.Contains(got, "remember_fact") {
		t.Errorf("anonymous model input = %s", got)
	}
}
