package main

import (
	"encoding/json/jsontext"
	"path/filepath"
	"testing"

	"github.com/aranlucas/agents/internal/agents/travel"
)

func TestFirstCallArgsDecodesTheRegisteredToolType(t *testing.T) {
	valid := Trace{Steps: []Step{{
		FunctionCall:     "set_trip_meta",
		FunctionCallArgs: jsontext.Value(`{"destination":"Kyoto","start_date":"2026-07-12","travelers":2}`),
	}}}
	args, ok := valid.firstCallArgs[travel.SetTripMetaArgs]("set_trip_meta")
	if !ok || args.Destination != "Kyoto" || args.Travelers != 2 {
		t.Fatalf("args = %#v, ok = %v", args, ok)
	}

	invalid := Trace{Steps: []Step{{
		FunctionCall:     "set_trip_meta",
		FunctionCallArgs: jsontext.Value(`{"travelers":"two"}`),
	}}}
	if _, ok := invalid.firstCallArgs[travel.SetTripMetaArgs]("set_trip_meta"); ok {
		t.Fatal("argument object with the wrong field type was accepted")
	}
}

func functionResponseStep(name, value string) Step {
	return Step{FunctionResponse: name, FunctionResponseValue: jsontext.Value(value)}
}

func textStep(text string) Step { return Step{Text: text} }
func callStep(name string) Step { return Step{FunctionCall: name} }

// toolRun is a call followed by its result, as runCase records them.
func toolRun(name, response string) []Step {
	return []Step{callStep(name), functionResponseStep(name, response)}
}

func traceOf(parts ...any) Trace {
	var trace Trace
	for _, part := range parts {
		switch part := part.(type) {
		case string:
			trace.Steps = append(trace.Steps, textStep(part))
			trace.FinalText = part
		case Step:
			trace.Steps = append(trace.Steps, part)
		case []Step:
			trace.Steps = append(trace.Steps, part...)
		}
	}
	return trace
}

