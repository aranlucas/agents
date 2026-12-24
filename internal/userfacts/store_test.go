package userfacts

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/storage"
)

var noon = time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewStore(db)
}

func save(t *testing.T, store *Store, user string, fact NewFact) Fact {
	t.Helper()
	fact.SavedBy = "wellness"
	saved, err := store.Save(t.Context(), user, fact, noon)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func factTexts(t *testing.T, store *Store, user string, now time.Time) string {
	t.Helper()
	facts, err := store.List(t.Context(), user, now)
	if err != nil {
		t.Fatal(err)
	}
	texts := make([]string, 0, len(facts))
	for _, fact := range facts {
		texts = append(texts, fact.Fact)
	}
	return strings.Join(texts, "|")
}

func TestFactAppliesThroughItsLastDayEverywhere(t *testing.T) {
	store := newTestStore(t)
	save(t, store, "alice", NewFact{Fact: "Away 3-9 March", ExpiresOn: "2027-03-09"})
	save(t, store, "alice", NewFact{Fact: "Vegetarian"})

	// 9 March ends at UTC-12 when it is noon on 10 March in UTC.
	lastMoment := time.Date(2027, 3, 10, 11, 59, 0, 0, time.UTC)
	if got := factTexts(t, store, "alice", lastMoment); got != "Away 3-9 March|Vegetarian" {
		t.Errorf("facts on the last day = %q", got)
	}
	if got := factTexts(t, store, "alice", lastMoment.Add(time.Minute)); got != "Vegetarian" {
		t.Errorf("facts after the last day = %q", got)
	}
}

func TestUsersCannotReadChangeOrForgetEachOthersFacts(t *testing.T) {
	store := newTestStore(t)
	fact := save(t, store, "alice", NewFact{Fact: "Allergic to shellfish"})

	if got := factTexts(t, store, "bob", noon); got != "" {
		t.Errorf("bob reads %q", got)
	}
	if forgotten, err := store.Forget(t.Context(), "bob", []int64{fact.ID}); err != nil || len(forgotten) != 0 {
		t.Errorf("bob forgot %v, %v", forgotten, err)
	}
	if _, err := store.Save(t.Context(), "bob", NewFact{Fact: "No allergies", SavedBy: "travel", ReplacesID: fact.ID}, noon); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob replacing alice's fact = %v", err)
	}
	// The same text is a separate fact for each person.
	save(t, store, "bob", NewFact{Fact: "Allergic to shellfish"})
	if got := factTexts(t, store, "alice", noon); got != "Allergic to shellfish" {
		t.Errorf("alice's facts = %q", got)
	}
}

func TestSavingAgainRefreshesAndReplacingLeavesNoDuplicate(t *testing.T) {
	store := newTestStore(t)
	first := save(t, store, "alice", NewFact{Fact: "Four people at home", ExpiresOn: "2027-03-05"})
	again := save(t, store, "alice", NewFact{Fact: "  four people\nat home "})
	if again.ID != first.ID || again.Fact != "four people at home" || again.ExpiresOn != "" {
		t.Errorf("saved again = %+v, first = %+v", again, first)
	}

	save(t, store, "alice", NewFact{Fact: "Five people at home"})
	replaced := save(t, store, "alice", NewFact{Fact: "Five people at home", ReplacesID: first.ID})
	if got := factTexts(t, store, "alice", noon); replaced.ID != first.ID || got != "Five people at home" {
		t.Errorf("after replacing: %+v, all = %q", replaced, got)
	}
}

func TestSaveRejectsUnusableFactsAndStopsAtTheLimit(t *testing.T) {
	store := newTestStore(t)
	for name, testCase := range map[string]struct {
		fact NewFact
		want error
	}{
		"empty":            {NewFact{Fact: " \n "}, ErrInvalid},
		"too long":         {NewFact{Fact: strings.Repeat("é", MaxFactLength+1)}, ErrInvalid},
		"control bytes":    {NewFact{Fact: "Vegan\x00"}, ErrInvalid},
		"not a date":       {NewFact{Fact: "Away", ExpiresOn: "Thursday"}, ErrInvalid},
		"already over":     {NewFact{Fact: "Away", ExpiresOn: "2027-02-27"}, ErrExpired},
		"unknown replaced": {NewFact{Fact: "Vegan", ReplacesID: 99}, ErrNotFound},
	} {
		testCase.fact.SavedBy = "travel"
		if _, err := store.Save(t.Context(), "alice", testCase.fact, noon); !errors.Is(err, testCase.want) {
			t.Errorf("%s: error = %v, want %v", name, err, testCase.want)
		}
	}

	temporary := NewFact{Fact: "Away this week", ExpiresOn: "2027-03-02"}
	save(t, store, "alice", temporary)
	for i := range MaxFacts - 1 {
		save(t, store, "alice", NewFact{Fact: "Fact " + strconv.Itoa(i)})
	}
	extra := NewFact{Fact: "One more", SavedBy: "travel"}
	if _, err := store.Save(t.Context(), "alice", extra, noon); !errors.Is(err, ErrFull) {
		t.Fatalf("save past the limit = %v", err)
	}
	save(t, store, "alice", temporary)
	save(t, store, "bob", NewFact{Fact: "One more"})
	// An expired fact stops counting.
	if _, err := store.Save(t.Context(), "alice", extra, noon.AddDate(0, 0, 7)); err != nil {
		t.Fatalf("save after one expired = %v", err)
	}
}
