package grocery

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/agentruntime"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// groceryServer is a fake of the grocery MCP server over the real protocol. It
// offers every tool the server has, keeps one list, one recipe and a pantry,
// and refuses stale edits the way the server does.
type groceryServer struct {
	url         string
	client      *http.Client
	calls       []string
	list        map[string]any
	recipe      map[string]any
	pantry      []any
	profileDown bool
	// listings counts tools/list requests; the first failListings are refused.
	listings     atomic.Int32
	failListings int32
}

func newGroceryServer(t *testing.T) *groceryServer {
	t.Helper()
	fake := &groceryServer{
		list:   map[string]any{"listId": "list_1", "name": "Weekly", "version": 3.0, "status": "active", "items": []any{map[string]any{"id": "item_1", "productName": "Milk", "quantity": 1.0}}},
		recipe: map[string]any{"id": "recipe_1", "title": "Pasta", "version": 2.0, "steps": []any{"Boil"}},
		pantry: []any{map[string]any{"name": "Eggs", "quantity": 2.0, "expiresAt": "2027-01-02"}},
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "grocery", Version: "1"}, nil)
	for _, name := range []string{
		"add_shopping_list_to_cart", "check_shopping_list", "create_meal_plan", "create_shopping_list", "delete_shopping_list",
		"get_households", "get_meal_plan", "get_recipes", "get_shopping_list", "get_shopping_profile", "get_weekly_deals",
		"manage_household", "prepare_meal_plan", "record_order", "save_recipe", "search_products", "search_stores",
		"set_preferred_store", "shop_for_items", "update_inventory", "update_meal_plan", "update_shopping_list",
	} {
		server.AddTool(&mcp.Tool{Name: name, Description: name, InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			if err := json.Unmarshal(request.Params.Arguments, &args); err != nil {
				return nil, err
			}
			fake.calls = append(fake.calls, name)
			output, err := fake.handle(name, args)
			if err != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}, StructuredContent: output}, nil
		})
	}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "tools/list" && fake.listings.Add(1) <= fake.failListings {
				return nil, errors.New("tool listing unavailable")
			}
			return next(ctx, method, request)
		}
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true}))
	t.Cleanup(httpServer.Close)
	fake.url, fake.client = httpServer.URL, httpServer.Client()
	return fake
}

func (f *groceryServer) handle(name string, args map[string]any) (any, error) {
	edit := func(record map[string]any, fields ...string) (map[string]any, error) {
		if expected, ok := args["expectedVersion"].(float64); ok && expected != record["version"] {
			return nil, fmt.Errorf("changed after version %v; nothing was saved", expected)
		}
		for _, field := range fields {
			if value, ok := args[field]; ok {
				record[field] = value
			}
		}
		record["version"] = record["version"].(float64) + 1
		return record, nil
	}
	switch name {
	case "get_shopping_list":
		return f.list, nil
	case "update_shopping_list":
		return edit(f.list, "name", "status")
	case "get_recipes":
		return map[string]any{"recipe": f.recipe}, nil
	case "save_recipe":
		return edit(f.recipe, "title", "steps")
	case "update_inventory":
		f.pantry = append(f.pantry, map[string]any{"name": "Rice", "quantity": 1.5})
		return map[string]any{"items": []any{}}, nil
	case "get_shopping_profile":
		if f.profileDown {
			return nil, errors.New("storage unavailable")
		}
		return map[string]any{
			"preferredStore":      map[string]any{"locationId": "70500847", "locationName": "QFC", "address": "1 Main", "chain": "QFC", "setAt": "2026-12-01T00:00:00Z"},
			"pantry":              f.pantry,
			"equipment":           []any{map[string]any{"name": "Oven"}},
			"frequentlyPurchased": []any{map[string]any{"name": "milk", "count": 4}},
		}, nil
	}
	return map[string]any{}, nil
}

// turn is one run of the chat agent against a scripted model.
type turn struct {
	server    *groceryServer
	connected bool
	stateless bool
	state     map[string]any
	calls     []*genai.FunctionCall
}

