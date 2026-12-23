package agui

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A run that starts while its thread is being deleted would write the thread
// back, so the thread stays closed to new runs until the deletion ends.
func TestStopAndHoldKeepsNewRunsOutUntilReleased(t *testing.T) {
	runs := newActiveRuns()
	key := runKey{AppName: "app", AgentRoute: "agent", UserID: "user", ThreadID: "thread"}
	start := func() error {
		lease, err := runs.startDurable(t.Context(), key, "run", time.Now().Add(time.Minute), func() {})
		if err != nil {
			return err
		}
		return lease.finish()
	}

	first, err := runs.stopAndHold(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	second, err := runs.stopAndHold(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	first()
	if err := start(); !errors.Is(err, ErrActiveRunExists) {
		t.Fatalf("start during the second deletion = %v, want %v", err, ErrActiveRunExists)
	}
	second()
	if err := start(); err != nil {
		t.Fatalf("start after both deletions: %v", err)
	}
}

// A run that ignores cancellation must fail the deletion, not hang it, and
// must not leave the thread closed.
func TestStopAndHoldGivesUpOnARunThatDoesNotStop(t *testing.T) {
	runs := newActiveRuns()
	key := runKey{AppName: "app", AgentRoute: "agent", UserID: "user", ThreadID: "thread"}
	lease, err := runs.startDurable(t.Context(), key, "run", time.Now().Add(time.Minute), func() {})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := runs.stopAndHold(ctx, key); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stopAndHold = %v, want %v", err, context.DeadlineExceeded)
	}
	if err := lease.finish(); err != nil {
		t.Fatal(err)
	}
	if _, err := runs.startDurable(t.Context(), key, "next", time.Now().Add(time.Minute), func() {}); err != nil {
		t.Fatalf("start after the failed deletion: %v", err)
	}
}
