// Package fitnessdata owns provider-neutral workout persistence and sync.
package fitnessdata

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aranlucas/agents/internal/storage"
)

const (
	SourceHealthConnect = "health_connect"
	// SourceUserReported marks workouts the person described in conversation.
	SourceUserReported = "user_reported"
	DefaultListLimit   = 100
	MaxListLimit       = 500
)

// Activity is the normalized workout contract shared by native sources,
// database persistence, and the fitness agent.
type Activity struct {
	ID                  string   `json:"id"`
	Source              string   `json:"source"`
	Name                string   `json:"name"`
	SportType           *string  `json:"sport_type,omitempty"`
	StartDate           *string  `json:"start_date,omitempty"`
	EndDate             *string  `json:"end_date,omitempty"`
	DistanceM           *float64 `json:"distance_m,omitempty"`
	MovingTimeS         *int     `json:"moving_time_s,omitempty"`
	ElapsedTimeS        *int     `json:"elapsed_time_s,omitempty"`
	TotalElevationGainM *float64 `json:"total_elevation_gain_m,omitempty"`
	AverageHeartrate    *float64 `json:"average_heartrate,omitempty"`
	PerceivedEffort     *int     `json:"perceived_effort,omitempty"`
	DataOrigin          *string  `json:"data_origin,omitempty"`
}

type Snapshot struct {
	Connected  bool       `json:"connected"`
	Source     string     `json:"source,omitempty"`
	SyncedAt   string     `json:"synced_at,omitempty"`
	Activities []Activity `json:"activities"`
}

type SyncResult struct {
	Accepted int    `json:"accepted"`
	SyncedAt string `json:"synced_at"`
}

type syncSourceRow struct {
	Source   string `json:"source"`
	SyncedAt string `json:"synced_at"`
}

// Mode says how a write relates to what the source showed before.
type Mode int

const (
	// Accumulate upserts rows and keeps every earlier row of the source visible.
	// Device syncs send changes, not the whole history, so they use it.
	Accumulate Mode = iota
	// Replace makes the write the source's whole current list. Earlier rows stay
	// stored but are no longer shown. An empty write means "nothing to show".
	Replace
	// Extend adds to the source's current list, which must itself be a Replace
	// list; rows of an earlier Accumulate history are not carried over.
	Extend
)

type Repository interface {
	Record(context.Context, string, string, []Activity, time.Time, Mode) (SyncResult, error)
	Snapshot(context.Context, string, int) (Snapshot, error)
}

type Store struct{ db storage.StatementRunner }

func NewStore(db *storage.DB) *Store { return &Store{db: db} }

// nextRevision is one more than the user's highest revision. It is evaluated
// inside the write transaction, which SQLite serializes, so concurrent or
// same-timestamp writes never share a revision.
const nextRevision = `(SELECT COALESCE(MAX(revision), 0) + 1 FROM fitness_source_state WHERE user_id = ?)`

// Record stores activities for a user and source in one transaction. The
// newest write, by revision and not by clock, decides which source and which
// activities Snapshot returns.
func (s *Store) Record(ctx context.Context, userID, source string, activities []Activity, now time.Time, mode Mode) (SyncResult, error) {
	if s == nil || s.db == nil {
		return SyncResult{}, errors.New("fitness activity store is required")
	}
	userID, source = strings.TrimSpace(userID), strings.TrimSpace(source)
	if userID == "" || source == "" {
		return SyncResult{}, errors.New("fitness activity identity and source are required")
	}
	if mode < Accumulate || mode > Extend {
		return SyncResult{}, errors.New("unknown fitness write mode")
	}
	if now.IsZero() {
		now = time.Now()
	}
	syncedAt := now.UTC().Format(time.RFC3339)
	updatedAt := now.UTC().UnixMilli()
	replaces := 0
	if mode != Accumulate {
		replaces = 1
	}
	statements := make([]storage.Statement, 0, 2*len(activities)+3)
	if mode == Extend {
		// Keep the current list visible under the new revision. Must run before
		// the state row moves to that revision.
		statements = append(statements, storage.Statement{
			SQL: `UPDATE fitness_activity_revisions SET revision = ` + nextRevision + `
                  WHERE user_id = ? AND source = ? AND revision = (
                    SELECT revision FROM fitness_source_state WHERE user_id = ? AND source = ? AND replaces = 1)`,
			Params: []any{userID, userID, source, userID, source},
		})
	}
	statements = append(statements,
		storage.Statement{
			SQL: `INSERT INTO fitness_source_state (user_id, source, revision, replaces)
                  VALUES (?, ?, ` + nextRevision + `, ?)
                  ON CONFLICT(user_id, source) DO UPDATE SET
                    revision = excluded.revision, replaces = excluded.replaces`,
			Params: []any{userID, source, userID, replaces},
		},
		storage.Statement{
			SQL: `INSERT INTO fitness_sync_sources (user_id, source, synced_at, accepted_count)
                  VALUES (?, ?, ?, ?)
                  ON CONFLICT(user_id, source) DO UPDATE SET
                    synced_at = excluded.synced_at,
                    accepted_count = excluded.accepted_count`,
			Params: []any{userID, source, syncedAt, len(activities)},
		},
	)
	for _, activity := range activities {
		startDate := ""
		if activity.StartDate != nil {
			startDate = strings.TrimSpace(*activity.StartDate)
		}
		statements = append(statements, storage.Statement{
			SQL: `INSERT INTO fitness_activities (
                user_id, source, source_activity_id, name, sport_type, start_date, end_date,
                distance_m, moving_time_s, elapsed_time_s, total_elevation_gain_m,
                average_heartrate, perceived_effort, data_origin, updated_at
              ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
              ON CONFLICT(user_id, source, source_activity_id) DO UPDATE SET
                name = excluded.name,
                sport_type = excluded.sport_type,
                start_date = excluded.start_date,
                end_date = excluded.end_date,
                distance_m = excluded.distance_m,
                moving_time_s = excluded.moving_time_s,
                elapsed_time_s = excluded.elapsed_time_s,
                total_elevation_gain_m = excluded.total_elevation_gain_m,
                average_heartrate = excluded.average_heartrate,
                perceived_effort = excluded.perceived_effort,
                data_origin = excluded.data_origin,
                updated_at = excluded.updated_at`,
			Params: []any{
				userID, source, activity.ID, activity.Name, activity.SportType, startDate, activity.EndDate,
				activity.DistanceM, activity.MovingTimeS, activity.ElapsedTimeS, activity.TotalElevationGainM,
				activity.AverageHeartrate, activity.PerceivedEffort, activity.DataOrigin, updatedAt,
			},
		}, storage.Statement{
			SQL: `INSERT INTO fitness_activity_revisions (user_id, source, source_activity_id, revision)
                  VALUES (?, ?, ?, (SELECT revision FROM fitness_source_state WHERE user_id = ? AND source = ?))
                  ON CONFLICT(user_id, source, source_activity_id) DO UPDATE SET revision = excluded.revision`,
			Params: []any{userID, source, activity.ID, userID, source},
		})
	}
	if _, err := s.db.Run(ctx, statements...); err != nil {
		return SyncResult{}, fmt.Errorf("record fitness activities: %w", err)
	}
	return SyncResult{Accepted: len(activities), SyncedAt: syncedAt}, nil
}