type turnResult struct {
	request   *model.LLMRequest
	responses []map[string]any
	state     GroceryState
	stored    map[string]any
}

func (r turnResult) tools() []string {
	var names []string
	for _, configured := range r.request.Config.Tools {
		for _, declaration := range configured.FunctionDeclarations {
			names = append(names, declaration.Name)
		}
	}
	slices.Sort(names)
	return names
}

func (r turnResult) instruction() string {
	var text strings.Builder
	for _, part := range r.request.Config.SystemInstruction.Parts {
		text.WriteString(part.Text)
	}
	return text.String()
}

func (input turn) run(t *testing.T) turnResult {
	t.Helper()
	scripted := &scriptedModel{calls: input.calls}
	built, err := New(scripted, NewKroger(input.server.client, input.server.url), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := StateDefaults()
	maps.Copy(state, input.state)
	sessions := session.InMemoryService()
	if _, err := sessions.Create(t.Context(), &session.CreateRequest{AppName: AppName, UserID: "user_1", SessionID: "thread_1", State: state}); err != nil {
		t.Fatal(err)
	}
	run, err := runner.New(runner.Config{AppName: AppName, Agent: built, SessionService: sessions})
	if err != nil {
		t.Fatal(err)
	}
	ctx := scopedMCPContext(t)
	if input.stateless {
		ctx = agentruntime.WithStateless(ctx)
	}
	delta := map[string]any{"kroger_connected": input.connected}
	if input.connected {
		delta[session.KeyPrefixTemp+"kroger_token"] = "token"
	}
	var result turnResult
	for event, runErr := range run.Run(ctx, "user_1", "thread_1", genai.NewContentFromText("go", genai.RoleUser), agent.RunConfig{}, runner.WithStateDelta(delta)) {
		if runErr != nil {
			t.Fatal(runErr)
		}
		if event == nil || event.Content == nil {
			continue
		}
		for _, part := range event.Content.Parts {
			if part.FunctionResponse != nil {
				result.responses = append(result.responses, jsonMap(t, part.FunctionResponse.Response))
			}
		}
	}
	stored, err := sessions.Get(t.Context(), &session.GetRequest{AppName: AppName, UserID: "user_1", SessionID: "thread_1"})
	if err != nil {
		t.Fatal(err)
	}
	result.request, result.state = scripted.request, readState(stored.Session.State())
	result.stored = maps.Collect(stored.Session.State().All())
	return result
}

func jsonMap(t *testing.T, value any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// scriptedModel makes one tool call per step, then answers.
type scriptedModel struct {
	calls   []*genai.FunctionCall
	request *model.LLMRequest
	step    int
}

func (*scriptedModel) Name() string                     { return "scripted" }
func (*scriptedModel) Capabilities() model.Capabilities { return model.Capabilities{} }
func (m *scriptedModel) GenerateContent(_ context.Context, request *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	m.request = request
	content := genai.NewContentFromText("done", genai.RoleModel)
	if m.step < len(m.calls) {
		content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: m.calls[m.step]}}}
	}
	m.step++
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: content, TurnComplete: true}, nil)
	}
}

func toolCall(name string, args map[string]any) []*genai.FunctionCall {
	return []*genai.FunctionCall{{ID: "call-1", Name: name, Args: args}}
}

// Each listing is a network round trip the shopper waits for, and ADK asks for
// the tools again before every model step.
func TestGroceryToolsAreListedOncePerRun(t *testing.T) {
	server := newGroceryServer(t)
	calls := slices.Concat(toolCall("get_weekly_deals", nil), toolCall("get_shopping_list", nil), toolCall("update_inventory", nil))
	for run := int32(1); run <= 2; run++ {
		result := turn{server: server, connected: true, calls: calls}.run(t)
		if len(result.responses) != len(calls) || !slices.Contains(result.tools(), "get_weekly_deals") {
			t.Fatalf("run %d: responses = %v, last step's tools = %v", run, result.responses, result.tools())
		}
		// A later run lists again, so it sees the server's current tools.
		if got := server.listings.Load(); got != run {
			t.Fatalf("tools/list requests after run %d = %d, want one per run", run, got)
		}
	}
}

