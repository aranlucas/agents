package clerk

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

type countingBackend struct {
	results map[string]ConnectionState
	err     error
	lookups []string
}

func (b *countingBackend) OAuthConnections(_ context.Context, userID string) (ConnectionState, error) {
	b.lookups = append(b.lookups, userID)
	return b.results[userID], b.err
}

func connected(token string) ConnectionState {
	return ConnectionState{Kroger: true, KrogerToken: token}
}

func TestCachedBackendReusesEachUsersTokenUntilTTL(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	next := &countingBackend{results: map[string]ConnectionState{"alice": connected("alice-token"), "bob": connected("bob-token")}}
	cache := NewCachedBackend(next, time.Minute, func() time.Time { return now })

	for _, userID := range []string{"alice", "alice", "bob", "alice"} {
		state, err := cache.OAuthConnections(t.Context(), userID)
		if err != nil || state.KrogerToken != userID+"-token" {
			t.Fatalf("%s: state=%#v err=%v", userID, state, err)
		}
	}
	if !slices.Equal(next.lookups, []string{"alice", "bob"}) {
		t.Fatalf("Clerk lookups within the TTL = %v, want one per user", next.lookups)
	}

	now = now.Add(time.Minute)
	if _, err := cache.OAuthConnections(t.Context(), "alice"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(next.lookups, []string{"alice", "bob", "alice"}) {
		t.Fatalf("Clerk lookups after the TTL = %v, want a fresh lookup", next.lookups)
	}
}

func TestCachedBackendRechecksDisconnectedUsersAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	next := &countingBackend{results: map[string]ConnectionState{}}
	cache := NewCachedBackend(next, time.Minute, func() time.Time { return now })

	for range 2 {
		if state, err := cache.OAuthConnections(t.Context(), "carol"); err != nil || state.Kroger {
			t.Fatalf("state=%#v err=%v", state, err)
		}
	}
	// Carol connects Kroger: the next run must see it without waiting out a TTL.
	next.results["carol"] = connected("carol-token")
	if state, err := cache.OAuthConnections(t.Context(), "carol"); err != nil || state.KrogerToken != "carol-token" {
		t.Fatalf("newly connected state=%#v err=%v", state, err)
	}

	next.err = errors.New("Clerk unavailable")
	for range 2 {
		if _, err := cache.OAuthConnections(t.Context(), "dave"); err == nil {
			t.Fatal("Clerk error was hidden")
		}
	}
	if got := len(next.lookups); got != 5 {
		t.Fatalf("Clerk lookups = %d (%v), want every disconnected or failed lookup retried", got, next.lookups)
	}
}

func TestCachedBackendStopsReusingTokenBeforeItExpires(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	state := connected("short-lived")
	state.KrogerExpiresAt = now.Add(40 * time.Second)
	next := &countingBackend{results: map[string]ConnectionState{"erin": state}}
	cache := NewCachedBackend(next, time.Minute, func() time.Time { return now })

	if _, err := cache.OAuthConnections(t.Context(), "erin"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(15 * time.Second) // within the TTL, but under 30s before expiry
	if _, err := cache.OAuthConnections(t.Context(), "erin"); err != nil {
		t.Fatal(err)
	}
	if len(next.lookups) != 2 {
		t.Fatalf("Clerk lookups = %d, want a fresh lookup once the token nears expiry", len(next.lookups))
	}
}
