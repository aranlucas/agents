package agui

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/common"
	"github.com/aranlucas/agents/internal/observability"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"google.golang.org/adk/v2/session"
)

// SessionAgentRunner is the gateway's concrete CopilotKit runner. ADK's SQLite-backed
// session service owns durable state and event history, and one in-process
// registry owns active runs, replay and stop. Unlike IntelligenceAgentRunner, it does not require a managed control plane
// or realtime metadata subscription.
type SessionAgentRunner struct {
	sessions session.Service
	active   *activeRuns
}

func NewSessionAgentRunner(sessions session.Service) (*SessionAgentRunner, error) {
	if sessions == nil {
		return nil, errors.New("session service is required")
	}
	return &SessionAgentRunner{sessions: sessions, active: newActiveRuns()}, nil
}

func (r *SessionAgentRunner) newRunHandler(entry agentruntime.Entry, opts ...Option) (http.Handler, error) {
	runOptions := append([]Option(nil), opts...)
	runOptions = append(runOptions, withActiveRuns(r.active))
	return NewEntryHandler(entry, r.sessions, runOptions...)
}

func (r *SessionAgentRunner) connectHandler(agent copilotKitAgent) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		input, err := decodeRunInput(request.Body)
		if err != nil {
			writeJSONErrorMessage(w, http.StatusBadRequest, "Invalid request body", err.Error())
			return
		}
		identity := requestIdentity(request.Context())
		key := runKey{
			AppName:    agent.entry.AppName,
			AgentRoute: agent.entry.Route,
			UserID:     effectiveUserID(identity, input.ThreadID),
			ThreadID:   input.ThreadID,
		}

		local := r.active.lookup(key)

		var state stateResponse
		ctx := request.Context()
		if local == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(request.Context(), agent.entry.Timeout)
			defer cancel()
			state, err = loadThreadState(ctx, r.sessions, agent.entry, identity, input.ThreadID)
			if err != nil {
				log.Printf("CopilotKit connect: session lookup failed for agent=%s thread=%s: %v", agent.id, input.ThreadID, err)
				writeJSONError(w, http.StatusInternalServerError, "state_unavailable")
				return
			}
		}

		writeSSEHeaders(w)
		w.WriteHeader(http.StatusOK)
		emitter := newReplayAwareEmitter(w, nil)
		emitFailure := func(streamErr error) {
			if _, ok := errors.AsType[*eventTransportError](streamErr); ok {
				return
			}
			terminalCtx := context.WithoutCancel(request.Context())
			log.Printf("CopilotKit connect failed: agent=%s thread=%s: %v", agent.id, input.ThreadID, streamErr)
			observability.CaptureError(terminalCtx, streamErr, observability.ErrorDetails{
				Operation: "agent.connect",
				Tags:      map[string]string{"agent.app_name": agent.entry.AppName, "agent.route": agent.entry.Route},
				Context:   map[string]any{"run_id": input.RunID, "thread_id": input.ThreadID},
			})
			if err := emitter.Emit(terminalCtx, sanitizeRunError(input.RunID, streamErr)); err != nil && !errors.Is(err, errEventAfterTerminal) {
				log.Printf("CopilotKit connect: terminal emission failed for agent=%s thread=%s: %v", agent.id, input.ThreadID, err)
			}
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				emitFailure(fmt.Errorf("AG-UI connect panic: %v", recovered))
			}
		}()
		if local != nil {
			if err := local.replay(request.Context(), func(encoded []byte) error {
				return emitter.emitEncoded(request.Context(), encoded)
			}); err != nil && request.Context().Err() == nil {
				emitFailure(err)
			}
			return
		}

		if err := emitter.Emit(ctx, events.NewRunStartedEvent(input.ThreadID, input.RunID)); err != nil {
			emitFailure(err)
			return
		}
		if err := emitter.Emit(ctx, events.NewMessagesSnapshotEvent(state.Messages)); err != nil {
			emitFailure(err)
			return
		}
		if err := emitter.Emit(ctx, events.NewStateSnapshotEvent(state.State)); err != nil {
			emitFailure(err)
			return
		}
		finishedOutcome := events.WithSuccessOutcome()
		if len(state.Interrupts) > 0 {
			finishedOutcome = events.WithInterruptOutcome(state.Interrupts)
		}
		if err := emitter.Emit(ctx, events.NewRunFinishedEventWithOptions(input.ThreadID, input.RunID, finishedOutcome)); err != nil {
			emitFailure(err)
		}
	})
}

func (r *SessionAgentRunner) stopHandler(agent copilotKitAgent) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		threadID := strings.TrimSpace(request.PathValue("threadId"))
		if threadID == "" {
			writeJSONErrorMessage(w, http.StatusBadRequest, "Invalid request", "threadId is required")
			return
		}
		identity := requestIdentity(request.Context())
		stopped := r.active.stop(runKey{
			AppName:    agent.entry.AppName,
			AgentRoute: agent.entry.Route,
			UserID:     effectiveUserID(identity, threadID),
			ThreadID:   threadID,
		})
		if !stopped {
			common.WriteJSONAndLogError(w, http.StatusOK, map[string]any{
				"stopped": false,
				"message": fmt.Sprintf("No active run for thread '%s'.", threadID),
			})
			return
		}
		common.WriteJSONAndLogError(w, http.StatusOK, map[string]any{
			"stopped": true,
			"interrupt": map[string]string{
				"type": "RUN_ERROR", "message": "Run stopped by user", "code": "STOPPED",
			},
		})
	})
}

func writeSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
}
