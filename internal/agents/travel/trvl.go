package travel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/aranlucas/agents/internal/mcpruntime"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"golang.org/x/sync/semaphore"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/auth"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/mcptoolset"
	"google.golang.org/genai"
)

const (
	trvlDiscoveryTimeout = 15 * time.Second
	trvlDiscoveryTTL     = 5 * time.Minute
	// trvlHealthRetry bounds how often the public health route contacts TRVL
	// after a failed discovery.
	trvlHealthRetry = time.Minute

	// trvlClientID is this service's machine client in the shared auth, which
	// limits it to trvlScope. TRVL accepts it as a token subject.
	trvlClientID = "travel-agent"
	trvlScope    = "trvl:read"
)

var (
	// ErrTRVLSecretMissing reports that TRVL_MCP_CLIENT_SECRET is unset. The
	// travel agent keeps its planning tools but has no TRVL search tools.
	ErrTRVLSecretMissing = errors.New("TRVL_MCP_CLIENT_SECRET is not set; TRVL tools are disabled")
	// ErrTRVLUnauthorized reports that the shared auth refused the client
	// secret, or that TRVL answered 401 or 403 to the token it issued.
	ErrTRVLUnauthorized = errors.New("the travel agent's sign-in to TRVL was rejected")
)

type cachedToolset struct {
	inner    tool.Toolset
	closer   io.Closer
	auth     *authObserver
	mu       *semaphore.Weighted
	tools    []tool.Tool
	expires  time.Time
	failure  error
	failedAt time.Time
	closed   bool
}

// TRVLToolset owns a shared travel MCP connection. Close it at process shutdown.
type TRVLToolset interface {
	tool.Toolset
	io.Closer
	// Health reports whether TRVL accepts the gateway's token.
	Health(context.Context) error
}

// TRVLTokens signs in to TRVL as this service: it exchanges the client secret
// for short-lived access tokens and renews them. It returns nil without a secret.
func TRVLTokens(issuer, clientSecret, endpoint string) oauth2.TokenSource {
	if clientSecret == "" {
		return nil
	}
	config := clientcredentials.Config{
		ClientID:       trvlClientID,
		ClientSecret:   clientSecret,
		TokenURL:       issuer + "/oauth2/token",
		Scopes:         []string{trvlScope},
		EndpointParams: url.Values{"resource": {endpoint}},
		AuthStyle:      oauth2.AuthStyleInHeader,
	}
	// The source outlives any one run, so it carries its own deadline.
	client := &http.Client{Timeout: 10 * time.Second}
	return config.TokenSource(context.WithValue(context.Background(), oauth2.HTTPClient, client))
}

