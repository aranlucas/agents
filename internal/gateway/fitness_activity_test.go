package gateway

import (
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/storage"
)

const (
	fetchActivities = `{"name":"fetch_activities","arguments":{}}`
	said            = "I ran 5 km three days ago"
)

// runDate is a day within the recent window; the gateway uses the real clock.
var runDate = time.Now().UTC().AddDate(0, 0, -3).Format(time.DateOnly)

var recordRun = `{"name":"record_recent_activities","arguments":{"mode":"replace","activities":[{"name":"Easy run","sport_type":"run","start_date":"` + runDate + `","distance":5,"distance_unit":"km","quote":"` + said + `"}]}}`

const recordNone = `{"name":"record_recent_activities","arguments":{"mode":"replace","no_recent_activity_quote":"I have not trained since"}}`

func (g *factsGateway) countActivities(query string, args ...any) (count int) {
	g.t.Helper()
	db, err := storage.Open(g.database)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.SQL().QueryRowContext(g.t.Context(), query, args...).Scan(&count); err != nil {
		g.t.Fatal(err)
	}
	return count
}

// A new account has no fitness rows. Describing workouts in chat is the only
// production input, and it must connect that account alone.
func TestNewAccountConnectsFitnessDataByDescribingWorkouts(t *testing.T) {
	g := newFactsGateway(t, "alice=user_2alice")
	say := said

	stream := g.say("alice", "fitness/run", say, `{"calls":[`+fetchActivities+`]}`)
	if !strings.Contains(stream, "fitness_data_not_connected") {
		t.Fatalf("new account was not told to provide activity: %s", stream)
	}
	if !strings.Contains(g.tools, "record_recent_activities") {
		t.Fatalf("the fitness agent was not offered the recording tool: %s", g.tools)
	}

	stream = g.say("alice", "fitness/run", say, `{"calls":[`+recordRun+`,`+fetchActivities+`]}`)
	if strings.Contains(stream, "fitness_data_not_connected") || strings.Contains(stream, `"error"`) {
		t.Fatalf("recording failed: %s", stream)
	}
	if !strings.Contains(stream, "Easy run") || !strings.Contains(stream, runDate+"T00:00:00Z") {
		t.Fatalf("recorded activity not loaded: %s", stream)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_activities WHERE user_id = 'user_2alice' AND source = 'user_reported'`); n != 1 {
		t.Fatalf("alice rows = %d, want 1", n)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_sync_sources WHERE user_id = 'user_2alice'`); n != 1 {
		t.Fatalf("alice sync rows = %d, want 1", n)
	}

	// Another account sees nothing of it.
	stream = g.say("bob", "fitness/run", "Plan my week", `{"calls":[`+fetchActivities+`]}`)
	if !strings.Contains(stream, "fitness_data_not_connected") || strings.Contains(stream, "Easy run") {
		t.Fatalf("bob saw alice's activity or was marked connected: %s", stream)
	}
}

func TestSayingThereIsNoRecentActivityConnectsWithoutInventingHistory(t *testing.T) {
	g := newFactsGateway(t, "")
	none := `{"name":"record_recent_activities","arguments":{"mode":"replace","no_recent_activity_quote":"I have not trained in months"}}`
	stream := g.say("alice", "fitness/run", "I have not trained in months", `{"calls":[`+none+`]}`)
	if strings.Contains(stream, "fitness_data_not_connected") || strings.Contains(stream, `"error"`) {
		t.Fatalf("no-activity report failed: %s", stream)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_activities`); n != 0 {
		t.Fatalf("activities = %d, want 0", n)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_sync_sources`); n != 1 {
		t.Fatalf("sync rows = %d, want 1", n)
	}
}

