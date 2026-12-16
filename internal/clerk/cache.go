package clerk

import (
	"context"
	"sync"
	"time"
)

// tokenExpiryMargin stops a cached token from being reused just before Clerk
// says it expires.
const tokenExpiryMargin = 30 * time.Second

// CachedBackend briefly remembers each user's resolved Kroger token, so the run
// and suggestion requests of one conversation share a Clerk lookup. Results
// without a token and errors are not cached: a user who connects Kroger is
// recognized on the next run, and a Clerk outage is retried.
type CachedBackend struct {
	next    Backend
	ttl     time.Duration
	now     func() time.Time
	mu      sync.Mutex
	entries map[string]cachedConnection
}

type cachedConnection struct {
	state   ConnectionState
	expires time.Time
}

// NewCachedBackend caches next's connected results for at most ttl per user,
// and never past the token's reported expiry.
func NewCachedBackend(next Backend, ttl time.Duration, now func() time.Time) *CachedBackend {
	if now == nil {
		now = time.Now
	}
	return &CachedBackend{next: next, ttl: ttl, now: now, entries: make(map[string]cachedConnection)}
}

func (c *CachedBackend) OAuthConnections(ctx context.Context, clerkUserID string) (ConnectionState, error) {
	now := c.now()
	c.mu.Lock()
	entry, ok := c.entries[clerkUserID]
	c.mu.Unlock()
	if ok && now.Before(entry.expires) {
		return entry.state, nil
	}

	state, err := c.next.OAuthConnections(ctx, clerkUserID)

	c.mu.Lock()
	defer c.mu.Unlock()
	for userID, cached := range c.entries {
		if !now.Before(cached.expires) {
			delete(c.entries, userID)
		}
	}
	if err != nil || state.KrogerToken == "" {
		return state, err
	}
	expires := now.Add(c.ttl)
	if !state.KrogerExpiresAt.IsZero() {
		if tokenLimit := state.KrogerExpiresAt.Add(-tokenExpiryMargin); tokenLimit.Before(expires) {
			expires = tokenLimit
		}
	}
	if now.Before(expires) {
		c.entries[clerkUserID] = cachedConnection{state: state, expires: expires}
	}
	return state, nil
}
