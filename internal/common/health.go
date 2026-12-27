package common

import "context"

// HealthChecker is satisfied by *storage.DB.
type HealthChecker interface {
	Health(context.Context) error
}

// HealthStatus reports "ok", "unavailable", or "unconfigured" for one dependency.
func HealthStatus(ctx context.Context, checker HealthChecker) string {
	if checker == nil {
		return "unconfigured"
	}
	if err := checker.Health(ctx); err != nil {
		return "unavailable"
	}
	return "ok"
}
