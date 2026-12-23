package agui

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/common"

	"google.golang.org/adk/v2/session"
)

// runtimeThread mirrors the public, read-only portion of CopilotKit's v2
// ThreadRecord. SQLite-backed ADK sessions are the durable source of truth. The
// managed Intelligence-only fields remain deliberately unavailable.
type runtimeThread struct {
	ID             string  `json:"id"`
	OrganizationID string  `json:"organizationId"`
	AgentID        string  `json:"agentId"`
	CreatedByID    string  `json:"createdById"`
	Name           *string `json:"name"`
	Archived       bool    `json:"archived"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
}

type runtimeThreadsResponse struct {
	Threads    []runtimeThread `json:"threads"`
	NextCursor *string         `json:"nextCursor"`
}

const (
	maximumDeleteThreadBytes = 4 << 10
	deleteThreadTimeout      = 30 * time.Second
)

// listThreads ports the OSS CopilotKit runner's GET /threads contract onto the
// gateway's existing ADK session service. It exposes only authenticated,
// per-user discovery: one agent's threads with agentId, every agent's without.
func (r *CopilotKitRuntime) listThreads(w http.ResponseWriter, request *http.Request) {
	identity, ok := signedInUser(w, request)
	if !ok {
		return
	}
	agents := r.agents
	if agentID := strings.TrimSpace(request.URL.Query().Get("agentId")); agentID != "" {
		agent, ok := r.byID[agentID]
		if !ok {
			writeJSONErrorMessage(w, http.StatusBadRequest, "Invalid request", "agentId is not a known agent")
			return
		}
		agents = []copilotKitAgent{agent}
	}

	threads := []runtimeThread{}
	for _, agent := range agents {
		listed, err := r.runner.listThreads(request.Context(), agent, identity)
		if err != nil {
			log.Printf("CopilotKit threads: list failed for agent=%s user=%s: %v", agent.id, identity.UserID, err)
			writeJSONError(w, http.StatusInternalServerError, "threads_unavailable")
			return
		}
		threads = append(threads, listed...)
	}
	slices.SortFunc(threads, func(left, right runtimeThread) int {
		if left.UpdatedAt != right.UpdatedAt {
			return cmp.Compare(right.UpdatedAt, left.UpdatedAt)
		}
		return strings.Compare(left.ID, right.ID)
	})

	if err := common.WriteJSON(w, http.StatusOK, runtimeThreadsResponse{Threads: threads}); err != nil {
		log.Printf("write JSON response: %v", err)
	}
}

// deleteThread serves the request CopilotKit's useThreads().deleteThread sends:
// DELETE /threads/{threadId} with the agentId in the JSON body. It succeeds
// whether or not the caller has such a thread, so a client can retry after a
// lost response. The deleted field says whether there was one, and another
// user's thread looks the same as one that never existed.
func (r *CopilotKitRuntime) deleteThread(w http.ResponseWriter, request *http.Request) {
	identity, ok := signedInUser(w, request)
	if !ok {
		return
	}
	threadID := request.PathValue("threadId")
	if strings.TrimSpace(threadID) == "" {
		writeJSONErrorMessage(w, http.StatusBadRequest, "Invalid request", "threadId is required")
		return
	}
	var input struct {
		AgentID string `json:"agentId"`
	}
	payload, err := io.ReadAll(io.LimitReader(request.Body, maximumDeleteThreadBytes+1))
	if err != nil || len(payload) > maximumDeleteThreadBytes || json.Unmarshal(payload, &input) != nil {
		writeJSONErrorMessage(w, http.StatusBadRequest, "Invalid request", "a JSON body with agentId is required")
		return
	}
	agent, ok := r.byID[strings.TrimSpace(input.AgentID)]
	if !ok {
		writeJSONErrorMessage(w, http.StatusBadRequest, "Invalid request", "Valid agentId is required")
		return
	}

	// Finish the deletion even if the app closes right after asking for it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), deleteThreadTimeout)
	defer cancel()
	existed, err := r.runner.deleteThread(ctx, agent, identity, threadID)
	if err != nil {
		log.Printf("CopilotKit threads: delete failed for agent=%s thread=%s user=%s: %v", agent.id, threadID, identity.UserID, err)
		writeJSONError(w, http.StatusInternalServerError, "thread_delete_failed")
		return
	}
	if err := common.WriteJSON(w, http.StatusOK, map[string]any{"threadId": threadID, "deleted": existed}); err != nil {
		log.Printf("write JSON response: %v", err)
	}
}

// signedInUser returns the caller's identity, or answers 401 when the request
// is anonymous.
func signedInUser(w http.ResponseWriter, request *http.Request) (auth.Identity, bool) {
	identity, ok := auth.FromContext(request.Context())
	if !ok || identity.Public || strings.TrimSpace(identity.UserID) == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return auth.Identity{}, false
	}
	return identity, true
}

// deleteThread stops the thread's run and then removes everything stored for
// it. It reports whether the user had the thread. Rows are removed even when
// the session is already gone, so repeating a failed deletion completes it.
func (r *SessionAgentRunner) deleteThread(ctx context.Context, agent copilotKitAgent, identity auth.Identity, threadID string) (bool, error) {
	release, err := r.active.stopAndHold(ctx, runKey{
		AppName: agent.entry.AppName, AgentRoute: agent.entry.Route, UserID: identity.UserID, ThreadID: threadID,
	})
	if err != nil {
		return false, fmt.Errorf("stop active run: %w", err)
	}
	defer release()

	_, err = r.sessions.Get(ctx, &session.GetRequest{
		AppName: agent.entry.AppName, UserID: identity.UserID, SessionID: threadID, ExcludeEvents: true,
	})
	if err != nil && !errors.Is(err, session.ErrNotFound) {
		return false, fmt.Errorf("get session: %w", err)
	}
	existed := err == nil
	if err := r.sessions.Delete(ctx, &session.DeleteRequest{
		AppName: agent.entry.AppName, UserID: identity.UserID, SessionID: threadID,
	}); err != nil {
		return false, fmt.Errorf("delete session: %w", err)
	}
	return existed, nil
}

func (r *SessionAgentRunner) listThreads(ctx context.Context, agent copilotKitAgent, identity auth.Identity) ([]runtimeThread, error) {
	ctx, cancel := context.WithTimeout(ctx, agent.entry.Timeout)
	defer cancel()
	listed, err := r.sessions.List(ctx, &session.ListRequest{
		AppName: agent.entry.AppName,
		UserID:  identity.UserID,
	})
	if err != nil {
		return nil, err
	}

	threads := make([]runtimeThread, 0, len(listed.Sessions))
	for _, stored := range listed.Sessions {
		if stored == nil || strings.TrimSpace(stored.ID()) == "" {
			continue
		}
		updated := stored.LastUpdateTime().UTC()
		if updated.IsZero() {
			updated = time.Unix(0, 0).UTC()
		}
		nameValue, _ := stored.State().Get(sessionNameStateKey)
		name, _ := nameValue.(string)
		name = strings.TrimSpace(name)
		var namePointer *string
		if name != "" {
			namePointer = &name
		}
		timestamp := updated.Format(time.RFC3339Nano)
		threads = append(threads, runtimeThread{
			ID:             stored.ID(),
			OrganizationID: "",
			AgentID:        agent.id,
			CreatedByID:    identity.UserID,
			Name:           namePointer,
			CreatedAt:      timestamp,
			UpdatedAt:      timestamp,
		})
	}
	return threads, nil
}