// NewTRVL uses ADK-Go's official MCP adapter and the official MCP Go SDK.
// Discovery is deadline-bound and cached; tool calls are bounded by the
// supplied HTTP client's timeout. Without a token source the toolset offers no tools,
// so the travel agent still plans itineraries.
func NewTRVL(endpoint string, tokens oauth2.TokenSource, client *http.Client) TRVLToolset {
	if err := validateTRVLEndpoint(endpoint); err != nil {
		return &invalidTRVLToolset{err: err}
	}
	if tokens == nil {
		return disabledTRVLToolset{}
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	observed := *client
	base := observed.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	observer := &authObserver{base: base}
	observed.Transport = observer
	inner, err := mcptoolset.New(mcptoolset.Config{
		MetadataProvider: mcpruntime.Metadata,
		// ADK's auth.Transport sends the token as a Bearer header on every
		// request and refuses redirects that would carry it to another host.
		Auth: auth.TokenSourceProvider(tokens),
		Transport: &mcp.StreamableClientTransport{
			Endpoint:             endpoint,
			HTTPClient:           &observed,
			MaxRetries:           2,
			DisableStandaloneSSE: true,
		},
	})
	if err != nil {
		return &invalidTRVLToolset{err: err}
	}
	closer, ok := inner.(io.Closer)
	if !ok {
		return &invalidTRVLToolset{err: errors.New("travel MCP toolset does not support cleanup")}
	}
	// The travel agent writes its own itinerary and only needs read-only
	// destination and fare data. Filter before caching, keeping the MCP closer.
	planning := tool.AllowedToolsPredicate([]string{
		"destination_info", "travel_guide", "check_visa", "get_weather",
		"local_events", "nearby_places", "search_restaurants", "explore_destinations", "weekend_getaway",
		"plan_trip", "find_airports", "search_flights", "search_hotels", "search_ground", "search_route", "search_cars",
	})
	return &cachedToolset{inner: tool.FilterToolset(inner, planning), closer: closer, auth: observer, mu: semaphore.NewWeighted(1)}
}

func (c *cachedToolset) Name() string { return "trvl_mcp" }

// Tools returns TRVL's tools. When TRVL rejects the token, the run continues
// without them and Health reports the rejection.
func (c *cachedToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	tools, err := c.discover(ctx, false)
	if errors.Is(err, ErrTRVLUnauthorized) {
		return nil, nil
	}
	return tools, err
}

// Health reuses the discovery cache: a healthy gateway contacts TRVL at most
// once per trvlDiscoveryTTL, and a failing one at most once per trvlHealthRetry.
func (c *cachedToolset) Health(ctx context.Context) error {
	_, err := c.discover(probeContext{Context: ctx}, true)
	return err
}

func (c *cachedToolset) discover(ctx agent.ReadonlyContext, health bool) ([]tool.Tool, error) {
	deadline, cancel := context.WithTimeout(ctx, trvlDiscoveryTimeout)
	defer cancel()
	if err := c.mu.Acquire(deadline, 1); err != nil {
		return nil, err
	}
	defer c.mu.Release(1)
	if c.closed {
		return nil, mcp.ErrConnectionClosed
	}
	started := time.Now()
	if started.Before(c.expires) {
		return slices.Clone(c.tools), nil
	}
	if health && c.failure != nil && started.Sub(c.failedAt) < trvlHealthRetry {
		return nil, c.failure
	}
	tools, err := c.inner.Tools(readonlyDeadlineContext{ReadonlyContext: ctx, Context: deadline})
	if err != nil {
		if c.auth.rejectedSince(started) || signInRefused(err) {
			err = fmt.Errorf("%w: %w", ErrTRVLUnauthorized, err)
		}
		c.failure, c.failedAt = err, time.Now()
		log.Printf("travel: TRVL tool discovery failed: %v", err)
		return nil, err
	}
	c.tools, c.expires, c.failure = tools, time.Now().Add(trvlDiscoveryTTL), nil
	return slices.Clone(c.tools), nil
}

// signInRefused reports that the shared auth rejected the client itself, as
// opposed to being unreachable or failing.
func signInRefused(err error) bool {
	refused, ok := errors.AsType[*oauth2.RetrieveError](err)
	return ok && refused.Response != nil && refused.Response.StatusCode >= 400 && refused.Response.StatusCode < 500 &&
		refused.Response.StatusCode != http.StatusTooManyRequests
}

func (c *cachedToolset) Close() error {
	if err := c.mu.Acquire(context.Background(), 1); err != nil {
		return err
	}
	defer c.mu.Release(1)
	if c.closed {
		return nil
	}
	c.closed = true
	c.tools = nil
	return c.closer.Close()
}

// authObserver records when TRVL last rejected the gateway's credential. It
// runs below ADK's auth transport and keeps only response times and statuses.
type authObserver struct {
	base     http.RoundTripper
	mu       sync.Mutex
	rejected time.Time
}

func (o *authObserver) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := o.base.RoundTrip(request)
	if err == nil && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) {
		o.mu.Lock()
		o.rejected = time.Now()
		o.mu.Unlock()
	}
	return response, err
}

func (o *authObserver) rejectedSince(start time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.rejected.IsZero() && !o.rejected.Before(start)
}

type readonlyDeadlineContext struct {
	agent.ReadonlyContext
	context.Context
}

func (c readonlyDeadlineContext) Deadline() (time.Time, bool) { return c.Context.Deadline() }
func (c readonlyDeadlineContext) Done() <-chan struct{}       { return c.Context.Done() }
func (c readonlyDeadlineContext) Err() error                  { return c.Context.Err() }
func (c readonlyDeadlineContext) Value(key any) any           { return c.Context.Value(key) }

// probeContext lets health checks run discovery outside an agent invocation;
// MCP discovery reads only the embedded context.
type probeContext struct{ context.Context }

func (probeContext) UserContent() *genai.Content          { return nil }
func (probeContext) InvocationID() string                 { return "" }
func (probeContext) AgentName() string                    { return AppName }
func (probeContext) ReadonlyState() session.ReadonlyState { return nil }
func (probeContext) UserID() string                       { return "" }
func (probeContext) AppName() string                      { return AppName }
func (probeContext) SessionID() string                    { return "" }
func (probeContext) Branch() string                       { return "" }

// disabledTRVLToolset stands in when TRVL_MCP_CLIENT_SECRET is unset.
type disabledTRVLToolset struct{}

func (disabledTRVLToolset) Name() string                                     { return "trvl_mcp" }
func (disabledTRVLToolset) Tools(agent.ReadonlyContext) ([]tool.Tool, error) { return nil, nil }
func (disabledTRVLToolset) Health(context.Context) error                     { return ErrTRVLSecretMissing }
func (disabledTRVLToolset) Close() error                                     { return nil }

type invalidTRVLToolset struct{ err error }

func (*invalidTRVLToolset) Close() error { return nil }

func (*invalidTRVLToolset) Name() string { return "trvl_mcp" }
func (i *invalidTRVLToolset) Tools(agent.ReadonlyContext) ([]tool.Tool, error) {
	return nil, i.err
}
func (i *invalidTRVLToolset) Health(context.Context) error { return i.err }

func validateTRVLEndpoint(endpoint string) error {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("invalid TRVL MCP endpoint")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	host := parsed.Hostname()
	if parsed.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback()) {
		return nil
	}
	return errors.New("TRVL MCP endpoint must use HTTPS (HTTP is allowed only on loopback)")
}
