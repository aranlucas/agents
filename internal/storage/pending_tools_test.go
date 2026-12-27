package storage

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/agui"
	"github.com/aranlucas/agents/internal/auth"
	"google.golang.org/genai"
)

// claimOne submits one client tool result the way the AG-UI handler does.
func claimOne(t *testing.T, pending *PendingStore, identity auth.Identity, scope agui.ToolScope, callID string, payload jsontext.Value) (*genai.FunctionResponse, error) {
	t.Helper()
	responses, err := pending.ClaimBatch(t.Context(), identity, scope, []agui.PendingToolResult{{CallID: callID, Payload: payload}})
	if err != nil {
		return nil, err
	}
	if len(responses) != 1 {
		t.Fatalf("ClaimBatch returned %d responses for one result", len(responses))
	}
	return responses[0], nil
}

func TestClientToolResultCannotResumeAnotherUsersCall(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	if err := pending.Register(t.Context(), scope, "call-1", "confirm_booking", jsontext.Value(`{"flight":"one"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := claimOne(t, pending, auth.Identity{UserID: "user-b"}, scope, "call-1", jsontext.Value(`{"approved":true}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("cross-user claim error = %v", err)
	}
	otherUser := agui.ToolScope{AppName: "travel", UserID: "user-b", ThreadID: "thread-a"}
	if _, err := claimOne(t, pending, auth.Identity{UserID: "user-b"}, otherUser, "call-1", jsontext.Value(`{"approved":true}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("claim in another user's scope error = %v", err)
	}
	response, err := claimOne(t, pending, auth.Identity{UserID: "user-a"}, scope, "call-1", jsontext.Value(`{"approved":true}`))
	if err != nil || response.Name != "confirm_booking" || response.ID != "call-1" || response.Response["approved"] != true {
		t.Fatalf("claim = %#v, %v", response, err)
	}
	if _, err := claimOne(t, pending, auth.Identity{UserID: "user-a"}, scope, "call-1", jsontext.Value(`{"approved":true}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("replayed claim error = %v", err)
	}
}

func TestApprovalResultResumesOnlyOriginalTravelThread(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "collab_trip_agent", UserID: "user-a", ThreadID: "travel-thread-a"}
	if err := pending.Register(t.Context(), scope, "approval-1", "request_user_approval", jsontext.Value(`{"action":"book_flight"}`)); err != nil {
		t.Fatal(err)
	}
	identity := auth.Identity{UserID: "user-a"}
	for _, other := range []agui.ToolScope{
		{AppName: "collab_trip_agent", UserID: "user-a", ThreadID: "travel-thread-b"},
		{AppName: "grocery_agent", UserID: "user-a", ThreadID: "travel-thread-a"},
	} {
		if _, err := claimOne(t, pending, identity, other, "approval-1", jsontext.Value(`{"approved":true}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
			t.Fatalf("cross-scope claim %s/%s = %v", other.AppName, other.ThreadID, err)
		}
	}
	response, err := claimOne(t, pending, identity, scope, "approval-1", jsontext.Value(`{"approved":true}`))
	if err != nil {
		t.Fatal(err)
	}
	requestJSON, ok := response.Response["_agui_request"].(jsontext.Value)
	var request struct {
		Action string `json:"action"`
	}
	if !ok || json.Unmarshal(requestJSON, &request) != nil {
		t.Fatalf("claim request = %#v", response.Response["_agui_request"])
	}
	if response.Name != "request_user_approval" || response.Response["approved"] != true || request.Action != "book_flight" {
		t.Fatalf("claim = %#v, %v", response, err)
	}
}

func TestRegisterAcceptsNonIdentifierShapedProviderCallID(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "oralboards", UserID: "user-a", ThreadID: "thread-a"}
	// Some providers (e.g. OpenRouter's tencent/hy3:free) issue tool-call IDs
	// that don't look like identifiers, such as a bare leading digit. These
	// are still valid opaque correlation tokens and must round-trip.
	if err := pending.Register(t.Context(), scope, "0", "ask_question", jsontext.Value(`{"question":"..."}`)); err != nil {
		t.Fatalf("Register() with numeric call ID = %v", err)
	}
	response, err := claimOne(t, pending, auth.Identity{UserID: "user-a"}, scope, "0", jsontext.Value(`{"answer":"..."}`))
	if err != nil || response.ID != "0" {
		t.Fatalf("claim = %#v, %v", response, err)
	}
}

func TestRegisterRejectsControlCharacterCallID(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "oralboards", UserID: "user-a", ThreadID: "thread-a"}
	if err := pending.Register(t.Context(), scope, "call\n1", "ask_question", nil); err == nil {
		t.Fatal("Register() with control character in call ID should fail")
	}
}

func TestRegisterBatchConflictLeavesEveryNewCallUnregistered(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	if err := pending.Register(t.Context(), scope, "call-existing", "approve", jsontext.Value(`{"value":1}`)); err != nil {
		t.Fatal(err)
	}
	err := pending.RegisterBatch(t.Context(), scope, []agui.PendingToolCall{
		{CallID: "call-new", ToolName: "approve", Args: jsontext.Value(`{"value":2}`)},
		{CallID: "call-existing", ToolName: "approve", Args: jsontext.Value(`{"value":3}`)},
	})
	if err == nil {
		t.Fatal("conflicting batch registration succeeded")
	}
	if store.registered(t, scope, "call-new") {
		t.Fatal("earlier call from conflicting batch remained registered")
	}
}

func TestPendingToolRowKeepsOriginalRequestAsValidatedJSON(t *testing.T) {
	response, err := (pendingToolRow{
		ToolName:   "request_user_approval",
		ArgsJSON:   `{"action":"book_flight"}`,
		ResultJSON: `{"approved":true}`,
	}).functionResponse("call-1")
	if err != nil {
		t.Fatal(err)
	}
	requestJSON, ok := response.Response["_agui_request"].(jsontext.Value)
	if !ok || string(requestJSON) != `{"action":"book_flight"}` {
		t.Fatalf("_agui_request = %#v", response.Response["_agui_request"])
	}
	if _, err := (pendingToolRow{ToolName: "tool", ArgsJSON: `[]`, ResultJSON: `{}`}).functionResponse("call-1"); err == nil {
		t.Fatal("array arguments should be rejected")
	}
}

func TestPendingToolExpiryAndPublicIdentityFailClosed(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	if err := pending.Register(t.Context(), scope, "call-1", "approve", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := claimOne(t, pending, auth.Identity{UserID: "user-a", Public: true}, scope, "call-1", jsontext.Value(`{}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("public claim = %v", err)
	}
	now = now.Add(pendingToolTTL + time.Second)
	if _, err := claimOne(t, pending, auth.Identity{UserID: "user-a"}, scope, "call-1", jsontext.Value(`{}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("expired claim = %v", err)
	}
}

func TestClaimConsumesOnlyBoundedJSONObject(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	if err := pending.Register(t.Context(), scope, "call-1", "confirm_booking", jsontext.Value(`{}`)); err != nil {
		t.Fatal(err)
	}
	invalid := map[string]jsontext.Value{
		"empty":        nil,
		"null":         jsontext.Value(`null`),
		"array":        jsontext.Value(`[]`),
		"boolean":      jsontext.Value(`true`),
		"malformed":    jsontext.Value(`{"approved":`),
		"over maximum": jsontext.Value(`{"value":"` + strings.Repeat("x", maximumToolResult) + `"}`),
	}
	for name, payload := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := claimOne(t, pending, auth.Identity{UserID: "user-a"}, scope, "call-1", payload); err == nil || errors.Is(err, agui.ErrPendingToolNotFound) {
				t.Fatalf("claim error = %v, want invalid payload error", err)
			}
		})
	}
	if !store.registered(t, scope, "call-1") {
		t.Fatal("an invalid payload consumed the pending call")
	}
	response, err := claimOne(t, pending, auth.Identity{UserID: "user-a"}, scope, "call-1", jsontext.Value(" \n {\"approved\":true} \t"))
	if err != nil || response.Response["approved"] != true {
		t.Fatalf("claim = %#v, %v", response, err)
	}
}

// A call can already be resolved when a client retries, for example after a
// dropped response. Only the identical result may consume it.
func TestClaimOfResolvedCallAcceptsOnlyTheIdenticalResult(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	identity := auth.Identity{UserID: scope.UserID}
	if err := pending.Register(t.Context(), scope, "call-1", "confirm_booking", jsontext.Value(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.SQL().ExecContext(t.Context(), `UPDATE pending_client_tools SET status = 'resolved', result_json = ? WHERE call_id = 'call-1'`, `{"approved":true}`); err != nil {
		t.Fatal(err)
	}
	if _, err := claimOne(t, pending, identity, scope, "call-1", jsontext.Value(`{"approved":false}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("conflicting retry = %v", err)
	}
	response, err := claimOne(t, pending, identity, scope, "call-1", jsontext.Value(`{"approved":true}`))
	if err != nil || response.Response["approved"] != true {
		t.Fatalf("identical retry = %#v, %v", response, err)
	}
	if _, err := claimOne(t, pending, identity, scope, "call-1", jsontext.Value(`{"approved":true}`)); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("claim after consumption = %v", err)
	}
}

func TestClaimBatchValidatesEveryPayloadBeforeConsumingAnyCall(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	for _, callID := range []string{"call-1", "call-2"} {
		if err := pending.Register(t.Context(), scope, callID, "confirm_booking", jsontext.Value(`{"trip":"one"}`)); err != nil {
			t.Fatal(err)
		}
	}
	identity := auth.Identity{UserID: scope.UserID}
	malformed := []agui.PendingToolResult{
		{CallID: "call-1", Payload: jsontext.Value(`{"approved":true}`)},
		{CallID: "call-2", Payload: jsontext.Value(`[]`)},
	}
	if _, err := pending.ClaimBatch(t.Context(), identity, scope, malformed); err == nil {
		t.Fatal("ClaimBatch accepted malformed second payload")
	}
	valid := []agui.PendingToolResult{
		{CallID: "call-1", Payload: jsontext.Value(`{"approved":true}`)},
		{CallID: "call-2", Payload: jsontext.Value(`{"approved":false}`)},
	}
	responses, err := pending.ClaimBatch(t.Context(), identity, scope, valid)
	if err != nil || len(responses) != 2 {
		t.Fatalf("ClaimBatch after malformed retry = %#v, %v", responses, err)
	}
}

func TestClaimBatchAcceptsIdenticalResolvedRetryAndRejectsWrongScope(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	if err := pending.Register(t.Context(), scope, "call-1", "confirm_booking", jsontext.Value(`{"trip":"one"}`)); err != nil {
		t.Fatal(err)
	}
	result := jsontext.Value(`{"approved":true}`)
	identity := auth.Identity{UserID: scope.UserID}
	if _, err := store.db.SQL().ExecContext(t.Context(), `UPDATE pending_client_tools SET status = 'resolved', result_json = ? WHERE call_id = 'call-1'`, string(result)); err != nil {
		t.Fatal(err)
	}
	if _, err := pending.ClaimBatch(t.Context(), auth.Identity{UserID: "user-b"}, scope, []agui.PendingToolResult{{CallID: "call-1", Payload: result}}); !errors.Is(err, agui.ErrPendingToolNotFound) {
		t.Fatalf("cross-user ClaimBatch error = %v", err)
	}
	responses, err := pending.ClaimBatch(t.Context(), identity, scope, []agui.PendingToolResult{{CallID: "call-1", Payload: result}})
	if err != nil || len(responses) != 1 || responses[0].Response["approved"] != true {
		t.Fatalf("identical resolved ClaimBatch = %#v, %v", responses, err)
	}
}

func TestConcurrentDuplicateBatchClaimsOnlyOneSucceeds(t *testing.T) {
	store := newPendingFixture(t)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	pending := NewPendingStore(store.db, func() time.Time { return now })
	scope := agui.ToolScope{AppName: "travel", UserID: "user-a", ThreadID: "thread-a"}
	for _, callID := range []string{"call-1", "call-2"} {
		if err := pending.Register(t.Context(), scope, callID, "confirm_booking", jsontext.Value(`{"trip":"one"}`)); err != nil {
			t.Fatal(err)
		}
	}
	submitted := []agui.PendingToolResult{
		{CallID: "call-1", Payload: jsontext.Value(`{"approved":true}`)},
		{CallID: "call-2", Payload: jsontext.Value(`{"approved":false}`)},
	}
	start := make(chan struct{})
	errorsByAttempt := make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			<-start
			_, err := pending.ClaimBatch(t.Context(), auth.Identity{UserID: scope.UserID}, scope, submitted)
			errorsByAttempt <- err
		})
	}
	close(start)
	group.Wait()
	close(errorsByAttempt)
	successes, rejected := 0, 0
	for err := range errorsByAttempt {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, agui.ErrPendingToolNotFound):
			rejected++
		default:
			t.Fatalf("unexpected ClaimBatch error: %v", err)
		}
	}
	if successes != 1 || rejected != 1 {
		t.Fatalf("concurrent batch outcomes: successes=%d rejected=%d", successes, rejected)
	}
}

type pendingFixture struct {
	db *DB
}

func newPendingFixture(t *testing.T) *pendingFixture {
	t.Helper()
	return &pendingFixture{db: newTestDB(t)}
}

func (f *pendingFixture) registered(t *testing.T, scope agui.ToolScope, callID string) bool {
	t.Helper()
	var count int
	err := f.db.SQL().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pending_client_tools WHERE app_name = ? AND user_id = ? AND thread_id = ? AND call_id = ?`,
		scope.AppName, scope.UserID, scope.ThreadID, callID).Scan(&count)
	if err != nil {
		t.Fatal(err)
	}
	return count > 0
}