// newestSource picks the user's most recently written source. Rows without a
// state row are legacy and rank as revision 0, after anything written since.
const newestSource = `SELECT s.source FROM fitness_sync_sources s
  LEFT JOIN fitness_source_state t ON t.user_id = s.user_id AND t.source = s.source
  WHERE s.user_id = ?
  ORDER BY COALESCE(t.revision, 0) DESC, s.synced_at DESC, s.source LIMIT 1`

// Snapshot returns the newest source and only that source's current
// activities, so rows from another source or from a superseded report never
// appear as part of it. Both reads share one transaction.
func (s *Store) Snapshot(ctx context.Context, userID string, limit int) (Snapshot, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return Snapshot{}, errors.New("fitness activity identity is required")
	}
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	results, err := s.db.Run(
		ctx,
		storage.Statement{
			SQL:    `SELECT source, synced_at FROM fitness_sync_sources WHERE user_id = ? AND source = (` + newestSource + `)`,
			Params: []any{userID, userID},
		},
		storage.Statement{
			SQL: `SELECT a.source_activity_id AS id, a.source, a.name, a.sport_type, a.start_date, a.end_date,
                    a.distance_m, a.moving_time_s, a.elapsed_time_s, a.total_elevation_gain_m,
                    a.average_heartrate, a.perceived_effort, a.data_origin
                  FROM fitness_activities a
                  LEFT JOIN fitness_source_state t ON t.user_id = a.user_id AND t.source = a.source
                  LEFT JOIN fitness_activity_revisions r
                    ON r.user_id = a.user_id AND r.source = a.source AND r.source_activity_id = a.source_activity_id
                  WHERE a.user_id = ? AND a.source = (` + newestSource + `)
                    AND (COALESCE(t.replaces, 0) = 0 OR COALESCE(r.revision, 0) = t.revision)
                  ORDER BY a.start_date DESC, a.source_activity_id LIMIT ?`,
			Params: []any{userID, userID, limit},
		},
	)
	if err != nil {
		return Snapshot{}, fmt.Errorf("load fitness activities: %w", err)
	}
	snapshot := Snapshot{Activities: []Activity{}}
	if len(results[0].Rows) > 0 {
		var row syncSourceRow
		if err := json.Unmarshal(results[0].Rows[0], &row); err != nil || row.Source == "" || row.SyncedAt == "" {
			return Snapshot{}, errors.New("decode fitness sync source")
		}
		snapshot.Connected = true
		snapshot.Source = row.Source
		snapshot.SyncedAt = row.SyncedAt
	}
	for _, row := range results[1].Rows {
		activity, decodeErr := decodeActivity(row)
		if decodeErr != nil {
			return Snapshot{}, decodeErr
		}
		snapshot.Activities = append(snapshot.Activities, activity)
	}
	return snapshot, nil
}

func decodeActivity(raw jsontext.Value) (Activity, error) {
	var activity Activity
	if err := json.Unmarshal(raw, &activity); err != nil {
		return Activity{}, errors.New("decode fitness activity")
	}
	if activity.ID == "" || activity.Name == "" || activity.StartDate == nil || strings.TrimSpace(*activity.StartDate) == "" {
		return Activity{}, errors.New("decode fitness activity")
	}
	activity.StartDate = normalizedString(activity.StartDate)
	activity.SportType = normalizedString(activity.SportType)
	activity.EndDate = normalizedString(activity.EndDate)
	activity.DataOrigin = normalizedString(activity.DataOrigin)
	return activity, nil
}

func normalizedString(value *string) *string {
	if value == nil {
		return nil
	}
	text := strings.TrimSpace(*value)
	if text == "" {
		return nil
	}
	return &text
}