// The profile load lists the tools first and tolerates failure. Remembering
// that failure would leave the rest of the run without grocery tools.
func TestFailedGroceryToolListingIsRetried(t *testing.T) {
	server := newGroceryServer(t)
	server.failListings = 1
	result := turn{server: server, connected: true, calls: toolCall("get_weekly_deals", nil)}.run(t)
	if !slices.Contains(result.tools(), "get_weekly_deals") || !slices.Equal(server.calls, []string{"get_weekly_deals"}) {
		t.Fatalf("tools = %v, server calls = %v", result.tools(), server.calls)
	}
	if got := server.listings.Load(); got != 2 {
		t.Errorf("tools/list requests = %d, want the failure and one retry", got)
	}
}

func TestSavedDataToolsFollowTheConnection(t *testing.T) {
	drafts := []string{"get_current_date", "mark_list_ready", "set_meal_plan", "set_product_matches", "set_recipe", "set_shopping_list", "set_weekly_deals", "update_cart"}
	reads := []string{"get_households", "get_recipes", "get_shopping_list", "get_shopping_profile", "get_weekly_deals", "search_products", "search_stores", "shop_for_items"}
	writes := []string{"add_shopping_list_to_cart", "create_shopping_list", "record_order", "save_recipe", "set_preferred_store", "update_inventory", "update_shopping_list"}
	for name, testCase := range map[string]struct {
		connected, stateless bool
		want                 []string
	}{
		"connected":     {connected: true, want: slices.Concat(drafts, reads, writes)},
		"not connected": {want: drafts},
		// A suggestion runs by itself, so it must not change saved data or the cart.
		"suggestion": {connected: true, stateless: true, want: slices.Concat(drafts, reads)},
	} {
		t.Run(name, func(t *testing.T) {
			result := turn{server: newGroceryServer(t), connected: testCase.connected, stateless: testCase.stateless}.run(t)
			slices.Sort(testCase.want)
			if got := result.tools(); !slices.Equal(got, testCase.want) {
				t.Errorf("tools = %v\nwant    %v", got, testCase.want)
			}
		})
	}
}

func TestStaleEditIsNotSavedAndReturnsTheCurrentRecord(t *testing.T) {
	for name, testCase := range map[string]struct {
		args   map[string]any
		record func(*groceryServer) map[string]any
		field  string
	}{
		"update_shopping_list": {map[string]any{"listId": "list_1", "expectedVersion": 2, "name": "Mine"}, func(f *groceryServer) map[string]any { return f.list }, "name"},
		"save_recipe":          {map[string]any{"recipeId": "recipe_1", "expectedVersion": 1, "title": "Mine"}, func(f *groceryServer) map[string]any { return f.recipe }, "title"},
	} {
		t.Run(name, func(t *testing.T) {
			server := newGroceryServer(t)
			testCase.record(server)[testCase.field] = "Changed by someone else"
			result := turn{server: server, connected: true, calls: toolCall(name, testCase.args)}.run(t)
			if got := testCase.record(server)[testCase.field]; got != "Changed by someone else" {
				t.Errorf("saved %s = %v", testCase.field, got)
			}
			response, err := json.Marshal(result.responses[0])
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"nothing was saved", "Changed by someone else", `"current"`} {
				if !strings.Contains(string(response), want) {
					t.Errorf("model is not told %q: %s", want, response)
				}
			}
		})
	}
}

