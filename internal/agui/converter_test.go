package agui

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aranlucas/agents/internal/config"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/google/jsonschema-go/jsonschema"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func TestConverterTreatsADKErrorAndInterruptionEventsAsFailures(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{})
	for name, event := range map[string]*session.Event{
		"error":       {LLMResponse: model.LLMResponse{ErrorCode: "429", ErrorMessage: "secret provider response"}},
		"interrupted": {LLMResponse: model.LLMResponse{Interrupted: true}},
	} {
		t.Run(name, func(t *testing.T) {
			converted, err := converter.Convert(event)
			if err == nil || len(converted) != 0 {
				t.Fatalf("Convert() = %#v, %v", converted, err)
			}
			if _, ok := errors.AsType[*adkResponseError](err); !ok {
				t.Fatalf("Convert() error type = %T", err)
			}
		})
	}
}

func TestConverterRejectsUnencodableStateDelta(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{})
	converted, err := converter.Convert(&session.Event{Actions: session.EventActions{StateDelta: map[string]any{"bad": make(chan int)}}})
	if err == nil || len(converted) != 0 {
		t.Fatalf("Convert() = %#v, %v", converted, err)
	}
}

func TestConverterUsesOnlyRootAgentFinalTextAsRunResult(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{}, "root")
	mustConvert(t, converter, &session.Event{Author: "child", Content: &genai.Content{Parts: []*genai.Part{{Text: "child result"}}}})
	if converter.lastFinalText != "" {
		t.Fatalf("child final became run result: %q", converter.lastFinalText)
	}
	mustConvert(t, converter, &session.Event{Author: "root", Content: &genai.Content{Parts: []*genai.Part{{Text: "root result"}}}})
	if converter.lastFinalText != "root result" {
		t.Fatalf("root final result = %q", converter.lastFinalText)
	}
}

func TestConverterLinksToolCallToTextMessageFromSameADKEvent(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: false})
	converted := mustConvert(t, converter, &session.Event{Content: &genai.Content{Parts: []*genai.Part{
		{Text: "I will check."},
		{FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "lookup", Args: map[string]any{"id": 1}}},
	}}})
	var textID string
	var parent *string
	for _, event := range converted {
		switch typed := event.(type) {
		case *events.TextMessageStartEvent:
			textID = typed.MessageID
		case *events.ToolCallStartEvent:
			parent = typed.ParentMessageID
		}
	}
	if textID == "" || parent == nil || *parent != textID {
		t.Fatalf("text ID=%q tool parent=%v", textID, parent)
	}
}

type interruptResponse struct {
	Answer string `json:"answer"`
}

func TestConverterCapturesNativeRequestInputAsStandardInterrupt(t *testing.T) {
	responseSchema, err := jsonschema.For[interruptResponse](nil)
	if err != nil {
		t.Fatal(err)
	}
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{})

	converted, err := converter.Convert(&session.Event{RequestedInput: &session.RequestInput{
		InterruptID:    "oralboards-ready-1",
		Message:        "Ready to begin?",
		ResponseSchema: responseSchema,
		Payload: map[string]any{
			"kind": "ready", "question": "Ready to begin?",
		},
	}})
	if err != nil {
		t.Fatalf("Convert() error = %v", err)
	}
	if len(converted) != 0 {
		t.Fatalf("Convert() = %#v, want no streaming events", converted)
	}

	interrupts := converter.Interrupts()
	if len(interrupts) != 1 {
		t.Fatalf("interrupts = %#v, want one", interrupts)
	}
	interrupt := interrupts[0]
	if interrupt.ID != "oralboards-ready-1" || interrupt.ToolCallID != interrupt.ID || interrupt.Reason != "tool_call" {
		t.Fatalf("interrupt identity = %#v", interrupt)
	}
	payload, ok := interrupt.Metadata["payload"].(map[string]any)
	if !ok || payload["kind"] != "ready" {
		t.Fatalf("interrupt metadata = %#v", interrupt.Metadata)
	}
	if interrupt.ResponseSchema["type"] != "object" {
		t.Fatalf("response schema = %#v", interrupt.ResponseSchema)
	}
}

