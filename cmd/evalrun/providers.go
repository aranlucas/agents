package main

import "context"

// noopLimiter satisfies openai.Limiter without any real rate limiting —
// eval runs are a handful of local calls, not production traffic.
type noopLimiter struct{}

func (noopLimiter) Acquire(context.Context, string, int) error { return nil }