func TestListEditThatCouldOverwriteNeedsTheVersionRead(t *testing.T) {
	for name, testCase := range map[string]struct {
		args  map[string]any
		sends bool
	}{
		"rename":        {map[string]any{"name": "New"}, false},
		"archive":       {map[string]any{"status": "archived"}, false},
		"change item":   {map[string]any{"change": []any{map[string]any{"itemId": "item_1", "quantity": 2}}}, false},
		"remove item":   {map[string]any{"remove": []any{"item_1"}}, false},
		"make personal": {map[string]any{"householdId": nil}, false},
		"with version":  {map[string]any{"name": "New", "expectedVersion": 3}, true},
		// Adding cannot replace anyone's work.
		"add only": {map[string]any{"add": []any{map[string]any{"productName": "Eggs"}}, "name": nil}, true},
	} {
		t.Run(name, func(t *testing.T) {
			server := newGroceryServer(t)
			testCase.args["listId"] = "list_1"
			result := turn{server: server, connected: true, calls: toolCall("update_shopping_list", testCase.args)}.run(t)
			if sent := slices.Contains(server.calls, "update_shopping_list"); sent != testCase.sends {
				t.Errorf("edit sent = %v, want %v: %v", sent, testCase.sends, result.responses)
			}
			if _, failed := result.responses[0]["error"]; failed == testCase.sends {
				t.Errorf("response = %v", result.responses[0])
			}
		})
	}
}

func TestProfileStateMirrorsTheGroceryAccount(t *testing.T) {
	stale := map[string]any{"shopping_profile": map[string]any{"pantry": []any{map[string]any{"name": "From the gateway", "quantity": 1, "added_at": 5}}}}
	pantry := func(state GroceryState) string {
		var names []string
		for _, item := range state.ShoppingProfile.Pantry {
			names = append(names, item.Name)
		}
		return strings.Join(names, ",")
	}

	server := newGroceryServer(t)
	loaded := turn{server: server, connected: true, state: stale}.run(t)
	if got := pantry(loaded.state); got != "Eggs" || !strings.Contains(loaded.instruction(), "Eggs") {
		t.Errorf("pantry before the model runs = %q", got)
	}
	expires := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC).Unix()
	profile := loaded.state.ShoppingProfile
	if at := profile.Pantry[0].ExpiresAt; at == nil || *at != expires || profile.PreferredStore == nil || profile.PreferredStore.LocationID != "70500847" || len(profile.Equipment) != 1 {
		t.Errorf("profile = %#v", profile)
	}
	// The app drops a pantry item without a numeric added_at.
	if item := jsonMap(t, profile)["pantry"].([]any)[0].(map[string]any); item["added_at"] != 0.0 {
		t.Errorf("pantry item for the app = %v", item)
	}

	changed := turn{server: server, connected: true, calls: toolCall("update_inventory", map[string]any{"pantry": map[string]any{}})}.run(t)
	if got := pantry(changed.state); got != "Eggs,Rice" {
		t.Errorf("pantry after update_inventory = %q", got)
	}

	server.profileDown = true
	if got := pantry(turn{server: server, connected: true, state: stale}.run(t).state); got != "From the gateway" {
		t.Errorf("pantry when the server cannot be read = %q, want the last known one", got)
	}
	if got := pantry(turn{server: server, state: stale}.run(t).state); got != "" {
		t.Errorf("pantry without a connection = %q", got)
	}
}

func TestModelSeesDraftsExactlyAsReviewed(t *testing.T) {
	result := turn{server: newGroceryServer(t), connected: true, state: map[string]any{
		"list_title": "Weekend", "shopping_list": []string{"2x milk", "eggs"},
		"product_matches": []ProductMatch{{Query: "eggs", Name: "Large Eggs", UPC: "0001111060933", Price: 3.49}},
		"recipe":          RecipeDraft{Title: "Soup", Steps: []string{"Chop, then rinse", "Simmer"}, Ingredients: []RecipeDraftIngredient{{Name: "Leek"}}},
	}}.run(t)
	for _, want := range []string{`"Weekend"`, `["2x milk","eggs"]`, `"0001111060933"`, `["Chop, then rinse","Simmer"]`} {
		if !strings.Contains(result.instruction(), want) {
			t.Errorf("instruction is missing %s", want)
		}
	}
}