// TestConverterRegistersClientToolCallBeforeReturningToolCallEvents proves
// toolCallEvents registers a client tool call in the PendingStore before it
// returns the TOOL_CALL_* events that
// describe it. The handler only writes/flushes SSE frames after Convert
// returns its full event slice (see handler.go's run loop), so this
// ordering guarantees no TOOL_CALL_START frame ever reaches the client
// before the pending call exists server-side — otherwise a client that
// resolves the call instantly could race the client proxy tool's own (later)
// Register call and get ErrPendingToolNotFound.
func TestConverterRegistersClientToolCallBeforeReturningToolCallEvents(t *testing.T) {
	pending := newFakePending()
	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-1", ThreadID: "thread-1"}
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, pending, scope, map[string]bool{"highlight_row": true}, config.StreamSmoothing{})

	event := &session.Event{
		Content: &genai.Content{Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: "call-highlight-1", Name: "highlight_row", Args: map[string]any{"row": "42"}},
		}}},
		TurnComplete: true,
	}

	out := mustConvert(t, converter, event)

	record, ok := pending.pending[key(scope, "call-highlight-1")]
	if !ok {
		t.Fatalf("expected call-highlight-1 to be registered before Convert returned; events=%#v", out)
	}
	if string(record.args) != `{"row":"42"}` {
		t.Fatalf("registered args = %s", record.args)
	}
	if len(out) != 3 {
		t.Fatalf("expected TOOL_CALL_START/ARGS/END, got %#v", out)
	}
}

// TestConverterDoesNotRegisterNonClientToolCalls proves that an ordinary (non-client, e.g. static ADK) tool call must not be
// registered in the PendingStore just because a converter happens to
// have one configured.
func TestConverterDoesNotRegisterNonClientToolCalls(t *testing.T) {
	pending := newFakePending()
	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-1", ThreadID: "thread-1"}
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, pending, scope, map[string]bool{"highlight_row": true}, config.StreamSmoothing{})

	event := &session.Event{
		Content: &genai.Content{Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "remember_fact", Args: map[string]any{"note": "blue"}},
		}}},
		TurnComplete: true,
	}

	converted, err := converter.Convert(event)
	if err != nil {
		t.Fatalf("Convert() error = %v", err)
	}
	if len(converted) != 3 {
		t.Fatalf("Convert() = %#v, want TOOL_CALL_START/ARGS/END", converted)
	}

	if _, ok := pending.pending[key(scope, "call-1")]; ok {
		t.Fatal("remember_fact is not a declared client tool and must not be registered")
	}
}

// TestConverterStreamsServerToolNamesOutsideFrontendContract proves the
// converter does not abort a run over tool-name shape: MCP toolsets and
// agenttool may expose names that fail ClientToolName, while the AG-UI SDK
// only requires a name to be non-empty (ToolCallStartEvent.Validate). Only
// a nameless call is structural.
func TestConverterStreamsServerToolNamesOutsideFrontendContract(t *testing.T) {
	pending := newFakePending()
	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-1", ThreadID: "thread-1"}
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, pending, scope, map[string]bool{"highlight_row": true}, config.StreamSmoothing{})

	event := &session.Event{
		Content: &genai.Content{Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: "call-mcp-1", Name: "mcp:products/search v2", Args: map[string]any{"q": "milk"}},
		}}},
		TurnComplete: true,
	}

	out := mustConvert(t, converter, event)
	if len(out) != 3 {
		t.Fatalf("expected TOOL_CALL_START/ARGS/END, got %#v", out)
	}
	start, ok := out[0].(*events.ToolCallStartEvent)
	if !ok || start.ToolCallName != "mcp:products/search v2" {
		t.Fatalf("start event = %#v", out[0])
	}
	if _, ok := pending.pending[key(scope, "call-mcp-1")]; ok {
		t.Fatal("non-identifier names cannot be client declarations and must not register")
	}
}

