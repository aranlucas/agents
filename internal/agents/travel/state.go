package travel

import (
	"github.com/aranlucas/agents/internal/agentruntime"

	"google.golang.org/adk/v2/session"
)

const AppName = "collab_trip_agent"

type TravelStatus string

const (
	StatusIdle        TravelStatus = "idle"
	StatusDrafting    TravelStatus = "drafting"
	StatusReadyToBook TravelStatus = "ready_to_book"
)

type TravelState struct {
	Destination   string       `json:"destination"`
	StartDate     string       `json:"start_date"`
	EndDate       string       `json:"end_date"`
	Travelers     int          `json:"travelers"`
	BudgetUSD     int          `json:"budget_usd"`
	Headline      string       `json:"headline"`
	Flights       string       `json:"flights"`
	Itinerary     string       `json:"itinerary"`
	Summary       string       `json:"summary"`
	Status        TravelStatus `json:"status"`
	ReviewSummary string       `json:"review_summary"`
}

func Defaults() TravelState {
	return TravelState{Travelers: 1, Status: StatusIdle}
}

func StateDefaults() map[string]any {
	return agentruntime.StateMap(Defaults())
}

func readState(source session.ReadonlyState) TravelState {
	state := agentruntime.ReadState(source, Defaults())
	if state.Travelers < 1 {
		state.Travelers = 1
	}
	if state.Status == "" {
		state.Status = StatusIdle
	}
	return state
}
