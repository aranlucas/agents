// Package userfacts keeps the short facts a person asks one agent to remember
// and shares them with every other agent that person talks to.
package userfacts

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aranlucas/agents/internal/storage"
)

const (
	// MaxFacts bounds one person's unexpired facts. Saving stops at the limit
	// instead of dropping facts, so every saved fact reaches every agent.
	MaxFacts = 30
	// MaxFactLength bounds one fact in characters.
	MaxFactLength = 200
)

var (
	ErrInvalid  = errors.New("invalid fact")
	ErrExpired  = errors.New("fact has already expired")
	ErrFull     = errors.New("fact limit reached")
	ErrNotFound = errors.New("fact not found")
)

// Fact is one saved fact as agents and the person see it.
type Fact struct {
	ID        int64  `json:"id"`
	Fact      string `json:"fact"`
	SavedBy   string `json:"saved_by"`
	SavedOn   string `json:"saved_on"`
	ExpiresOn string `json:"expires_on,omitempty"`
}

// NewFact is a fact to save. ExpiresOn is the last day it applies, or empty.
// A nonzero ReplacesID rewrites that saved fact.
type NewFact struct {
	Fact       string
	SavedBy    string
	ExpiresOn  string
	ReplacesID int64
}

// Store keeps facts per user. Every statement is scoped to the given user.
type Store struct{ db storage.StatementRunner }

func NewStore(db storage.StatementRunner) *Store { return &Store{db: db} }

const factColumns = "id, fact, saved_by, saved_at, expires_on"

// List returns the user's unexpired facts, oldest first.
func (s *Store) List(ctx context.Context, userID string, now time.Time) ([]Fact, error) {
	if userID == "" {
		return nil, ErrInvalid
	}
	results, err := s.db.Run(ctx, storage.Statement{
		SQL: `SELECT ` + factColumns + ` FROM user_facts
			WHERE user_id = ? AND (expires_on IS NULL OR expires_on >= ?) ORDER BY id LIMIT ?`,
		Params: []any{userID, earliestToday(now), MaxFacts},
	})
	if err != nil {
		return nil, fmt.Errorf("list facts: %w", err)
	}
	return decodeFacts(results[0].Rows)
}

// Save stores a fact. Saving the same text again refreshes it.
func (s *Store) Save(ctx context.Context, userID string, input NewFact, now time.Time) (Fact, error) {
	text := strings.Join(strings.Fields(input.Fact), " ")
	if userID == "" || input.SavedBy == "" || text == "" || utf8.RuneCountInString(text) > MaxFactLength || strings.ContainsFunc(text, unicode.IsControl) {
		return Fact{}, ErrInvalid
	}
	today := earliestToday(now)
	var expiresOn any
	if input.ExpiresOn != "" {
		if _, err := time.Parse(time.DateOnly, input.ExpiresOn); err != nil {
			return Fact{}, ErrInvalid
		}
		if input.ExpiresOn < today {
			return Fact{}, ErrExpired
		}
		expiresOn = input.ExpiresOn
	}
	savedAt := now.UTC().UnixMilli()
	missing := ErrFull
	save := storage.Statement{
		SQL: `INSERT INTO user_facts (user_id, fact, saved_by, saved_at, expires_on)
			SELECT ?, ?, ?, ?, ?
			WHERE (SELECT COUNT(*) FROM user_facts WHERE user_id = ?) < ?
				OR EXISTS (SELECT 1 FROM user_facts WHERE user_id = ? AND fact = ?)
			ON CONFLICT (user_id, fact) DO UPDATE SET
				fact = excluded.fact, saved_by = excluded.saved_by,
				saved_at = excluded.saved_at, expires_on = excluded.expires_on
			RETURNING ` + factColumns,
		Params: []any{userID, text, input.SavedBy, savedAt, expiresOn, userID, MaxFacts, userID, text},
	}
	if input.ReplacesID != 0 {
		missing = ErrNotFound
		save = storage.Statement{
			// OR REPLACE drops this user's other row when it already has the new text.
			SQL: `UPDATE OR REPLACE user_facts SET fact = ?, saved_by = ?, saved_at = ?, expires_on = ?
				WHERE user_id = ? AND id = ? RETURNING ` + factColumns,
			Params: []any{text, input.SavedBy, savedAt, expiresOn, userID, input.ReplacesID},
		}
	}
	results, err := s.db.Run(
		ctx,
		// Expired facts, anyone's, have no further use.
		storage.Statement{SQL: `DELETE FROM user_facts WHERE expires_on < ?`, Params: []any{today}},
		save,
	)
	if err != nil {
		return Fact{}, fmt.Errorf("save fact: %w", err)
	}
	facts, err := decodeFacts(results[1].Rows)
	if err != nil {
		return Fact{}, err
	}
	if len(facts) != 1 {
		return Fact{}, missing
	}
	return facts[0], nil
}

// Forget permanently deletes the user's facts with these IDs and returns them.
// IDs the user does not have are ignored.
func (s *Store) Forget(ctx context.Context, userID string, ids []int64) ([]Fact, error) {
	if userID == "" || len(ids) == 0 || len(ids) > MaxFacts {
		return nil, ErrInvalid
	}
	params := []any{userID}
	for _, id := range ids {
		params = append(params, id)
	}
	results, err := s.db.Run(ctx, storage.Statement{
		SQL: `DELETE FROM user_facts WHERE user_id = ? AND id IN (?` + strings.Repeat(", ?", len(ids)-1) + `)
			RETURNING ` + factColumns,
		Params: params,
	})
	if err != nil {
		return nil, fmt.Errorf("forget facts: %w", err)
	}
	return decodeFacts(results[0].Rows)
}

// earliestToday is the current date in the last time zone to reach it
// (UTC-12). The gateway does not know the person's zone, so a fact's last day
// has to end everywhere before the fact stops applying.
func earliestToday(now time.Time) string {
	return now.UTC().Add(-12 * time.Hour).Format(time.DateOnly)
}

func decodeFacts(rows []jsontext.Value) ([]Fact, error) {
	facts := make([]Fact, 0, len(rows))
	for _, raw := range rows {
		var row struct {
			ID        int64   `json:"id"`
			Fact      string  `json:"fact"`
			SavedBy   string  `json:"saved_by"`
			SavedAt   int64   `json:"saved_at"`
			ExpiresOn *string `json:"expires_on"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, errors.New("decode saved fact")
		}
		fact := Fact{ID: row.ID, Fact: row.Fact, SavedBy: row.SavedBy, SavedOn: time.UnixMilli(row.SavedAt).UTC().Format(time.DateOnly)}
		if row.ExpiresOn != nil {
			fact.ExpiresOn = *row.ExpiresOn
		}
		facts = append(facts, fact)
	}
	return facts, nil
}
