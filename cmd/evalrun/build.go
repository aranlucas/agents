package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/aranlucas/agents/internal/common"
	"github.com/aranlucas/agents/internal/config"
	"github.com/aranlucas/agents/internal/providerpolicy"
	"github.com/aranlucas/agents/internal/providers/openai"

	"github.com/aranlucas/agents/internal/agents/fitness"
	"github.com/aranlucas/agents/internal/agents/grocery"
	"github.com/aranlucas/agents/internal/agents/travel"
	"github.com/aranlucas/agents/internal/agents/wellness"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
)

// Built is one constructed agent ready for eval, plus any provider
// substitutions made because a production key was unavailable locally.
type Built struct {
	Name          string
	Agent         agent.Agent
	StateDefaults func() map[string]any
	// Sessions is shared with the toolsets that read the conversation, such as
	// record_recent_activities, which checks quotes against what the person said.
	Sessions session.Service
	Notes    []string
	close    func() error
}

func (b Built) Close() error {
	if b.close != nil {
		return b.close()
	}
	return nil
}

func newAgentModel(providers map[string]config.Provider, workload providerpolicy.Workload, notes *[]string) (*openai.Model, error) {
	policy, err := providerpolicy.Agent(workload)
	if err != nil {
		return nil, err
	}
	provider, note, err := providerpolicy.ResolveEval(providers, policy)
	if err != nil {
		return nil, err
	}
	if note != "" {
		*notes = append(*notes, note)
	}
	return openai.New(provider, nil, noopLimiter{}), nil
}

func buildAgent(ctx context.Context, name string, providers map[string]config.Provider) (Built, error) {
	var notes []string
	integrations, err := config.LoadIntegrations(os.Getenv)
	if err != nil {
		return Built{}, err
	}
	switch name {
	case "travel":
		m, err := newAgentModel(providers, providerpolicy.Travel, &notes)
		if err != nil {
			return Built{}, err
		}
		trvl := travel.NewTRVL(integrations.TRVLMCPURL, travel.TRVLTokens(config.DefaultAuthIssuer, integrations.TRVLMCPClientSecret, integrations.TRVLMCPURL), &http.Client{Timeout: 20 * time.Second})
		built, err := travel.New(m, trvl)
		if err != nil {
			_ = trvl.Close()
		}
		return Built{Name: name, Agent: built, StateDefaults: travel.StateDefaults, Notes: notes, close: trvl.Close}, err

	case "fitness":
		m, err := newAgentModel(providers, providerpolicy.Fitness, &notes)
		if err != nil {
			return Built{}, err
		}
		sessions, activities := session.InMemoryService(), newMemoryActivities()
		built, err := fitness.New(m, activities, nil, fitness.NewActivityLog(activities, sessions, time.Now))
		return Built{Name: name, Agent: built, StateDefaults: fitness.StateDefaults, Sessions: sessions, Notes: notes}, err

	case "grocery":
		m, err := newAgentModel(providers, providerpolicy.Grocery, &notes)
		if err != nil {
			return Built{}, err
		}
		kroger := grocery.NewKroger(common.NewHTTPClient(30*time.Second, 8<<20).Client, integrations.KrogerMCPURL)
		loader := common.NewWebLoader(common.NewHTTPClient(20*time.Second, 4<<20), 100_000)
		built, err := grocery.New(m, kroger, nil, loader)
		return Built{Name: name, Agent: built, StateDefaults: grocery.StateDefaults, Notes: notes}, err

	case "wellness":
		fm, err := newAgentModel(providers, providerpolicy.Wellness, &notes)
		if err != nil {
			return Built{}, err
		}
		sessions, activities := session.InMemoryService(), newMemoryActivities()
		fitnessTask, err := fitness.NewTask(fm, activities, nil, fitness.NewActivityLog(activities, sessions, time.Now))
		if err != nil {
			return Built{}, fmt.Errorf("build fitness task agent: %w", err)
		}
		gm, err := newAgentModel(providers, providerpolicy.Grocery, &notes)
		if err != nil {
			return Built{}, err
		}
		kroger := grocery.NewKroger(common.NewHTTPClient(30*time.Second, 8<<20).Client, integrations.KrogerMCPURL)
		loader := common.NewWebLoader(common.NewHTTPClient(20*time.Second, 4<<20), 100_000)
		groceryTask, err := grocery.NewTask(gm, kroger, nil, loader)
		if err != nil {
			return Built{}, fmt.Errorf("build grocery task agent: %w", err)
		}
		built, err := wellness.New(fm, fitnessTask, groceryTask)
		return Built{Name: name, Agent: built, StateDefaults: wellness.StateDefaults, Sessions: sessions, Notes: notes}, err

	}
	return Built{}, fmt.Errorf("unknown agent %q", name)
}
