package grocery

import (
	json "encoding/json/v2"
	"errors"

	"github.com/aranlucas/agents/internal/bravesearch"
	"github.com/aranlucas/agents/internal/common"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

type LoadPageArgs struct {
	URL string `json:"url"`
}
type LoadPageResult struct {
	Page common.WebPage `json:"page"`
}

func New(m model.LLM, kroger *Kroger, search *bravesearch.Client, loader *common.WebLoader, toolsets ...tool.Toolset) (agent.Agent, error) {
	return newAgent(m, kroger, search, loader, llmagent.ModeChat, toolsets...)
}

func NewTask(m model.LLM, kroger *Kroger, search *bravesearch.Client, loader *common.WebLoader, toolsets ...tool.Toolset) (agent.Agent, error) {
	return newAgent(m, kroger, search, loader, llmagent.ModeTask, toolsets...)
}

func newAgent(m model.LLM, kroger *Kroger, search *bravesearch.Client, loader *common.WebLoader, mode llmagent.Mode, toolsets ...tool.Toolset) (agent.Agent, error) {
	tools, err := groceryTools(search, loader)
	if err != nil {
		return nil, err
	}
	config := llmagent.Config{
		Name: AppName, Description: "Meal planning, pantry, shopping list, and cart support.", Instruction: Instruction, Model: m, Mode: mode, Tools: tools,
		BeforeModelCallbacks: []llmagent.BeforeModelCallback{showDrafts, validateGroceryContext},
	}
	if kroger != nil {
		toolsets = append(toolsets, kroger)
		config.BeforeAgentCallbacks = []agent.BeforeAgentCallback{kroger.hydrateProfile}
		config.BeforeToolCallbacks = []llmagent.BeforeToolCallback{requireListVersion}
		config.AfterToolCallbacks = []llmagent.AfterToolCallback{kroger.rereadAfterFailedEdit, kroger.syncProfile}
	}
	config.Toolsets = toolsets
	if mode == llmagent.ModeTask {
		config.DisallowTransferToParent = true
		config.DisallowTransferToPeers = true
	}
	return llmagent.New(config)
}

func groceryTools(search *bravesearch.Client, loader *common.WebLoader) ([]tool.Tool, error) {
	setShoppingListTool, err := functiontool.New(functiontool.Config{
		Name:        "set_shopping_list",
		Description: "Replace the unmaterialized shopping list.",
	}, SetShoppingList)
	if err != nil {
		return nil, err
	}

	setProductMatchesTool, err := functiontool.New(functiontool.Config{
		Name:        "set_product_matches",
		Description: "Replace live Kroger product previews using selected products from the latest search_products structured output.",
	}, SetProductMatches)
	if err != nil {
		return nil, err
	}

	updateCartTool, err := functiontool.New(functiontool.Config{
		Name:        "update_cart",
		Description: "Reflect only confirmed live Kroger cart contents in state.",
	}, UpdateCart)
	if err != nil {
		return nil, err
	}

	setMealPlanTool, err := functiontool.New(functiontool.Config{
		Name:        "set_meal_plan",
		Description: "Write the meal plan to streamed state.",
	}, SetMealPlan)
	if err != nil {
		return nil, err
	}

	setRecipeTool, err := functiontool.New(functiontool.Config{
		Name:        "set_recipe",
		Description: "Write one complete structured recipe to streamed state so the user can review and choose whether to save it.",
	}, SetRecipe)
	if err != nil {
		return nil, err
	}

	setWeeklyDealsTool, err := functiontool.New(functiontool.Config{
		Name:        "set_weekly_deals",
		Description: "Write current weekly deals to state.",
	}, SetWeeklyDeals)
	if err != nil {
		return nil, err
	}

	markListReadyTool, err := functiontool.New(functiontool.Config{
		Name:        "mark_list_ready",
		Description: "Mark a complete shopping list ready.",
	}, MarkListReady)
	if err != nil {
		return nil, err
	}

	getCurrentDateTool, err := common.CurrentDateTool()
	if err != nil {
		return nil, err
	}

	result := []tool.Tool{
		setShoppingListTool,
		setProductMatchesTool,
		updateCartTool,
		setMealPlanTool,
		setRecipeTool,
		setWeeklyDealsTool,
		markListReadyTool,
		getCurrentDateTool,
	}

	if search != nil {
		webSearchTool, err := search.SearchTool("Search current public web results with the limited Brave budget.")
		if err != nil {
			return nil, err
		}
		result = append(result, webSearchTool)
	}

	if loader != nil {
		loadWebPageTool, err := functiontool.New(functiontool.Config{
			Name:        "load_web_page",
			Description: "Load bounded public HTTPS page text.",
		}, func(ctx agent.Context, input LoadPageArgs) (LoadPageResult, error) {
			page, err := loader.Load(ctx, input.URL)
			return LoadPageResult{Page: page}, err
		})
		if err != nil {
			return nil, err
		}
		result = append(result, loadWebPageTool)
	}

	return result, nil
}

// ADK's runner owns history compaction. Keep a byte limit for oversized
// context without silently dropping user constraints in this callback.
func validateGroceryContext(_ agent.Context, request *model.LLMRequest) (*model.LLMResponse, error) {
	const maxBytes = 512 << 10
	encoded, err := json.Marshal(request.Contents)
	if err != nil {
		return nil, err
	}
	if len(encoded) > maxBytes {
		return nil, errors.New("grocery model context exceeds the allowed size")
	}
	return nil, nil
}