func TestConverterDoesNotRegisterEarlierClientCallWhenLaterCallIsInvalid(t *testing.T) {
	pending := newFakePending()
	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-1", ThreadID: "thread-1"}
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, pending, scope, map[string]bool{"highlight_row": true}, config.StreamSmoothing{})
	event := &session.Event{Content: &genai.Content{Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{ID: "call-valid", Name: "highlight_row", Args: map[string]any{"row": 42}}},
		{FunctionCall: &genai.FunctionCall{ID: "call-invalid", Name: "", Args: map[string]any{}}},
	}}}

	converted, err := converter.Convert(event)
	if err == nil || len(converted) != 0 {
		t.Fatalf("Convert() = %#v, %v", converted, err)
	}
	if len(pending.pending) != 0 {
		t.Fatalf("pending registrations after invalid multi-call event = %#v", pending.pending)
	}
}

func TestConverterDoesNotRegisterClientCallWhenLaterStateDeltaIsInvalid(t *testing.T) {
	pending := newFakePending()
	scope := ToolScope{AppName: "resume_agent", UserID: "anon:thread-1", ThreadID: "thread-1"}
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, pending, scope, map[string]bool{"highlight_row": true}, config.StreamSmoothing{})
	event := &session.Event{
		Content: &genai.Content{Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: "call-valid", Name: "highlight_row", Args: map[string]any{"row": 42}},
		}}},
		Actions: session.EventActions{StateDelta: map[string]any{"bad": make(chan int)}},
	}

	converted, err := converter.Convert(event)
	if err == nil || len(converted) != 0 {
		t.Fatalf("Convert() = %#v, %v", converted, err)
	}
	if len(pending.pending) != 0 {
		t.Fatalf("pending registrations after invalid state delta = %#v", pending.pending)
	}
}

func TestConverterSplitsPartialTextIntoChunks(t *testing.T) {
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: true, CharsPerChunk: 4, Chunking: "char"})

	event := &session.Event{Partial: true, Content: &genai.Content{Parts: []*genai.Part{{Text: "hello world"}}}}

	out := mustConvert(t, converter, event)
	// 1 start event + 3 content chunks for 4/4/3 rune split.
	if len(out) != 4 {
		t.Fatalf("expected 4 chunks events, got %d", len(out))
	}
}

func TestConverterSkipsChunkingWhenDisabled(t *testing.T) {
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: false, CharsPerChunk: 4, Chunking: "char"})

	event := &session.Event{Partial: true, Content: &genai.Content{Parts: []*genai.Part{{Text: "hello world"}}}}

	out := mustConvert(t, converter, event)
	// 1 start event + 1 content event when smoothing is disabled.
	if len(out) != 2 {
		t.Fatalf("expected 2 events, got %d", len(out))
	}
}

func TestConverterCanSplitTextByWords(t *testing.T) {
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: true, Chunking: "word"})

	event := &session.Event{Partial: true, Content: &genai.Content{Parts: []*genai.Part{{Text: "Hello  world"}}}}

	out := mustConvert(t, converter, event)
	if len(out) != 4 {
		t.Fatalf("expected 4 events (start + word + spaces + word), got %d", len(out))
	}
	if out[1].Type() != events.EventTypeTextMessageContent {
		t.Fatalf("expected chunk event at index 1, got %s", out[1].Type())
	}
}

func TestConverterCanSplitTextByLines(t *testing.T) {
	converter := newStreamConverter(context.Background(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: true, Chunking: "line"})

	event := &session.Event{Partial: true, Content: &genai.Content{Parts: []*genai.Part{{Text: "line1\nline2\nline3"}}}}

	out := mustConvert(t, converter, event)
	// 1 start + 3 lines.
	if len(out) != 4 {
		t.Fatalf("expected 4 events, got %d", len(out))
	}
}

