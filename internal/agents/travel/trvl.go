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
	"strings"
	"sync"
	"time"

	"github.com/aranlucas/agents/internal/mcpruntime"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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
)

var (
	// ErrTRVLTokenMissing reports that TRVL_MCP_TOKEN is unset. The travel
	// agent keeps its planning tools but has no TRVL search tools.
	ErrTRVLTokenMissing = errors.New("TRVL_MCP_TOKEN is not set; TRVL tools are disabled")
	// ErrTRVLUnauthorized reports that TRVL answered 401 or 403 to the
	// configured token.
	ErrTRVLUnauthorized = errors.New("TRVL rejected TRVL_MCP_TOKEN")
)

// closableToolset is the MCP toolset ADK returns: discovery plus cleanup.
type closableToolset interface {
	tool.Toolset
	io.Closer
}

type cachedToolset struct {
	inner    closableToolset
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

// NewTRVL uses ADK-Go's official MCP adapter and the official MCP Go SDK.
// Discovery is deadline-bound and cached; tool calls are bounded by the
// supplied HTTP client's timeout. Without a token the toolset offers no tools,
// so the travel agent still plans itineraries.
func NewTRVL(endpoint, token string, client *http.Client) TRVLToolset {
	if err := validateTRVLEndpoint(endpoint); err != nil {
		return &invalidTRVLToolset{err: err}
	}
	token = strings.TrimSpace(token)
	if token == "" {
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
		Auth: auth.StaticToken(token),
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
	owned, ok := inner.(closableToolset)
	if !ok {
		return &invalidTRVLToolset{err: errors.New("travel MCP toolset does not support cleanup")}
	}
	return &cachedToolset{inner: owned, auth: observer, mu: semaphore.NewWeighted(1)}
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
	if len(c.tools) > 0 && started.Before(c.expires) {
		return slices.Clone(c.tools), nil
	}
	if health && c.failure != nil && started.Sub(c.failedAt) < trvlHealthRetry {
		return nil, c.failure
	}
	tools, err := c.inner.Tools(readonlyDeadlineContext{ReadonlyContext: ctx, Context: deadline})
	if err != nil {
		if c.auth.rejectedSince(started) {
			err = fmt.Errorf("%w: %w", ErrTRVLUnauthorized, err)
		}
		c.failure, c.failedAt = err, time.Now()
		log.Printf("travel: TRVL tool discovery failed: %v", err)
		return nil, err
	}
	c.tools, c.expires, c.failure = tools, time.Now().Add(trvlDiscoveryTTL), nil
	return slices.Clone(c.tools), nil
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
	return c.inner.Close()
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

// disabledTRVLToolset stands in when TRVL_MCP_TOKEN is unset.
type disabledTRVLToolset struct{}

func (disabledTRVLToolset) Name() string                                     { return "trvl_mcp" }
func (disabledTRVLToolset) Tools(agent.ReadonlyContext) ([]tool.Tool, error) { return nil, nil }
func (disabledTRVLToolset) Health(context.Context) error                     { return ErrTRVLTokenMissing }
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
