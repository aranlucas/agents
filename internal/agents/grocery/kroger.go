package grocery

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/common"
	"github.com/aranlucas/agents/internal/mcpruntime"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/semaphore"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/mcptoolset"
)

// Kroger is the grocery MCP server: live store data plus everything a shopper
// saves. The mobile app reads and writes the same records there.
type Kroger struct {
	client   *http.Client
	endpoint string
}

func NewKroger(client *http.Client, endpoint string) *Kroger {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &Kroger{client: client, endpoint: KrogerEndpoint(endpoint)}
}

// KrogerEndpoint is the shopping MCP URL the toolset calls. It is also the
// resource, and so the token audience, the shared auth issues Kroger tokens
// for: an origin-only URL gets the /mcp path the server serves.
func KrogerEndpoint(endpoint string) string {
	endpoint = strings.TrimRight(endpoint, "/")
	if parsed, err := url.Parse(endpoint); err == nil && (parsed.Path == "" || parsed.Path == "/") {
		parsed.Path = "/mcp"
		endpoint = parsed.String()
	}
	return endpoint
}

func (*Kroger) Name() string { return "kroger_mcp" }

// krogerToken is the shopper's request-scoped MCP token, empty when they have
// not connected.
func krogerToken(state session.ReadonlyState) string {
	if state == nil {
		return ""
	}
	raw, err := state.Get(session.KeyPrefixTemp + "kroger_token")
	token, ok := raw.(string)
	if err != nil || !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

func (k *Kroger) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	if k == nil || ctx == nil {
		return nil, nil
	}
	token := krogerToken(ctx.ReadonlyState())
	if token == "" {
		return nil, nil
	}
	parsed, err := url.Parse(k.endpoint)
	if err != nil || parsed.Host == "" || !secureKrogerEndpoint(parsed) {
		return nil, errors.New("invalid Kroger MCP endpoint")
	}
	client := *k.client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = &bearerTransport{base: base, token: token, origin: parsed}
	inner, err := mcpruntime.Toolset(ctx, "kroger:"+parsed.String()+":"+token, func() (tool.Toolset, error) {
		connection, err := mcptoolset.New(mcptoolset.Config{
			Transport:        &mcp.StreamableClientTransport{Endpoint: parsed.String(), HTTPClient: &client, MaxRetries: 2, DisableStandaloneSSE: true},
			MetadataProvider: mcpruntime.Metadata,
		})
		if err != nil {
			return nil, err
		}
		closer, ok := connection.(io.Closer)
		if !ok {
			return nil, errors.New("grocery MCP toolset does not support cleanup")
		}
		return &runToolset{Toolset: connection, Closer: closer, mu: semaphore.NewWeighted(1)}, nil
	})
	if err != nil {
		return nil, err
	}
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tools, err := inner.Tools(krogerReadonlyContext{ReadonlyContext: ctx, Context: deadline})
	if err != nil {
		return nil, err
	}
	readOnly := agentruntime.IsStateless(ctx)
	offered := make([]tool.Tool, 0, len(tools))
	for _, candidate := range tools {
		if candidate == nil {
			continue
		}
		if writes, known := krogerTools[candidate.Name()]; known && (!writes || !readOnly) {
			offered = append(offered, candidate)
		}
	}
	return offered, nil
}

// runToolset lists the server's tools once for the run and token that own its
// connection. ADK asks for them before every model step, and each listing is a
// network round trip.
type runToolset struct {
	tool.Toolset
	io.Closer
	mu     *semaphore.Weighted
	listed bool
	tools  []tool.Tool
}

// Tools remembers only a successful listing, so a failed one is retried.
func (r *runToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	if err := r.mu.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer r.mu.Release(1)
	if !r.listed {
		tools, err := r.Toolset.Tools(ctx)
		if err != nil {
			return nil, err
		}
		r.tools, r.listed = tools, true
	}
	return slices.Clone(r.tools), nil
}

// krogerTools are the MCP tools the agent may use, and whether each changes
// something. Suggestions get only the reads. Left out on purpose:
// delete_shopping_list, because the agent archives so a removal can be undone;
// manage_household, because joining, inviting and removing people belongs in
// the app; and the meal-plan tools, which overlap set_meal_plan.
var krogerTools = map[string]bool{
	"search_products": false, "search_stores": false, "shop_for_items": false, "get_weekly_deals": false,
	"get_shopping_list": false, "get_recipes": false, "get_households": false, "get_shopping_profile": false,
	"create_shopping_list": true, "update_shopping_list": true, "save_recipe": true,
	"update_inventory": true, "set_preferred_store": true, "record_order": true,
	"add_shopping_list_to_cart": true,
}

type bearerTransport struct {
	base   http.RoundTripper
	token  string
	origin *url.URL
}

func (t *bearerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header = request.Header.Clone()
	if common.SameOrigin(t.origin, clone.URL) {
		clone.Header.Set("Authorization", "Bearer "+t.token)
	} else {
		// net/http removes Authorization on cross-host redirects, but this
		// transport previously reattached it. Strip it for every origin change,
		// including scheme downgrades and alternate ports.
		clone.Header.Del("Authorization")
	}
	response, err := t.base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	response.Body = &boundedBody{Reader: io.LimitReader(response.Body, (8<<20)+1), Closer: response.Body}
	return response, nil
}

type boundedBody struct {
	io.Reader
	io.Closer
}

type krogerReadonlyContext struct {
	agent.ReadonlyContext
	context.Context
}

func (c krogerReadonlyContext) Deadline() (time.Time, bool) { return c.Context.Deadline() }
func (c krogerReadonlyContext) Done() <-chan struct{}       { return c.Context.Done() }
func (c krogerReadonlyContext) Err() error                  { return c.Context.Err() }
func (c krogerReadonlyContext) Value(key any) any           { return c.Context.Value(key) }

func secureKrogerEndpoint(parsed *url.URL) bool {
	if parsed.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(parsed.Hostname())
	return parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || ip != nil && ip.IsLoopback())
}
