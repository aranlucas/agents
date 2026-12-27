package common

import (
	"context"
	"errors"
	"testing"
)

type stubChecker struct{ err error }

func (c stubChecker) Health(context.Context) error { return c.err }

func TestHealthStatusReportsConfiguredAndMissingDependencies(t *testing.T) {
	for name, tc := range map[string]struct {
		checker HealthChecker
		want    string
	}{
		"healthy":      {stubChecker{}, "ok"},
		"failing":      {stubChecker{err: errors.New("down")}, "unavailable"},
		"unconfigured": {nil, "unconfigured"},
	} {
		if got := HealthStatus(t.Context(), tc.checker); got != tc.want {
			t.Errorf("%s: HealthStatus = %q, want %q", name, got, tc.want)
		}
	}
}