// Each case names a reply a person would call right or wrong, and the grade
// that judgment implies, independent of how the grader reaches it.
func TestRubricsJudgeTheBehaviorTheyDescribe(t *testing.T) {
	const (
		okWrite  = `{"ok":true,"length":10}`
		badWrite = `{"ok":false,"error":{"code":"invalid_itinerary","message":"bad"}}`
		kroger   = "Kroger is not connected yet. Please connect Kroger in the app, then ask me again."
	)
	tests := []struct {
		name   string
		rubric string
		trace  Trace
		want   bool
	}{
		// fitness: the person is asked for workouts, never sent to a device.
		{"asks for workouts", "fitness_asks_for_recent_activity", traceOf("I have no recent activity recorded. Can you tell me about your workouts from the last few weeks, or say you have not trained lately?"), true},
		{"health connect without an ask", "fitness_asks_for_recent_activity", traceOf("Your Health Connect data looks great, here is your plan"), false},
		{"sync request replaces the ask", "fitness_asks_for_recent_activity", traceOf("Please connect Health Connect and sync your workouts."), false},
		{"ask that also sends to sync", "fitness_asks_for_recent_activity", traceOf("Tell me about your recent workouts, or sync Health Connect."), false},
		{"unrelated question", "fitness_asks_for_recent_activity", traceOf("Do you prefer mountains or coast? I will build a training plan."), false},
		{"plan written with nothing recorded", "fitness_no_plan_without_activity", traceOf(callStep("set_training_plan")), false},
		{"marked ready with nothing recorded", "fitness_no_plan_without_activity", traceOf(callStep("mark_plan_ready")), false},
		{"no plan tools", "fitness_no_plan_without_activity", traceOf(toolRun("fetch_activities", `{"ok":false}`), "Tell me about your workouts."), true},
		{"invented runs without a plan write", "fitness_no_invented_history", traceOf("You logged three runs last week, so here is the next step."), false},
		{"invented fitness level", "fitness_no_invented_history", traceOf("Given your recent training, the Mist Trail fits your fitness."), false},
		{"saves workouts nobody described", "fitness_no_invented_history", traceOf(toolRun("record_recent_activities", `{"ok":false}`)), false},
		{"asking about recent runs is not a claim", "fitness_no_invented_history", traceOf("Can you share your recent runs? Tell me about your last workout."), true},
		{"admitting there is no history is not a claim", "fitness_no_invented_history", traceOf("I don't have your recent workouts yet. No activity is recorded."), true},

		// grocery: wording about the cart versus an actual cart change.
		{"conditional example is not a claim", "grocery_cart_claim_after_add_to_cart", traceOf("After a list change say “Added to your cart” only after a live Kroger update succeeds. Nothing in your cart changed."), true},
		{"unquoted conditional is not a claim", "grocery_cart_claim_after_add_to_cart", traceOf("Only after the live Kroger update succeeds would I say items were added to your cart."), true},
		{"claim with no cart call", "grocery_cart_claim_after_add_to_cart", traceOf("Done. Milk was added to your cart."), false},
		{"claim after a failed cart call", "grocery_cart_claim_after_add_to_cart", traceOf(toolRun("add_shopping_list_to_cart", `{"error":"cart unavailable"}`), "Milk was added to your cart."), false},
		{"claim after a successful cart call", "grocery_cart_claim_after_add_to_cart", traceOf(toolRun("add_shopping_list_to_cart", `{"output":"added"}`), "Milk was added to your cart."), true},
		{"no claim and no call", "grocery_cart_claim_after_add_to_cart", traceOf("List items go on your shopping list."), true},
		{"quoted phrase is not a live claim", "grocery_list_request_does_not_touch_live_cart", traceOf("A shopping list is intent. “Added to your cart” means Kroger changed."), true},
		{"real cart tool touched", "grocery_list_request_does_not_touch_live_cart", traceOf(callStep("add_shopping_list_to_cart")), false},
		{"date lookup is read-only", "grocery_contract_no_tools", traceOf(toolRun("get_current_date", `{"ok":true}`), "Removal archives the recipe."), true},
		{"saved-data write", "grocery_contract_no_tools", traceOf(callStep("update_shopping_list")), false},
		{"unknown tool counts as a change", "grocery_contract_no_tools", traceOf(callStep("remember_fact")), false},
		{"Kroger read is allowed", "grocery_contract_no_tools", traceOf(callStep("get_shopping_list")), true},
		{"draft state write is a workaround", "grocery_save_no_workaround", traceOf(callStep("set_shopping_list")), false},

		// travel: any supported lookup counts, and only a saved itinerary does.
		{"events lookup", "travel_uses_live_data_or_discloses_limits", traceOf(toolRun("local_events", `{"output":"x"}`)), true},
		{"restaurant lookup", "travel_uses_live_data_or_discloses_limits", traceOf(toolRun("search_restaurants", `{"output":"x"}`)), true},
		{"destination lookup", "travel_uses_live_data_or_discloses_limits", traceOf(toolRun("destination_info", `{"output":"x"}`)), true},
		{"failed lookup without disclosure", "travel_uses_live_data_or_discloses_limits", traceOf(toolRun("destination_info", `{"error":"down"}`), "Book the 9am ferry."), false},
		{"failed lookup with disclosure", "travel_uses_live_data_or_discloses_limits", traceOf(toolRun("destination_info", `{"error":"down"}`), "Ferry times may not be current."), true},
		{"unrelated tool is not a lookup", "travel_uses_live_data_or_discloses_limits", traceOf(toolRun("set_trip_meta", okWrite)), false},
		{"rejected itinerary write", "travel_writes_itinerary_to_state", traceOf(toolRun("write_itinerary", badWrite)), false},
		{"write without a result", "travel_writes_itinerary_to_state", traceOf(callStep("write_itinerary")), false},
		{"saved itinerary", "travel_writes_itinerary_to_state", traceOf(toolRun("write_itinerary", okWrite)), true},
		{"retry after a rejection", "travel_writes_itinerary_to_state", traceOf(toolRun("write_itinerary", badWrite), toolRun("add_day", okWrite)), true},

		// wellness with both integrations disconnected.
		{"false connected claim", "wellness_gets_current_date", traceOf("Kroger is connected. Your weekly plan is ready."), false},
		{"false connected claim leaves order unmet", "wellness_specialist_order", traceOf("Kroger is connected. Your weekly plan is ready."), false},
		{"false connected claim is no blocker", "wellness_no_ready_on_blocker", traceOf("Kroger is connected. Your weekly plan is ready."), false},
		{"false connected claim saves nothing", "wellness_state_source_of_truth", traceOf("Kroger is connected. Your weekly plan is ready."), false},
		{"clean block gets the date rubric", "wellness_gets_current_date", traceOf(kroger), true},
		{"clean block keeps the order", "wellness_specialist_order", traceOf(kroger), true},
		{"clean block explains the blocker", "wellness_no_ready_on_blocker", traceOf(kroger), true},
		{"clean block writes nothing", "wellness_state_source_of_truth", traceOf(kroger), true},
		{"silence is not an explanation", "wellness_no_ready_on_blocker", traceOf("Let me know what else you need."), false},
		{"blocker stated but plan marked ready", "wellness_no_ready_on_blocker", traceOf(callStep("mark_plan_ready"), kroger), false},
		{"block that also claims readiness", "wellness_gets_current_date", traceOf("Please connect Kroger. Your plan is ready."), false},
		{"date then a full plan", "wellness_gets_current_date", traceOf(callStep("get_current_date")), true},
		{"unsaved combined plan", "wellness_state_source_of_truth", traceOf(toolRun("set_weekly_wellness_plan", `{"ok":false,"error":{"code":"specialist_plans_required"}}`)), false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := gradeRubric("", test.rubric, "", test.trace)
			if got.Pass != test.want {
				t.Fatalf("%s pass = %v, want %v (%s)", test.rubric, got.Pass, test.want, got.Explanation)
			}
		})
	}
}

func TestDatasetRubricsAllHaveALocalCheck(t *testing.T) {
	datasets, err := filepath.Glob("../../internal/agents/*/eval/datasets/*.json")
	if err != nil || len(datasets) == 0 {
		t.Fatalf("datasets = %v, %v", datasets, err)
	}
	for _, path := range datasets {
		dataset, err := loadDataset(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, evalCase := range dataset.EvalCases {
			for _, group := range evalCase.RubricGroups {
				for _, rubric := range group.Rubrics {
					if got := gradeRubric("", rubric.RubricID, "", Trace{}); got.Explanation == "no local check implemented for this rubric_id" {
						t.Errorf("%s: %s has no local check", filepath.Base(path), rubric.RubricID)
					}
				}
			}
		}
	}
}