func TestConverterSwitchesReasoningTextReasoningWithFreshIDs(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: false})
	var converted []events.Event
	for _, part := range []*genai.Part{
		{Thought: true, Text: "first thought"},
		{Text: "answer"},
		{Thought: true, Text: "second thought"},
	} {
		converted = append(converted, mustConvert(t, converter, &session.Event{Partial: true, Content: &genai.Content{Parts: []*genai.Part{part}}})...)
	}
	converted = append(converted, converter.Flush()...)

	wantTypes := []events.EventType{
		events.EventTypeReasoningStart, events.EventTypeReasoningMessageStart, events.EventTypeReasoningMessageContent,
		events.EventTypeReasoningMessageEnd, events.EventTypeReasoningEnd,
		events.EventTypeTextMessageStart, events.EventTypeTextMessageContent, events.EventTypeTextMessageEnd,
		events.EventTypeReasoningStart, events.EventTypeReasoningMessageStart, events.EventTypeReasoningMessageContent,
		events.EventTypeReasoningMessageEnd, events.EventTypeReasoningEnd,
	}
	if len(converted) != len(wantTypes) {
		t.Fatalf("events = %#v", converted)
	}
	for index, want := range wantTypes {
		if converted[index].Type() != want {
			t.Fatalf("event %d type = %s, want %s", index, converted[index].Type(), want)
		}
	}
	first := converted[0].(*events.ReasoningStartEvent).MessageID
	text := converted[5].(*events.TextMessageStartEvent).MessageID
	second := converted[8].(*events.ReasoningStartEvent).MessageID
	if first == text || first == second || text == second {
		t.Fatalf("reopened lane IDs were reused: reasoning=%q text=%q reasoning2=%q", first, text, second)
	}
}

func TestConverterRejectsInvalidToolOutputWithoutSemanticFallback(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{})
	for name, part := range map[string]*genai.Part{
		"empty name":         {FunctionCall: &genai.FunctionCall{ID: "call-1", Args: map[string]any{}}},
		"invalid ID":         {FunctionCall: &genai.FunctionCall{ID: "bad\ncall", Name: "tool", Args: map[string]any{}}},
		"unencodable args":   {FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "tool", Args: map[string]any{"bad": make(chan int)}}},
		"unencodable result": {FunctionResponse: &genai.FunctionResponse{ID: "call-1", Response: map[string]any{"bad": make(chan int)}}},
	} {
		t.Run(name, func(t *testing.T) {
			converted, err := converter.Convert(&session.Event{Content: &genai.Content{Parts: []*genai.Part{part}}})
			if err == nil || len(converted) != 0 {
				t.Fatalf("Convert() = %#v, %v", converted, err)
			}
		})
	}
}

func TestConverterOneShotLanesPreserveReasoningTextReasoningOrder(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{Enabled: false})
	converted := mustConvert(t, converter, &session.Event{Content: &genai.Content{Parts: []*genai.Part{
		{Thought: true, Text: "first"}, {Text: "answer"}, {Thought: true, Text: "second"},
	}}})
	var starts []string
	for _, event := range converted {
		switch typed := event.(type) {
		case *events.ReasoningStartEvent:
			starts = append(starts, typed.MessageID)
		case *events.TextMessageStartEvent:
			starts = append(starts, typed.MessageID)
		}
	}
	if len(starts) != 3 || starts[0] == starts[1] || starts[0] == starts[2] || starts[1] == starts[2] {
		t.Fatalf("one-shot lane starts = %#v", starts)
	}
}

func mustConvert(t *testing.T, converter *streamConverter, event *session.Event) []events.Event {
	t.Helper()
	converted, err := converter.Convert(event)
	if err != nil {
		t.Fatal(err)
	}
	return converted
}

