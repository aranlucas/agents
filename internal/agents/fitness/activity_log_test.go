package fitness

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/fitnessdata"
)

func TestValidateReportedRejectsBadInput(t *testing.T) {
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	five, negative, nan, huge := 5.0, -1.0, math.NaN(), 2000.0
	run := func(modify func(*ReportedActivity)) RecordActivitiesArgs {
		activity := ReportedActivity{Name: "Run", StartDate: "2027-03-09", Quote: "I ran"}
		modify(&activity)
		return RecordActivitiesArgs{Mode: "replace", Activities: []ReportedActivity{activity}}
	}
	for name, input := range map[string]RecordActivitiesArgs{
		"no mode":            {Activities: []ReportedActivity{{Name: "Run", StartDate: "2027-03-09"}}},
		"unknown mode":       {Mode: "append", NoRecentActivityQuote: "none"},
		"neither":            {Mode: "replace"},
		"both":               {Mode: "replace", NoRecentActivityQuote: "none", Activities: []ReportedActivity{{Name: "Run", StartDate: "2027-03-09"}}},
		"clearing with add":  {Mode: "add", NoRecentActivityQuote: "none"},
		"empty name":         run(func(a *ReportedActivity) { a.Name = " " }),
		"long name":          run(func(a *ReportedActivity) { a.Name = strings.Repeat("x", 121) }),
		"future":             run(func(a *ReportedActivity) { a.StartDate = "2027-03-20" }),
		"too old":            run(func(a *ReportedActivity) { a.StartDate = "2025-01-01" }),
		"bad date":           run(func(a *ReportedActivity) { a.StartDate = "last week" }),
		"invented time":      run(func(a *ReportedActivity) { a.StartDate = "2027-03-09T07:30:00Z" }),
		"distance no unit":   run(func(a *ReportedActivity) { a.Distance = &five }),
		"distance bad unit":  run(func(a *ReportedActivity) { a.Distance, a.DistanceUnit = &five, "furlong" }),
		"negative distance":  run(func(a *ReportedActivity) { a.Distance, a.DistanceUnit = &negative, "km" }),
		"nan distance":       run(func(a *ReportedActivity) { a.Distance, a.DistanceUnit = &nan, "km" }),
		"huge distance":      run(func(a *ReportedActivity) { a.Distance, a.DistanceUnit = &huge, "km" }),
		"unit without value": run(func(a *ReportedActivity) { a.DurationUnit = "min" }),
		"duplicate": {Mode: "replace", Activities: []ReportedActivity{
			{Name: "Run", StartDate: "2027-03-09"}, {Name: " run ", StartDate: "2027-03-09"},
		}},
		"21 workouts": {Mode: "replace", Activities: make([]ReportedActivity, 21)},
	} {
		if _, _, failure := validateReported(input, now); failure == nil || failure.Error == nil || failure.Error.Code != "invalid_activity" {
			t.Errorf("%s: failure = %#v", name, failure)
		}
	}
}

// Metrics reach storage in meters and seconds, and repeating a workout in
// different spelling maps to the same stored ID so it updates in place.
func TestValidateReportedConvertsUnitsAndKeepsIDsStable(t *testing.T) {
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	miles, hours := 3.1, 1.5
	got, mode, failure := validateReported(RecordActivitiesArgs{Mode: "add", Activities: []ReportedActivity{
		{Name: "Run", StartDate: "2027-03-09", Distance: &miles, DistanceUnit: "mi", Duration: &hours, DurationUnit: "hour"},
	}}, now)
	if failure != nil || mode != fitnessdata.Extend || len(got) != 1 {
		t.Fatalf("got/mode/failure = %#v / %v / %#v", got, mode, failure)
	}
	if d := *got[0].DistanceM; math.Abs(d-4988.9664) > 0.001 {
		t.Errorf("distance_m = %v, want 4988.9664", d)
	}
	if *got[0].MovingTimeS != 5400 || *got[0].StartDate != "2027-03-09T00:00:00Z" {
		t.Errorf("activity = %#v", got[0])
	}
	again, _, _ := validateReported(RecordActivitiesArgs{Mode: "replace", Activities: []ReportedActivity{{Name: " RUN ", StartDate: "2027-03-09"}}}, now)
	if len(again) != 1 || again[0].ID != got[0].ID {
		t.Fatalf("ids differ: %q vs %#v", got[0].ID, again)
	}
}

// A quote like "I ran" must not carry a distance the person never said, and a
// number must be backed by the unit they used, not another unit.
func TestMetricsMustAppearInTheQuote(t *testing.T) {
	five, three, thirty, thousands, oneHalf := 5.0, 3.0, 30.0, 5000.0, 1.5
	for name, test := range map[string]struct {
		activity ReportedActivity
		want     bool
	}{
		"no metrics":               {ReportedActivity{Quote: "I ran yesterday"}, true},
		"stated km":                {ReportedActivity{Quote: "I ran 5 km yesterday", Distance: &five, DistanceUnit: "km"}, true},
		"stated attached unit":     {ReportedActivity{Quote: "ran 5K on Sunday", Distance: &five, DistanceUnit: "km"}, true},
		"invented distance":        {ReportedActivity{Quote: "I ran yesterday", Distance: &five, DistanceUnit: "km"}, false},
		"other number":             {ReportedActivity{Quote: "I ran 3 km yesterday", Distance: &five, DistanceUnit: "km"}, false},
		"miles said, km claimed":   {ReportedActivity{Quote: "I ran 5 miles", Distance: &five, DistanceUnit: "km"}, false},
		"thousands separator":      {ReportedActivity{Quote: "swam 5,000 m", Distance: &thousands, DistanceUnit: "m"}, true},
		"decimal comma":            {ReportedActivity{Quote: "rode for 1,5 hours", Duration: &oneHalf, DurationUnit: "hour"}, true},
		"minutes":                  {ReportedActivity{Quote: "a 30 minute jog", Duration: &thirty, DurationUnit: "min"}, true},
		"hyphenated distance":      {ReportedActivity{Quote: "a 5-mile run", Distance: &five, DistanceUnit: "mi"}, true},
		"hyphenated duration":      {ReportedActivity{Quote: "a 30-minute ride", Duration: &thirty, DurationUnit: "min"}, true},
		"hyphenated other unit":    {ReportedActivity{Quote: "a 30-day streak", Duration: &thirty, DurationUnit: "min"}, false},
		"date digits are no unit":  {ReportedActivity{Quote: "I ran on 3 days", Duration: &three, DurationUnit: "min"}, false},
		"invented duration":        {ReportedActivity{Quote: "I ran 5 km", Distance: &five, DistanceUnit: "km", Duration: &thirty, DurationUnit: "min"}, false},
		"unknown unit never match": {ReportedActivity{Quote: "I ran 5 km", Distance: &five, DistanceUnit: "x"}, false},
	} {
		if got := metricsStated(test.activity); got != test.want {
			t.Errorf("%s: metricsStated = %v, want %v", name, got, test.want)
		}
	}
}
