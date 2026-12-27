package mcpruntime

import (
	"context"
	"time"

	"google.golang.org/adk/v2/agent"
)

// DeadlineContext keeps an invocation's read-only agent context but takes its
// deadline, cancellation and values from Context. Toolsets use it to bound MCP
// tool discovery without ending the run's own context.
type DeadlineContext struct {
	agent.ReadonlyContext
	context.Context
}

func (c DeadlineContext) Deadline() (time.Time, bool) { return c.Context.Deadline() }
func (c DeadlineContext) Done() <-chan struct{}       { return c.Context.Done() }
func (c DeadlineContext) Err() error                  { return c.Context.Err() }
func (c DeadlineContext) Value(key any) any           { return c.Context.Value(key) }
