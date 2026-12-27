package main

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/aranlucas/agents/internal/fitnessdata"
)

// memoryActivities stands in for the SQLite store during local evals, so the
// fitness agent has the same fetch_activities and record_recent_activities
// tools it has in production and starts with nothing recorded.
type memoryActivities struct {
	mu       sync.Mutex
	source   string
	syncedAt string
	current  map[string][]fitnessdata.Activity
}

func newMemoryActivities() *memoryActivities {
	return &memoryActivities{current: map[string][]fitnessdata.Activity{}}
}

func (m *memoryActivities) Record(_ context.Context, userID, source string, activities []fitnessdata.Activity, now time.Time, mode fitnessdata.Mode) (fitnessdata.SyncResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := slices.Clone(m.current[userID])
	if mode == fitnessdata.Replace {
		list = nil
	}
	for _, activity := range activities {
		index := slices.IndexFunc(list, func(existing fitnessdata.Activity) bool { return existing.ID == activity.ID })
		if index >= 0 {
			list[index] = activity
		} else {
			list = append(list, activity)
		}
	}
	m.current[userID], m.source = list, source
	m.syncedAt = now.UTC().Format(time.RFC3339)
	return fitnessdata.SyncResult{Accepted: len(activities), SyncedAt: m.syncedAt}, nil
}

func (m *memoryActivities) Snapshot(_ context.Context, userID string, _ int) (fitnessdata.Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.source == "" {
		return fitnessdata.Snapshot{Activities: []fitnessdata.Activity{}}, nil
	}
	return fitnessdata.Snapshot{Connected: true, Source: m.source, SyncedAt: m.syncedAt, Activities: slices.Clone(m.current[userID])}, nil
}
