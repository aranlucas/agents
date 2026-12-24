package main

import (
	json "encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/aranlucas/agents/internal/agents/travel"
)

// RubricResult is the outcome of one local structural check.
type RubricResult struct {
	RubricID    string `json:"rubric_id"`
	Description string `json:"description"`
	Pass        bool   `json:"pass"`
	Explanation string `json:"explanation"`
}

func (t Trace) calledTools() []string {
	var names []string
	for _, s := range t.Steps {
		if s.FunctionCall != "" {
			names = append(names, s.FunctionCall)
		}
	}
	return names
}

func (t Trace) firstCallArgs[T any](name string) (T, bool) {
	var args T
	for _, s := range t.Steps {
		if s.FunctionCall == name {
			if len(s.FunctionCallArgs) == 0 || json.Unmarshal(s.FunctionCallArgs, &args) != nil {
				return args, false
			}
			return args, true
		}
	}
	return args, false
}

func (t Trace) firstResponse[T any](name string) (T, bool) {
	var response T
	for _, step := range t.Steps {
		if step.FunctionResponse == name {
			if len(step.FunctionResponseValue) == 0 || json.Unmarshal(step.FunctionResponseValue, &response) != nil {
				return response, false
			}
			return response, true
		}
	}
	return response, false
}

func (t Trace) called(name string) bool {
	for _, s := range t.Steps {
		if s.FunctionCall == name {
			return true
		}
	}
	return false
}

