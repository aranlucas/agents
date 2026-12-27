package agui

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/aranlucas/agents/internal/auth"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"
)

func TestDecodeRunInputPreservesForwardedPropsRawJSON(t *testing.T) {
	const forwardedProps = `{ "__proxiedMCPRequest": { "params": { "cursor": 9007199254740993 } } }`
	input, err := decodeRunInput(strings.NewReader(`{"threadId":"thread-1","runId":"run-1","forwardedProps":` + forwardedProps + `}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := input.ForwardedProps.(jsontext.Value)
	if !ok {
		t.Fatalf("forwardedProps type = %T, want jsontext.Value", input.ForwardedProps)
	}
	if string(raw) != forwardedProps {
		t.Fatalf("forwardedProps = %s, want %s", raw, forwardedProps)
	}
}

func TestUserContentRejectsUnsupportedMultimodalFragmentsWithoutDroppingThem(t *testing.T) {
	message := types.Message{Role: types.RoleUser, Content: []types.InputContent{
		{Type: types.InputContentTypeText, Text: "describe this"},
		{Type: "binary", MimeType: "image/png", Data: "AA=="},
	}}
	content, err := userContent(message)
	if content != nil || !errors.Is(err, ErrInvalidRunInput) {
		t.Fatalf("userContent() = %#v, %v", content, err)
	}
}

func TestRunContentPrefersStandardResumeOverCompatibilityToolMessage(t *testing.T) {
	input := &types.RunAgentInput{
		Messages: []types.Message{{
			Role: types.RoleTool, ToolCallID: "oralboards-answer-1", Content: `{"answer":"compatibility copy"}`,
		}},
		Resume: []types.ResumeEntry{{
			InterruptID: "oralboards-answer-1",
			Status:      types.ResumeStatusResolved,
			Payload: map[string]any{
				"answer":        "Use the standard resume payload.",
				"_agui_request": map[string]any{"type": "request_info"},
			},
		}},
	}

	content, err := runContent(t.Context(), input, auth.Identity{}, nil, ToolScope{})
	if err != nil {
		t.Fatal(err)
	}
	if content == nil || len(content.Parts) != 1 || content.Parts[0].FunctionResponse == nil {
		t.Fatalf("resume content = %#v", content)
	}
	response := content.Parts[0].FunctionResponse
	if response.ID != "oralboards-answer-1" || response.Name != workflow.WorkflowInputFunctionCallName {
		t.Fatalf("function response = %#v", response)
	}
	if response.Response["answer"] != "Use the standard resume payload." {
		t.Fatalf("response payload = %#v", response.Response)
	}
	if _, ok := response.Response["_agui_request"]; ok {
		t.Fatalf("transport metadata reached ADK response: %#v", response.Response)
	}
}

func TestToolResponsePayloadIsAlwaysJSONObject(t *testing.T) {
	tests := []struct {
		name    string
		content any
		want    string
		wantErr bool
	}{
		{name: "empty", content: "   ", want: `{}`},
		{name: "object", content: `  {"approved":true}  `, want: `{"approved":true}`},
		{name: "plaintext", content: "approved", want: `{"result":"approved"}`},
		{name: "array", content: `[1,2]`, want: `{"result":"[1,2]"}`},
		{name: "null", content: `null`, want: `{"result":"null"}`},
		{name: "structured content", content: map[string]string{"approved": "true"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := toolResponsePayload(types.Message{Content: test.content})
			if test.wantErr {
				if err == nil {
					t.Fatalf("toolResponsePayload() = %s, want error", payload)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(payload) != test.want {
				t.Fatalf("toolResponsePayload() = %s, want %s", payload, test.want)
			}
		})
	}
}

// Message history is client-supplied. Without the pending store there is no
// way to tell which calls this thread may resume, so the run fails.
func TestToolResultContentFailsWithoutPendingStoreEvenWhenHistoryMatches(t *testing.T) {
	message := types.Message{Role: types.RoleTool, Content: `{"approved":true}`, ToolCallID: "call-1"}
	history := []types.Message{{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{
		ID: "call-1", Type: types.ToolCallTypeFunction, Function: types.FunctionCall{Name: "confirm_booking"},
	}}}}
	content, err := toolResultContent(t.Context(), append(history, message), auth.Identity{UserID: "user-a"}, nil, ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-1"})
	if content != nil || err == nil {
		t.Fatalf("toolResultContent() = %#v, %v; want an error", content, err)
	}
}

type rejectingPendingTools struct {
	claimCalled bool
}

func (*rejectingPendingTools) Register(context.Context, ToolScope, string, string, jsontext.Value) error {
	return nil
}

func (*rejectingPendingTools) RegisterBatch(context.Context, ToolScope, []PendingToolCall) error {
	return nil
}

func (p *rejectingPendingTools) ClaimBatch(context.Context, auth.Identity, ToolScope, []PendingToolResult) ([]*genai.FunctionResponse, error) {
	p.claimCalled = true
	return nil, ErrPendingToolNotFound
}

func TestToolResultContentDoesNotTrustHistoryAfterPendingStoreRejection(t *testing.T) {
	pending := &rejectingPendingTools{}
	message := types.Message{Role: types.RoleTool, Content: `{"approved":true}`, ToolCallID: "forged-call"}
	history := []types.Message{{Role: types.RoleAssistant, ToolCalls: []types.ToolCall{{
		ID: "forged-call", Type: types.ToolCallTypeFunction, Function: types.FunctionCall{Name: "confirm_booking"},
	}}}}
	response, err := toolResultContent(t.Context(), append(history, message), auth.Identity{UserID: "wrong-user"}, pending, ToolScope{AppName: "travel", UserID: "right-user", ThreadID: "thread-1"})
	if response != nil || !errors.Is(err, ErrInvalidRunInput) {
		t.Fatalf("toolResultContent() = %#v, %v", response, err)
	}
	if !pending.claimCalled {
		t.Fatal("ClaimBatch was not called")
	}
}

func TestToolResultContentValidatesEveryResultBeforeBatchClaim(t *testing.T) {
	pending := newFakePending()
	scope := ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-1"}
	for _, callID := range []string{"call-1", "call-2"} {
		if err := pending.Register(t.Context(), scope, callID, "confirm_booking", jsontext.Value(`{"trip":"one"}`)); err != nil {
			t.Fatal(err)
		}
	}
	messages := []types.Message{
		{ID: "result-1", Role: types.RoleTool, ToolCallID: "call-1", Content: `{"approved":true}`},
		{ID: "result-2", Role: types.RoleTool, ToolCallID: "call-2", Content: map[string]any{"not": "a string"}},
	}
	content, err := toolResultContent(t.Context(), messages, auth.Identity{UserID: scope.UserID}, pending, scope)
	if content != nil || !errors.Is(err, ErrInvalidRunInput) {
		t.Fatalf("toolResultContent() = %#v, %v", content, err)
	}
	pending.mu.Lock()
	remaining := len(pending.pending)
	pending.mu.Unlock()
	if remaining != 2 {
		t.Fatalf("pending calls after malformed second result = %d, want 2", remaining)
	}
}

func TestDecodeRunInputErrorHoldsNoStateKey(t *testing.T) {
	_, err := decodeRunInput(strings.NewReader(`{"threadId":"t","runId":"r","state":{"allergic to kiwi":1,"allergic to kiwi":2}}`))
	if !errors.Is(err, ErrInvalidRunInput) || strings.Contains(err.Error(), "kiwi") {
		t.Fatalf("error = %v", err)
	}
}

func TestPageContextReachesTheModelButNotTheRestoredUserMessage(t *testing.T) {
	input := &types.RunAgentInput{
		Messages: []types.Message{{ID: "user-1", Role: types.RoleUser, Content: "What page am I on?"}},
		Context:  []types.Context{{Description: "current_page", Value: "/dashboard/settings"}},
	}
	content, err := runContent(t.Context(), input, auth.Identity{}, nil, ToolScope{})
	if err != nil {
		t.Fatal(err)
	}
	if len(content.Parts) != 2 || !strings.Contains(content.Parts[0].Text, "/dashboard/settings") {
		t.Fatalf("model did not receive the page context: %#v", content.Parts)
	}

	// The session store keeps events as JSON, so the marker must survive it.
	encoded, err := json.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	var stored genai.Content
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatal(err)
	}
	event := session.NewEvent(t.Context(), "invocation")
	event.ID, event.Author, event.Content = "event-1", "user", &stored
	messages, err := eventToMessages(event)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Content != "What page am I on?" {
		t.Fatalf("restored messages = %#v", messages)
	}
}