func TestSplitByLineNeverReturnsAnEmptyChunk(t *testing.T) {
	for text, want := range map[string][]string{
		"foo\n":  {"foo\n"},
		"foo":    {"foo"},
		"a\nb\n": {"a\n", "b\n"},
		"a\n\nb": {"a\n", "\n", "b"},
		"\n":     {"\n"},
		"":       nil,
	} {
		got := splitTextChunks(text, config.StreamSmoothing{Enabled: true, Chunking: "line", CharsPerChunk: 64})
		if !slices.Equal(got, want) {
			t.Errorf("splitTextChunks(%q) = %q, want %q", text, got, want)
		}
	}
}

// A tool call or result without arguments must still reach the client, and
// replay later, as a JSON object.
func TestNilToolArgumentsAndResultsEncodeAsEmptyObjects(t *testing.T) {
	converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{})
	out := mustConvert(t, converter, &session.Event{Content: &genai.Content{Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "ping"}},
		{FunctionResponse: &genai.FunctionResponse{ID: "call-1", Name: "ping"}},
	}}})
	var args, result string
	for _, event := range out {
		switch event := event.(type) {
		case *events.ToolCallArgsEvent:
			args = event.Delta
		case *events.ToolCallResultEvent:
			result = event.Content
		}
	}
	if args != "{}" || result != "{}" {
		t.Fatalf("live args=%q result=%q, want {} for both", args, result)
	}

	replayed, err := eventToMessages(&session.Event{Author: "agent", Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "ping"}},
	}}})
	if err != nil || len(replayed) != 1 || len(replayed[0].ToolCalls) != 1 || replayed[0].ToolCalls[0].Function.Arguments != "{}" || replayed[0].Name != "agent" {
		t.Fatalf("replayed = %#v, %v", replayed, err)
	}
	tool, err := toolResultMessage("event-1", 0, &genai.FunctionResponse{ID: "call-1", Name: "ping"})
	if err != nil || tool.Content != "{}" {
		t.Fatalf("replayed result = %#v, %v", tool, err)
	}
}

// Providers stream reasoning and text as deltas, then repeat both in full on
// the final event. Each must reach the client once, in either order.
func TestConverterDoesNotRepeatStreamedLanesFromTheFinalEvent(t *testing.T) {
	for name, parts := range map[string][]*genai.Part{
		"reasoning then text": {{Thought: true, Text: "thinking"}, {Text: "answer"}},
		"text then reasoning": {{Text: "answer"}, {Thought: true, Text: "thinking"}},
	} {
		t.Run(name, func(t *testing.T) {
			converter := newStreamConverter(t.Context(), &fakeIDs{}, nil, nil, ToolScope{}, nil, config.StreamSmoothing{})
			// The second turn proves the first one's lanes are forgotten.
			for turn := range 2 {
				var converted []events.Event
				for _, part := range parts {
					converted = append(converted, mustConvert(t, converter, &session.Event{Partial: true, Content: &genai.Content{Parts: []*genai.Part{part}}})...)
				}
				converted = append(converted, mustConvert(t, converter, &session.Event{Content: &genai.Content{Parts: parts}})...)
				var reasoning, text []string
				for _, event := range converted {
					switch typed := event.(type) {
					case *events.ReasoningMessageContentEvent:
						reasoning = append(reasoning, typed.Delta)
					case *events.TextMessageContentEvent:
						text = append(text, typed.Delta)
					}
				}
				if !slices.Equal(reasoning, []string{"thinking"}) || !slices.Equal(text, []string{"answer"}) {
					t.Fatalf("turn %d: reasoning = %q, text = %q; want each once", turn, reasoning, text)
				}
			}
			// A turn that streamed nothing still shows its complete text.
			if converted := mustConvert(t, converter, &session.Event{Content: &genai.Content{Parts: parts}}); len(converted) != 8 {
				t.Fatalf("unstreamed turn = %#v", converted)
			}
		})
	}
}