func TestRecordingRejectsWorkoutsThePersonDidNotDescribe(t *testing.T) {
	g := newFactsGateway(t, "")
	stream := g.say("alice", "fitness/run", "Plan my week", `{"calls":[`+recordRun+`]}`)
	if !strings.Contains(stream, "not_stated") {
		t.Fatalf("invented workout was not refused: %s", stream)
	}
	future := `{"name":"record_recent_activities","arguments":{"mode":"replace","activities":[{"name":"Run","start_date":"2999-01-01","quote":"I ran"}]}}`
	stream = g.say("alice", "fitness/run", "I ran", `{"calls":[`+future+`]}`)
	if !strings.Contains(stream, "invalid_activity") {
		t.Fatalf("future workout was not refused: %s", stream)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_sync_sources`); n != 0 {
		t.Fatalf("sync rows = %d, want 0", n)
	}
}

func TestSuggestionsCannotRecordActivity(t *testing.T) {
	g := newFactsGateway(t, "")
	g.say("alice", "fitness/suggest", said, `{"text":"[]"}`)
	if strings.Contains(g.tools, "record_recent_activities") {
		t.Fatal("a suggestion was offered the recording tool")
	}
}

// The newest report is the person's current picture. Saying they have not
// trained must hide earlier reports from the plan, yet keep them stored.
func TestReportingNoActivityAfterAReportHidesEarlierWorkouts(t *testing.T) {
	g := newFactsGateway(t, "alice=user_2alice")
	g.say("alice", "fitness/run", said, `{"calls":[`+recordRun+`]}`)

	stream := g.say("alice", "fitness/run", "I have not trained since", `{"calls":[`+recordNone+`,`+fetchActivities+`]}`)
	if strings.Contains(stream, "Easy run") || strings.Contains(stream, `"error"`) || strings.Contains(stream, "fitness_data_not_connected") {
		t.Fatalf("earlier workout still presented or recording failed: %s", stream)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_activities WHERE user_id = 'user_2alice'`); n != 1 {
		t.Fatalf("stored history rows = %d, want 1", n)
	}
}

// Repeating a report, even in a later conversation, updates the workout.
func TestRepeatingAReportDoesNotDuplicateWorkouts(t *testing.T) {
	g := newFactsGateway(t, "")
	g.say("alice", "fitness/run", said, `{"calls":[`+recordRun+`]}`)
	g.say("alice", "fitness/run", said, `{"calls":[`+recordRun+`]}`)
	stream := g.say("alice", "fitness/run", said, `{"calls":[`+recordRun+`,`+fetchActivities+`]}`)
	if !strings.Contains(stream, "Easy run") {
		t.Fatalf("workout missing: %s", stream)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_activities`); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

// A distance the person never said must not be stored from a vague quote.
func TestRecordingRefusesMetricsTheQuoteDoesNotContain(t *testing.T) {
	g := newFactsGateway(t, "")
	invented := `{"name":"record_recent_activities","arguments":{"mode":"replace","activities":[{"name":"Run","start_date":"` + runDate + `","distance":10,"distance_unit":"km","quote":"I ran 5 km three days ago"}]}}`
	stream := g.say("alice", "fitness/run", said, `{"calls":[`+invented+`]}`)
	if !strings.Contains(stream, "not_stated") {
		t.Fatalf("invented distance was accepted: %s", stream)
	}
	if n := g.countActivities(`SELECT count(*) FROM fitness_activities`); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
}

// Rows synced before reports existed still show, and a person's report then
// takes over without the old device rows appearing as their own words.
func TestLegacyDeviceRowsAreReplacedByAReportWithoutBeingMixed(t *testing.T) {
	g := newFactsGateway(t, "alice=user_2alice")
	g.say("alice", "fitness/run", "hello", `{"calls":[`+fetchActivities+`]}`) // creates the database
	db, err := storage.Open(g.database)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO fitness_activities (user_id, source, source_activity_id, name, start_date, updated_at)
		 VALUES ('user_2alice', 'health_connect', 'h1', 'Watch run', '2026-01-05T00:00:00Z', 1)`,
		`INSERT INTO fitness_sync_sources VALUES ('user_2alice', 'health_connect', '2026-01-07T00:00:00Z', 1)`,
	} {
		if _, err := db.SQL().ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	stream := g.say("alice", "fitness/run", "hello", `{"calls":[`+fetchActivities+`]}`)
	if !strings.Contains(stream, "Watch run") {
		t.Fatalf("legacy row not shown: %s", stream)
	}
	stream = g.say("alice", "fitness/run", said, `{"calls":[`+recordRun+`,`+fetchActivities+`]}`)
	if strings.Contains(stream, "Watch run") || !strings.Contains(stream, "Easy run") {
		t.Fatalf("report did not replace the device rows: %s", stream)
	}
}
