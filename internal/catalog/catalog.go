// Package catalog owns the static identity and surface metadata for every
// authored agent. Runtime construction remains explicit in each command; this
// package deliberately contains no agent constructors or tool registration.
package catalog

import "time"

// Spec is deployment-independent metadata for one authored agent. Route is
// both the gateway path and the agentId clients send to the CopilotKit
// runtime endpoints.
type Spec struct {
	Route   string
	AppName string
	Timeout time.Duration
}

var specs = [...]Spec{
	{Route: "travel", AppName: "collab_trip_agent", Timeout: 3 * time.Minute},
	{Route: "grocery", AppName: "grocery_agent", Timeout: 3 * time.Minute},
	{Route: "fitness", AppName: "fitness_agent", Timeout: 3 * time.Minute},
	{Route: "wellness", AppName: "wellness_agent", Timeout: 5 * time.Minute},
}

// All returns every authored agent in stable client display order.
func All() []Spec {
	return append([]Spec(nil), specs[:]...)
}
