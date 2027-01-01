package travel

import (
	"regexp"
	"strings"
	"testing"
)

func TestWriteItineraryStreamsBodyAndFlightsState(t *testing.T) {
	state := Defaults()
	result, err := writeItinerary(&state, WriteItineraryArgs{
		Summary: "weekend",
		Body:    "## Day 1: Arrival\n\n- 09:00 — Coffee",
		Flights: "UA 1",
	})
	if err != nil || !result.OK || state.Itinerary == "" || state.Flights != "UA 1" || state.Status != StatusDrafting {
		t.Fatalf("result/state/error = %#v / %#v / %v", result, state, err)
	}
}

func TestWriteItineraryRejectsRendererBreakingFormatTransactionally(t *testing.T) {
	state := Defaults()
	before := state
	result, err := writeItinerary(&state, WriteItineraryArgs{Body: "Day 1\n- breakfast"})
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "invalid_itinerary" {
		t.Fatalf("result/error = %#v / %v", result, err)
	}
	if state.Itinerary != before.Itinerary {
		t.Fatalf("failed write mutated state: %#v", state)
	}
}

func TestWriteItineraryAllowsSupportingProseButRejectsUntimedBullets(t *testing.T) {
	state := Defaults()
	valid, err := writeItinerary(&state, WriteItineraryArgs{
		Body: "## Day 1: Arrival\n\n- 09:00 — Coffee\n\nPlanning notes: Reserve ahead for the holiday.",
	})
	if err != nil || !valid.OK {
		t.Fatalf("supporting prose result/error = %#v / %v", valid, err)
	}

	before := state.Itinerary
	invalid, err := writeItinerary(&state, WriteItineraryArgs{
		Body: "## Day 1: Arrival\n\n- 09:00 — Coffee\n- Reserve ahead",
	})
	if err != nil || invalid.OK || invalid.Error == nil || invalid.Error.Code != "invalid_itinerary" {
		t.Fatalf("untimed bullet result/error = %#v / %v", invalid, err)
	}
	if state.Itinerary != before {
		t.Fatalf("failed write mutated itinerary: %q", state.Itinerary)
	}
}

func TestAddDayReplacesExistingDayInsteadOfDuplicatingIt(t *testing.T) {
	state := Defaults()
	_, _ = writeItinerary(&state, WriteItineraryArgs{Body: "## Day 1: Old\n\n- 09:00 — Coffee\n\n## Day 2: Harbor\n\n- 10:00 — Ferry"})
	result, err := addDay(&state, AddDayArgs{DayNumber: 1, Theme: "New", Plan: "- 08:30 — Breakfast"})
	if err != nil || !result.OK || strings.Count(state.Itinerary, "## Day 1:") != 1 || !strings.Contains(state.Itinerary, "## Day 1: New") || !strings.Contains(state.Itinerary, "## Day 2: Harbor") {
		t.Fatalf("result/itinerary/error = %#v / %q / %v", result, state.Itinerary, err)
	}
}

func TestAddDayRejectsPlanWithAnotherDayHeadingTransactionally(t *testing.T) {
	state := Defaults()
	_, _ = writeItinerary(&state, WriteItineraryArgs{Body: "## Day 1: Old town\n\n- 09:00 — Coffee\n\n## Day 3: Beach\n\n- 10:00 — Swim"})
	before := state.Itinerary
	result, err := addDay(&state, AddDayArgs{DayNumber: 2, Theme: "Museum", Plan: "- 10:00 — Art\n## Day 3: Again\n- 11:00 — Lunch"})
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "invalid_day" || state.Itinerary != before {
		t.Fatalf("result/itinerary/error = %#v / %q / %v", result, state.Itinerary, err)
	}
	// The saved itinerary must stay editable.
	if later, err := addDay(&state, AddDayArgs{DayNumber: 4, Theme: "Home", Plan: "- 08:00 — Train"}); err != nil || !later.OK {
		t.Fatalf("later day result/error = %#v / %v", later, err)
	}
}

func TestAddDayRejectsHeadingHiddenInTheme(t *testing.T) {
	state := Defaults()
	_, _ = writeItinerary(&state, WriteItineraryArgs{Body: "## Day 1: Old town\n\n- 09:00 — Coffee\n\n## Day 3: Beach\n\n- 10:00 — Swim"})
	before := state.Itinerary
	result, err := addDay(&state, AddDayArgs{DayNumber: 2, Theme: "Museum\n## Day 3: Again", Plan: "- 10:00 — Art"})
	if err != nil || result.OK || state.Itinerary != before {
		t.Fatalf("result/itinerary/error = %#v / %q / %v", result, state.Itinerary, err)
	}
}

// Every {placeholder} in the prompt is filled from session state, so each one
// needs a key in the defaults; a missing key would fail the run or show a blank.
func TestInstructionPlaceholdersAreAllStateDefaults(t *testing.T) {
	defaults := StateDefaults()
	placeholders := regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(Instruction, -1)
	if len(placeholders) == 0 {
		t.Fatal("instruction has no state placeholders")
	}
	for _, match := range placeholders {
		if _, ok := defaults[match[1]]; !ok {
			t.Errorf("instruction placeholder {%s} has no state default", match[1])
		}
	}
}

func TestAddDayKeepsDaysInOrder(t *testing.T) {
	state := Defaults()
	_, _ = writeItinerary(&state, WriteItineraryArgs{Body: "## Day 2: Old town\n\n- 09:00 — Coffee\n\n## Day 4: Beach\n\n- 10:00 — Swim"})
	for _, day := range []int{3, 1, 5} {
		if result, err := addDay(&state, AddDayArgs{DayNumber: day, Theme: "Added", Plan: "- 10:00 — Art"}); err != nil || !result.OK {
			t.Fatalf("day %d result/error = %#v / %v", day, result, err)
		}
	}
	want := "## Day 1: Added\n\n- 10:00 — Art\n\n" +
		"## Day 2: Old town\n\n- 09:00 — Coffee\n\n" +
		"## Day 3: Added\n\n- 10:00 — Art\n\n" +
		"## Day 4: Beach\n\n- 10:00 — Swim\n\n" +
		"## Day 5: Added\n\n- 10:00 — Art"
	if state.Itinerary != want {
		t.Fatalf("itinerary = %q, want %q", state.Itinerary, want)
	}
}
