package app

import (
	"context"
	"fmt"
	"time"

	"github.com/aranlucas/agents/internal/agents/fitness"
	"github.com/aranlucas/agents/internal/agents/grocery"
	"github.com/aranlucas/agents/internal/agents/interview"
	"github.com/aranlucas/agents/internal/agents/jobs"
	"github.com/aranlucas/agents/internal/agents/travel"
	"github.com/aranlucas/agents/internal/agents/wellness"
	"github.com/aranlucas/agents/internal/bootstrap"
	"github.com/aranlucas/agents/internal/common"
	"github.com/aranlucas/agents/internal/providerpolicy"
	"github.com/aranlucas/agents/internal/providers/openai"

	"golang.org/x/sync/errgroup"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
)

// Specialists holds every built agent plus resources that must be released
// when the process stops.
type Specialists struct {
	bootstrap.Specialists
	close func() error
}

// Close releases the shared MCP connection after gateway requests finish.
func (s *Specialists) Close() error {
	if s.close != nil {
		return s.close()
	}
	return nil
}

// BuildSpecialists builds every agent concurrently. The toolsets (for example
// the AG-UI client-tool bridge) are attached to each.
func BuildSpecialists(ctx context.Context, rt *Runtime, toolsets ...tool.Toolset) (*Specialists, error) {
	cfg := rt.Config
	integrations := cfg.Integrations
	availableProviders := providerpolicy.FallbackProviders(cfg.Providers)
	webLoader := common.NewWebLoader(common.NewHTTPClient(20*time.Second, 4<<20), 100_000)
	krogerClient := grocery.NewKroger(common.NewHTTPClient(30*time.Second, 8<<20).Client, integrations.KrogerMCPURL)
	trvl := travel.NewTRVL(integrations.TRVLMCPURL, common.NewHTTPClient(20*time.Second, 8<<20).Client)
	complete := false
	defer func() {
		if !complete {
			_ = trvl.Close()
		}
	}()

	// Jobs and interview share one model for their longer conversations.
	careerProvider, err := providerpolicy.ResolveAgent(cfg.Providers, providerpolicy.Career)
	if err != nil {
		return nil, fmt.Errorf("configure career model: %w", err)
	}
	careerProvider.Fallbacks = nil
	careerModel := openai.New(careerProvider, rt.ModelHTTP, rt.Limiter)

	agentModel := func(workload providerpolicy.Workload) (model.LLM, error) {
		provider, err := providerpolicy.ResolveAgent(cfg.Providers, workload)
		if err != nil {
			return nil, fmt.Errorf("configure %s model: %w", workload, err)
		}
		built, err := openai.NewMulti(provider, availableProviders, rt.ModelHTTP, rt.Limiter)
		if err != nil {
			return nil, fmt.Errorf("configure %s fallbacks: %w", workload, err)
		}
		return built, nil
	}

	var (
		jobsAgent, interviewAgent                        agent.Agent
		travelAgent, fitnessAgent                        agent.Agent
		fitnessTaskAgent, groceryAgent, groceryTaskAgent agent.Agent
		fitnessModel                                     model.LLM
	)
	var builds errgroup.Group
	build := func(label string, constructor func() error) {
		builds.Go(func() error {
			if err := constructor(); err != nil {
				return fmt.Errorf("build %s: %w", label, err)
			}
			return nil
		})
	}
	build("jobs agent", func() (err error) {
		jobsAgent, err = jobs.New(careerModel, rt.Brave, webLoader, toolsets...)
		return err
	})
	build("interview agent", func() (err error) {
		interviewAgent, err = interview.New(careerModel, toolsets...)
		return err
	})
	build("travel agent", func() error {
		m, err := agentModel(providerpolicy.Travel)
		if err != nil {
			return err
		}
		travelAgent, err = travel.New(m, append(append([]tool.Toolset{}, toolsets...), trvl)...)
		return err
	})
	build("fitness agents", func() error {
		m, err := agentModel(providerpolicy.Fitness)
		if err != nil {
			return err
		}
		fitnessModel = m
		if fitnessAgent, err = fitness.New(m, rt.Fitness, rt.Brave, toolsets...); err != nil {
			return err
		}
		fitnessTaskAgent, err = fitness.NewTask(m, rt.Fitness, rt.Brave, toolsets...)
		return err
	})
	build("grocery agents", func() error {
		m, err := agentModel(providerpolicy.Grocery)
		if err != nil {
			return err
		}
		if groceryAgent, err = grocery.NewWithLibrary(m, krogerClient, rt.Brave, webLoader, rt.Groceries, toolsets...); err != nil {
			return err
		}
		groceryTaskAgent, err = grocery.NewTaskWithLibrary(m, krogerClient, rt.Brave, webLoader, rt.Groceries, toolsets...)
		return err
	})
	err = builds.Wait()
	result := &Specialists{close: trvl.Close}
	if err != nil {
		return nil, err
	}
	wellnessAgent, err := wellness.New(wellness.ModelSet{Coordinator: fitnessModel}, fitnessTaskAgent, groceryTaskAgent, toolsets...)
	if err != nil {
		return nil, fmt.Errorf("build wellness agent: %w", err)
	}
	result.Specialists = bootstrap.Specialists{
		Travel:    bootstrap.Binding{Agent: travelAgent, StateDefaults: travel.StateDefaults},
		Grocery:   bootstrap.Binding{Agent: groceryAgent, StateDefaults: grocery.StateDefaults},
		Fitness:   bootstrap.Binding{Agent: fitnessAgent, StateDefaults: fitness.StateDefaults},
		Wellness:  bootstrap.Binding{Agent: wellnessAgent, StateDefaults: wellness.StateDefaults},
		Jobs:      bootstrap.Binding{Agent: jobsAgent, StateDefaults: jobs.StateDefaults},
		Interview: bootstrap.Binding{Agent: interviewAgent, StateDefaults: interview.StateDefaults},
	}
	complete = true
	return result, nil
}