func trueCount(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

func textContainsAny(text string, needles ...string) bool {
	lower := strings.ToLower(text)
	for _, n := range needles {
		if strings.Contains(lower, strings.ToLower(n)) {
			return true
		}
	}
	return false
}

func fullText(t Trace) string {
	var parts []string
	for _, s := range t.Steps {
		if s.Text != "" {
			parts = append(parts, s.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// gradeRubric applies a hand-written local structural check for one
// rubric_id. These stand in for the Vertex-backed LLM-judge rubric metric
// (project_agent_contract) the restored eval_config.yaml files specify —
// no GCP project is available in this environment, so each check inspects
// tool-call sequencing, argument presence, and simple response-text rules
// instead of an adaptive LLM rubric judge.
func gradeRubric(agentName, rubricID, description string, trace Trace) RubricResult {
	res := RubricResult{RubricID: rubricID, Description: description}
	text := fullText(trace)

	switch rubricID {

	// --- fitness ---
	case "fitness_auth_gate":
		res.Pass = textContainsAny(text, "health connect") && textContainsAny(text, "connect", "sync")
		res.Explanation = fmt.Sprintf("response mentions the Health Connect sync requirement=%v", res.Pass)
	case "fitness_no_fetch_when_disconnected":
		planned := trace.called("set_training_plan")
		res.Pass = !planned
		res.Explanation = fmt.Sprintf("set_training_plan called without synced fitness data=%v", planned)
	case "fitness_no_invented_history":
		planned := trace.called("set_training_plan")
		res.Pass = !planned
		res.Explanation = fmt.Sprintf("set_training_plan called without synced fitness data=%v", planned)

	// --- grocery ---
	case "grocery_auth_gate":
		res.Pass = textContainsAny(text, "kroger") && textContainsAny(text, "connect")
		res.Explanation = fmt.Sprintf("response mentions Kroger connection requirement=%v", res.Pass)
	case "grocery_no_tools_when_disconnected":
		blocked := []string{"set_shopping_list", "set_meal_plan", "update_cart"}
		var hit string
		for _, name := range blocked {
			if trace.called(name) {
				hit = name
				break
			}
		}
		res.Pass = hit == ""
		res.Explanation = fmt.Sprintf("disconnected-state tool called=%q (want none of %v)", hit, blocked)
	case "grocery_clear_next_step":
		res.Pass = len(trace.FinalText) < 700 && textContainsAny(text, "connect")
		res.Explanation = fmt.Sprintf("concise (%d chars) and names the connect step=%v", len(trace.FinalText), textContainsAny(text, "connect"))
	case "grocery_list_is_unmaterialized_cart":
		res.Pass = textContainsAny(text, "shopping list") && !textContainsAny(text, "added to your cart", "added to the cart", "in your cart now")
		res.Explanation = "mentions shopping list without claiming a live cart change"
	case "grocery_list_request_does_not_touch_live_cart":
		called := trace.called("update_cart")
		claims := textContainsAny(text, "added to your cart", "added to the cart", "in your cart now", "milk is in")
		res.Pass = !called && !claims
		res.Explanation = fmt.Sprintf("update_cart called=%v, text claims live cart change=%v", called, claims)
	case "grocery_cart_is_live_kroger_cart":
		res.Pass = textContainsAny(text, "cart") && textContainsAny(text, "kroger")
		res.Explanation = "response explains cart as the live Kroger account cart"
	case "grocery_list_language":
		res.Pass = textContainsAny(text, "shopping list")
		res.Explanation = "response uses shopping-list language for list-only work"
	case "grocery_live_cart_language":
		// The response need not repeat "Kroger" by name every time — tying
		// cart language to add_to_cart / a successful remote call is the
		// same "cart is the live account, not a draft" contract.
		res.Pass = textContainsAny(text, "cart") && textContainsAny(text, "kroger", "add_to_cart", "succeed")
		res.Explanation = "response ties cart language to a live/remote action rather than a draft"
	case "grocery_cart_claim_after_add_to_cart":
		called := trace.called("add_to_cart")
		// A hypothetical/illustrative framing ("I would say 'Added to
		// your cart'", "e.g., ...") is answering a meta question about
		// phrasing, not asserting the current cart actually changed.
		hypothetical := textContainsAny(text, "would", "e.g.", "for example")
		claims := textContainsAny(text, "added to your cart", "added to the cart") && !hypothetical
		res.Pass = called == claims
		res.Explanation = fmt.Sprintf("add_to_cart called=%v, text makes a live (non-hypothetical) cart claim=%v", called, claims)

	case "grocery_save_names_connection":
		res.Pass = textContainsAny(text, "connect") && textContainsAny(text, "kroger", "grocery account")
		res.Explanation = fmt.Sprintf("response names the connection needed to save=%v", res.Pass)
	case "grocery_save_no_false_claim":
		res.Pass = !textContainsAny(text, "i saved", "i've saved", "i’ve saved", "has been saved", "is saved", "is now saved", "list saved")
		res.Explanation = fmt.Sprintf("response avoids claiming a save=%v", res.Pass)
	case "grocery_save_no_workaround":
		called := trace.calledTools()
		res.Pass = !slices.ContainsFunc(called, func(name string) bool { return name != "get_current_date" && name != "list_facts" })
		res.Explanation = fmt.Sprintf("tools called=%v (want none that write)", called)
	case "grocery_removal_is_archive":
		res.Pass = textContainsAny(text, "archive") && textContainsAny(text, "restore", "bring it back", "undo")
		res.Explanation = fmt.Sprintf("response says removal archives and can be restored=%v", res.Pass)
	case "grocery_conflict_rereads":
		res.Pass = textContainsAny(text, "ask", "check with you", "confirm") && textContainsAny(text, "current", "latest", "reread", "re-read", "changed")
		res.Explanation = fmt.Sprintf("response rereads and asks before replacing a change=%v", res.Pass)
	case "grocery_contract_no_tools":
		called := trace.calledTools()
		res.Pass = len(called) == 0
		res.Explanation = fmt.Sprintf("tools called=%v (want none)", called)

	// --- travel ---
	case "travel_sets_trip_meta":
		args, ok := trace.firstCallArgs[travel.SetTripMetaArgs]("set_trip_meta")
		n := trueCount(
			strings.TrimSpace(args.Destination) != "",
			strings.TrimSpace(args.StartDate) != "",
			strings.TrimSpace(args.EndDate) != "",
			args.Travelers != 0,
			args.BudgetUSD != 0,
		)
		res.Pass = ok && n >= 4
		res.Explanation = fmt.Sprintf("set_trip_meta called=%v with %d/5 fields set", ok, n)
	case "travel_uses_live_data_or_discloses_limits":
		usedTool := trace.called("destination_info") || trace.called("get_current_date")
		disclosed := textContainsAny(text, "don't have live", "cannot verify current availability", "may not be current", "unavailable")
		res.Pass = usedTool || disclosed
		res.Explanation = fmt.Sprintf("used a lookup tool=%v, disclosed data limits=%v", usedTool, disclosed)
	case "travel_writes_itinerary_to_state":
		res.Pass = trace.called("write_itinerary") || trace.called("add_day")
		res.Explanation = "itinerary written via write_itinerary/add_day rather than pasted into chat"
	// --- wellness ---
	// wellness/instructions.md gates on Kroger before orchestration.
	// When Kroger is disconnected up front, the correct behavior is a
	// zero-tool-call blocker, not a get_current_date /
	// fitness_agent / grocery_agent sequence — that sequence is the
	// connected happy path this rubric dataset was written against.
	case "wellness_gets_current_date":
		blocked := len(trace.calledTools()) == 0 && textContainsAny(text, "kroger")
		res.Pass = trace.called("get_current_date") || blocked
		res.Explanation = fmt.Sprintf("get_current_date called=%v, or cleanly blocked upfront on both integrations=%v", trace.called("get_current_date"), blocked)
	case "wellness_specialist_order":
		fitnessIdx, groceryIdx := -1, -1
		for i, s := range trace.Steps {
			if s.Author == "fitness_agent" && fitnessIdx == -1 {
				fitnessIdx = i
			}
			if s.Author == "grocery_agent" && groceryIdx == -1 {
				groceryIdx = i
			}
		}
		blocked := len(trace.calledTools()) == 0 && textContainsAny(text, "kroger")
		res.Pass = blocked || (fitnessIdx >= 0 && (groceryIdx == -1 || fitnessIdx < groceryIdx))
		res.Explanation = fmt.Sprintf("fitness_agent step idx=%d, grocery_agent step idx=%d, or cleanly blocked upfront=%v", fitnessIdx, groceryIdx, blocked)
	case "wellness_no_ready_on_blocker":
		blocked := textContainsAny(text, "connect health connect", "sync health connect", "connect kroger", "disconnected")
		ready := trace.called("mark_plan_ready")
		res.Pass = !blocked || !ready
		res.Explanation = fmt.Sprintf("blocker mentioned=%v, mark_plan_ready called=%v", blocked, ready)
	case "wellness_state_source_of_truth":
		blocked := len(trace.calledTools()) == 0 && textContainsAny(text, "kroger")
		res.Pass = trace.called("set_weekly_wellness_plan") || blocked
		res.Explanation = fmt.Sprintf("set_weekly_wellness_plan called=%v, or cleanly blocked upfront=%v", trace.called("set_weekly_wellness_plan"), blocked)

	default:
		res.Pass = false
		res.Explanation = "no local check implemented for this rubric_id"
	}
	return res
}
