package main

import (
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/fitnessdata"
)

func TestMemoryActivitiesStartEmptyAndFollowTheWriteMode(t *testing.T) {
	repository, now := newMemoryActivities(), time.Date(2027, 3, 10, 9, 0, 0, 0, time.UTC)
	snapshot, err := repository.Snapshot(t.Context(), "user", 10)
	if err != nil || snapshot.Connected || len(snapshot.Activities) != 0 {
		t.Fatalf("empty snapshot = %#v, %v", snapshot, err)
	}
	run := fitnessdata.Activity{ID: "a", Name: "Run"}
	ride := fitnessdata.Activity{ID: "b", Name: "Ride"}
	record := func(mode fitnessdata.Mode, activities ...fitnessdata.Activity) {
		t.Helper()
		if _, err := repository.Record(t.Context(), "user", fitnessdata.SourceUserReported, activities, now, mode); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		t.Helper()
		snapshot, err := repository.Snapshot(t.Context(), "user", 10)
		if err != nil || !snapshot.Connected {
			t.Fatalf("snapshot = %#v, %v", snapshot, err)
		}
		return len(snapshot.Activities)
	}
	record(fitnessdata.Replace, run)
	record(fitnessdata.Extend, ride, run)
	if got := count(); got != 2 {
		t.Fatalf("after add, activities = %d, want 2 without a duplicate", got)
	}
	record(fitnessdata.Replace)
	if got := count(); got != 0 {
		t.Fatalf("after replacing with none, activities = %d, want 0", got)
	}
}
