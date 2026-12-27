package fitnessdata

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/storage"
)

func newDB(t *testing.T) (*Store, *storage.DB) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "agents.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewStore(db), db
}

func workout(id, name, day string) Activity {
	start := day + "T00:00:00Z"
	return Activity{ID: id, Source: SourceUserReported, Name: name, StartDate: &start}
}

func names(t *testing.T, s *Store, user string) []string {
	t.Helper()
	snapshot, err := s.Snapshot(t.Context(), user, 50)
	if err != nil {
		t.Fatal(err)
	}
	result := []string{}
	for _, activity := range snapshot.Activities {
		result = append(result, activity.Name)
	}
	return result
}

func count(t *testing.T, db *storage.DB, query string, args ...any) (n int) {
	t.Helper()
	if err := db.SQL().QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func equal(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// Writes with the same timestamp, the usual case for two quick reports, must
// still have one deterministic winner: the later call.
func TestLaterReportWinsEvenAtTheSameTimestamp(t *testing.T) {
	store, db := newDB(t)
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	for _, write := range []struct {
		activities []Activity
		want       []string
	}{
		{[]Activity{workout("a", "Long run", "2027-03-01")}, []string{"Long run"}},
		{[]Activity{workout("b", "Swim", "2027-03-02")}, []string{"Swim"}},
		{nil, []string{}}, // "I have not trained": nothing from earlier reports may survive
		{[]Activity{workout("a", "Long run", "2027-03-01")}, []string{"Long run"}},
	} {
		if _, err := store.Record(t.Context(), "u1", SourceUserReported, write.activities, now, Replace); err != nil {
			t.Fatal(err)
		}
		if got := names(t, store, "u1"); !equal(got, write.want) {
			t.Fatalf("after report: activities = %v, want %v", got, write.want)
		}
	}
	snapshot, _ := store.Snapshot(t.Context(), "u1", 50)
	if !snapshot.Connected || snapshot.Source != SourceUserReported {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	// Superseded reports are history, not deleted.
	if n := count(t, db, `SELECT count(*) FROM fitness_activities WHERE user_id = 'u1'`); n != 2 {
		t.Fatalf("stored rows = %d, want 2 (Long run, Swim)", n)
	}
}

func TestExtendKeepsCurrentListAndCorrectionsUpdateInPlace(t *testing.T) {
	store, db := newDB(t)
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	record := func(mode Mode, activities ...Activity) {
		t.Helper()
		if _, err := store.Record(t.Context(), "u1", SourceUserReported, activities, now, mode); err != nil {
			t.Fatal(err)
		}
	}
	record(Replace, workout("old", "Superseded", "2027-02-01"))
	record(Replace, workout("a", "Run", "2027-03-01"), workout("b", "Ride", "2027-03-03"))
	record(Extend, workout("c", "Swim", "2027-03-05"))
	if got := names(t, store, "u1"); !equal(got, []string{"Swim", "Ride", "Run"}) {
		t.Fatalf("after extend = %v", got)
	}
	// Repeating "Run" with a corrected value updates it; there is no duplicate.
	corrected := workout("a", "Run", "2027-03-01")
	distance := 8000.0
	corrected.DistanceM = &distance
	record(Extend, corrected)
	record(Extend, corrected)
	snapshot, _ := store.Snapshot(t.Context(), "u1", 50)
	if len(snapshot.Activities) != 3 || *snapshot.Activities[2].DistanceM != 8000 {
		t.Fatalf("after correction = %#v", snapshot.Activities)
	}
	if n := count(t, db, `SELECT count(*) FROM fitness_activities WHERE user_id = 'u1'`); n != 4 {
		t.Fatalf("stored rows = %d, want 4", n)
	}
}

func TestOneUsersReportNeverChangesAnotherUser(t *testing.T) {
	store, _ := newDB(t)
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	for _, user := range []string{"alice", "bob"} {
		if _, err := store.Record(t.Context(), user, SourceUserReported, []Activity{workout("a", user+" run", "2027-03-01")}, now, Replace); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Record(t.Context(), "alice", SourceUserReported, nil, now, Replace); err != nil {
		t.Fatal(err)
	}
	if got := names(t, store, "alice"); len(got) != 0 {
		t.Fatalf("alice = %v, want none", got)
	}
	if got := names(t, store, "bob"); !equal(got, []string{"bob run"}) {
		t.Fatalf("bob = %v, want his own run untouched", got)
	}
	if snapshot, _ := store.Snapshot(t.Context(), "carol", 50); snapshot.Connected || len(snapshot.Activities) != 0 {
		t.Fatalf("carol = %#v", snapshot)
	}
}

// Databases written before revisions existed have no state rows. Their device
// rows must still show in full, and must never be presented once the person
// has reported, nor come back after they say they have no activity.
func TestLegacyDeviceRowsStayUntilTheSourceIsSupersededByAReport(t *testing.T) {
	store, db := newDB(t)
	for _, statement := range []string{
		`INSERT INTO fitness_activities (user_id, source, source_activity_id, name, start_date, updated_at)
		 VALUES ('u1', 'health_connect', 'h1', 'Watch run', '2027-01-05T00:00:00Z', 1),
		        ('u1', 'health_connect', 'h2', 'Watch ride', '2027-01-06T00:00:00Z', 1)`,
		`INSERT INTO fitness_sync_sources VALUES ('u1', 'health_connect', '2027-01-07T00:00:00Z', 2)`,
	} {
		if _, err := db.SQL().ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := store.Snapshot(t.Context(), "u1", 50)
	if err != nil || snapshot.Source != SourceHealthConnect || len(snapshot.Activities) != 2 {
		t.Fatalf("legacy snapshot = %#v / %v", snapshot, err)
	}

	// A new device sync is accumulating: it adds to the legacy rows.
	start := "2027-01-08T00:00:00Z"
	if _, err := store.Record(t.Context(), "u1", SourceHealthConnect, []Activity{{ID: "h3", Name: "Watch swim", StartDate: &start}}, time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC), Accumulate); err != nil {
		t.Fatal(err)
	}
	if got := names(t, store, "u1"); len(got) != 3 {
		t.Fatalf("after sync = %v, want 3 device rows", got)
	}

	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	if _, err := store.Record(t.Context(), "u1", SourceUserReported, []Activity{workout("a", "Reported run", "2027-03-01")}, now, Replace); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = store.Snapshot(t.Context(), "u1", 50)
	if snapshot.Source != SourceUserReported || len(snapshot.Activities) != 1 || snapshot.Activities[0].Source != SourceUserReported {
		t.Fatalf("report snapshot mixes sources: %#v", snapshot)
	}
	if _, err := store.Record(t.Context(), "u1", SourceUserReported, nil, now, Replace); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = store.Snapshot(t.Context(), "u1", 50)
	if !snapshot.Connected || snapshot.Source != SourceUserReported || len(snapshot.Activities) != 0 {
		t.Fatalf("no-activity report still shows old rows: %#v", snapshot)
	}
	if n := count(t, db, `SELECT count(*) FROM fitness_activities WHERE user_id = 'u1'`); n != 4 {
		t.Fatalf("stored rows = %d, want all 4 kept", n)
	}
}

func TestRecordRejectsMissingIdentityAndUnknownMode(t *testing.T) {
	store, _ := newDB(t)
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	if _, err := store.Record(t.Context(), " ", SourceUserReported, nil, now, Replace); err == nil {
		t.Error("blank user accepted")
	}
	if _, err := store.Record(t.Context(), "u1", SourceUserReported, nil, now, Mode(9)); err == nil {
		t.Error("unknown mode accepted")
	}
}
