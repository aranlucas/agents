package agui

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"sync"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/common"

	"golang.org/x/sync/errgroup"
	"google.golang.org/adk/v2/session"
)

// CopilotKitRuntimeVersion is the upstream runtime contract version mirrored
// by this gateway. Keep it aligned with the web/mobile CopilotKit packages.
const CopilotKitRuntimeVersion = "1.65.0"

type CapabilityFlag struct {
	Streaming bool `json:"streaming"`
}

type StateCapabilities struct {
	Snapshots       bool `json:"snapshots"`
	Deltas          bool `json:"deltas"`
	PersistentState bool `json:"persistentState"`
}

type ReasoningCapabilities struct {
	Supported bool `json:"supported"`
	Streaming bool `json:"streaming"`
}

type ToolCapabilities struct {
	Supported      bool `json:"supported"`
	ClientProvided bool `json:"clientProvided"`
}

type AgentCapabilities struct {
	Transport CapabilityFlag        `json:"transport"`
	State     StateCapabilities     `json:"state"`
	Reasoning ReasoningCapabilities `json:"reasoning"`
	Tools     ToolCapabilities      `json:"tools"`
}

func DefaultAgentCapabilities() AgentCapabilities {
	return AgentCapabilities{
		Transport: CapabilityFlag{Streaming: true},
		State:     StateCapabilities{Snapshots: true, Deltas: true, PersistentState: true},
		Reasoning: ReasoningCapabilities{Supported: true, Streaming: true},
		Tools:     ToolCapabilities{Supported: true, ClientProvided: true},
	}
}

type runtimeThreadEndpoints struct {
	List             bool `json:"list"`
	Inspect          bool `json:"inspect"`
	Mutations        bool `json:"mutations"`
	RealtimeMetadata bool `json:"realtimeMetadata"`
}

type runtimeAgentDescription struct {
	Name         string            `json:"name"`
	ClassName    string            `json:"className"`
	Description  string            `json:"description"`
	Capabilities AgentCapabilities `json:"capabilities"`
}

type runtimeInfoResponse struct {
	Version                       string                             `json:"version"`
	Agents                        map[string]runtimeAgentDescription `json:"agents"`
	AudioFileTranscriptionEnabled bool                               `json:"audioFileTranscriptionEnabled"`
	Mode                          string                             `json:"mode"`
	ThreadEndpoints               runtimeThreadEndpoints             `json:"threadEndpoints"`
	Suggestions                   bool                               `json:"suggestions"`
	A2UIEnabled                   bool                               `json:"a2uiEnabled"`
	OpenGenerativeUIEnabled       bool                               `json:"openGenerativeUIEnabled"`
	TelemetryDisabled             bool                               `json:"telemetryDisabled"`
}

type copilotKitAgent struct {
	id         string
	entry      agentruntime.Entry
	run        http.Handler
	suggestion func() http.Handler
}

// CopilotKitRuntime exposes the fetch-native v2 runtime's concrete SSE surface
// directly from the Go gateway. SQLite-backed ADK sessions provide durable connect
// replay, and activeRuns follows in-flight runs and cancels them within the
// gateway process.
type CopilotKitRuntime struct {
	runner  *SessionAgentRunner
	agents  []copilotKitAgent
	byRoute map[string]copilotKitAgent
}

// NewCopilotKitRuntime eagerly binds each registry entry's run handler and
// reuses it for the raw /<route>/agui endpoint and CopilotKit's
// /agent/<route>/run endpoint. Suggestion handlers are built on first use.
func NewCopilotKitRuntime(registry *agentruntime.Registry, sessions session.Service, opts ...Option) (*CopilotKitRuntime, error) {
	if registry == nil {
		return nil, errors.New("agent registry is required")
	}
	runner, err := NewSessionAgentRunner(sessions)
	if err != nil {
		return nil, err
	}
	entries := registry.Entries()
	runHandlers := make([]http.Handler, len(entries))
	var builds errgroup.Group
	for index, entry := range entries {
		builds.Go(func() error {
			var err error
			runHandlers[index], err = runner.newRunHandler(entry, opts...)
			if err != nil {
				return fmt.Errorf("build CopilotKit run handler for %s: %w", entry.Route, err)
			}
			return nil
		})
	}
	if err := builds.Wait(); err != nil {
		return nil, err
	}

	runtime := &CopilotKitRuntime{runner: runner, byRoute: make(map[string]copilotKitAgent, len(entries))}
	for index, entry := range entries {
		agent := copilotKitAgent{
			id: entry.Route, entry: entry, run: runHandlers[index],
			suggestion: lazySuggestionHandler(entry, suggestionOptions(opts)...),
		}
		runtime.agents = append(runtime.agents, agent)
		runtime.byRoute[entry.Route] = agent
	}
	return runtime, nil
}

// suggestionOptions keeps the runtime-wide options but ends them with the
// instant pacing suggestions need, so a gateway that always passes its
// conversational smoothing cannot slow suggestions down.
func suggestionOptions(opts []Option) []Option {
	return append(slices.Clone(opts), func(c *handlerConfig) {
		c.smoothing.Enabled = false
		c.smoothing.ChunkDelay = 0
	})
}

func lazySuggestionHandler(entry agentruntime.Entry, opts ...Option) func() http.Handler {
	return sync.OnceValue(func() http.Handler {
		handler, err := NewStatelessEntryHandler(entry, opts...)
		if err == nil {
			return handler
		}
		log.Printf("build CopilotKit suggestion handler for %s: %v", entry.Route, err)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSONErrorMessage(w, http.StatusInternalServerError, "Suggestion handler unavailable", "The suggestion handler could not be initialized.")
		})
	})
}

// EntryHandler returns the shared handler mounted at /<route>/agui.
func (r *CopilotKitRuntime) EntryHandler(route string) (http.Handler, bool) {
	agent, ok := r.byRoute[route]
	return agent.run, ok
}

// Register mounts the multi-route CopilotKit v2 REST/SSE contract.
func (r *CopilotKitRuntime) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /info", r.info)
	mux.HandleFunc("GET /threads", r.listThreads)
	mux.HandleFunc("DELETE /threads/{threadId}", r.deleteThread)
	for _, agent := range r.agents {
		base := "/agent/" + agent.id
		mux.Handle("POST "+base+"/run", agent.run)
		mux.Handle("POST "+base+"/suggest", lazyHandler(agent.suggestion))
		mux.Handle("POST "+base+"/connect", r.runner.connectHandler(agent))
		mux.Handle("POST "+base+"/stop/{threadId}", r.runner.stopHandler(agent))
	}
}

func lazyHandler(load func() http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		load().ServeHTTP(w, r)
	})
}

func (r *CopilotKitRuntime) info(w http.ResponseWriter, _ *http.Request) {
	capabilities := DefaultAgentCapabilities()
	agents := make(map[string]runtimeAgentDescription, len(r.agents))
	for _, agent := range r.agents {
		agents[agent.id] = runtimeAgentDescription{
			Name:         agent.id,
			ClassName:    "ADKGoAgent",
			Description:  agent.entry.AppName,
			Capabilities: capabilities,
		}
	}
	common.WriteJSONAndLogError(w, http.StatusOK, runtimeInfoResponse{
		Version: CopilotKitRuntimeVersion,
		Agents:  agents,
		Mode:    "sse",
		// Mutations stays false although threads can be deleted: the flag also
		// advertises rename and archive, which this gateway does not have.
		ThreadEndpoints: runtimeThreadEndpoints{List: true},
		Suggestions:     true,
	})
}
