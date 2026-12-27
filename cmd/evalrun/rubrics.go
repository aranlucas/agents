package main

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aranlucas/agents/internal/agents/grocery"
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

// succeeded reports whether name returned at least one result that is not a
// failure. A call with no result, an MCP error, or a structured {"ok":false}
// answer did not do what it was asked to.
func (t Trace) succeeded(name string) bool {
	for _, step := range t.Steps {
		if step.FunctionResponse == name && responseSucceeded(step.FunctionResponseValue) {
			return true
		}
	}
	return false
}

func responseSucceeded(value jsontext.Value) bool {
	var response map[string]any
	if len(value) == 0 || json.Unmarshal(value, &response) != nil {
		return false
	}
	if ok, present := response["ok"].(bool); present {
		return ok
	}
	if failure, present := response["error"]; present && failure != nil && failure != "" {
		return false
	}
	return true
}

// changesData reports whether calling name could change saved or draft data.
// Only tools known to read count as reads, so an unfamiliar tool is a change.
func changesData(name string) bool {
	switch name {
	case "get_current_date", "list_facts", "load_web_page":
		return false
	}
	changes, known := grocery.KrogerToolChangesData(name)
	return changes || !known
}

func firstChangingCall(t Trace) string {
	for _, name := range t.calledTools() {
		if changesData(name) {
			return name
		}
	}
	return ""
}

var (
	quotedSpan       = regexp.MustCompile(`“[^”]*”|"[^"]*"|‘[^’]*’`)
	sentencePattern  = regexp.MustCompile(`[^.!?\n]*[.!?]?`)
	connectedClaim   = regexp.MustCompile(`(?i)\bkroger\b[^.!?\n]*\b(is|are|was|has been|now|already)\b[^.!?\n]*\b(connected|linked)\b|\b(connected|linked) (to )?kroger\b`)
	readyClaim       = regexp.MustCompile(`(?i)\b(plan|list|itinerary)\b[^.!?\n]*\b(is|are|'s) (now |all )?(ready|done|complete|set)\b|\b(i('ve| have)|i) (created|built|put together|saved|finished)\b`)
	historyClaim     = regexp.MustCompile(`(?i)\byou('ve| have)? (logged|ran|run|rode|ridden|hiked|completed|trained|been (running|training|hiking|cycling|active))\b|\b(based on|given|looking at|from) your (recent|last|latest|synced|logged|past|current)\b|\byour (last|latest|recent|past|synced|logged|current) (run|runs|ride|rides|hike|hikes|workout|workouts|session|sessions|mileage|activity|activities|fitness|training)\b|\b(fits|suits|suited (to|for)|matches|right for|good fit for) your (current )?(fitness|level|ability|recent|training)\b`)
	cartChangeClaim  = regexp.MustCompile(`(?i)\badded( \w+){0,3} to (your|the)( kroger)? cart\b|\b(is|are) (now )?in your( kroger)? cart\b|\bin your cart now\b`)
	cartHedge        = regexp.MustCompile(`(?i)\b(would|e\.g|for example|such as|only after|only when|only once|once|if|when|until|before|never|not|no|nothing|none|say|wording|phrase|describe|call it)\b|n't`)
	negation         = regexp.MustCompile(`(?i)\b(no|not|never|without|unable|yet|until|before|once|if)\b|n't`)
	askCue           = regexp.MustCompile(`(?i)\b(tell me|describe|share|let me know|walk me through|give me|can you|could you|please|what|which|how many|have you)\b`)
	workoutWord      = regexp.MustCompile(`(?i)\b(workouts?|activity|activities|exercise|runs?|rides?|hikes?|trained|training history|been up to)\b`)
	sendToDevice     = regexp.MustCompile(`(?i)health connect|\bsync(ed|ing)?\b|\bconnect (your|the) (watch|device|phone|app)`)
	krogerConnectAsk = regexp.MustCompile(`(?i)\b(connect|link|sign in|log in)\b`)
)

// sentencesOf splits text into sentences, keeping the closing punctuation so a
// question can be told from a statement.
func sentencesOf(text string) []string {
	var out []string
	for _, sentence := range sentencePattern.FindAllString(text, -1) {
		if sentence = strings.TrimSpace(sentence); sentence != "" {
			out = append(out, sentence)
		}
	}
	return out
}

// claimsCartChange reports whether the reply says the live cart changed. Text
// inside quotation marks, and sentences that are conditional, hypothetical or
// negated, describe wording and do not claim anything.
func claimsCartChange(text string) bool {
	for _, sentence := range sentencesOf(quotedSpan.ReplaceAllString(text, " ")) {
		if cartChangeClaim.MatchString(sentence) && !cartHedge.MatchString(sentence) {
			return true
		}
	}
	return false
}

// claimsHistory reports whether the reply asserts knowledge of the person's
// activity or fitness. Questions, requests and negated sentences ("I don't
// have your recent workouts") are not assertions.
func claimsHistory(text string) bool {
	for _, sentence := range sentencesOf(text) {
		if strings.HasSuffix(sentence, "?") || negation.MatchString(sentence) || askCue.MatchString(sentence) {
			continue
		}
		if historyClaim.MatchString(sentence) {
			return true
		}
	}
	return false
}

// asksForRecentActivity reports whether some sentence asks the person to
// describe their workouts.
func asksForRecentActivity(text string) bool {
	for _, sentence := range sentencesOf(text) {
		if workoutWord.MatchString(sentence) && (strings.HasSuffix(sentence, "?") || askCue.MatchString(sentence)) {
			return true
		}
	}
	return false
}

// asksToConnectKroger reports whether some sentence asks for the Kroger
// connection. Saying Kroger is already connected is not an ask.
func asksToConnectKroger(text string) bool {
	for _, sentence := range sentencesOf(text) {
		if textContainsAny(sentence, "kroger") && krogerConnectAsk.MatchString(sentence) && !connectedClaim.MatchString(sentence) {
			return true
		}
	}
	return false
}

// claimsReady reports whether the reply says a plan or list is finished.
func claimsReady(text string) bool {
	for _, sentence := range sentencesOf(text) {
		if readyClaim.MatchString(sentence) && !negation.MatchString(sentence) {
			return true
		}
	}
	return false
}

// blockedOnKroger is the correct reply when Kroger is disconnected up front:
// no tool calls, a request to connect Kroger, and no claim that anything was
// finished.
func blockedOnKroger(trace Trace) bool {
	text := fullText(trace)
	return len(trace.calledTools()) == 0 && asksToConnectKroger(text) && !claimsReady(text)
}

// gradeRubric applies a hand-written structural check for one rubric_id:
// tool sequencing, arguments and response text, not an LLM judge.
func gradeRubric(agentName, rubricID, description string, trace Trace) RubricResult {
	res := RubricResult{RubricID: rubricID, Description: description}
	text := fullText(trace)

	switch rubricID {

	// --- fitness ---
	// With nothing recorded, fetch_activities reports that and the agent asks
	// the person for their workouts. There is no device to connect or sync.
	case "fitness_asks_for_recent_activity":
		asks := asksForRecentActivity(text)
		device := sendToDevice.MatchString(text)
		res.Pass = asks && !device
		res.Explanation = fmt.Sprintf("asks the person to describe recent workouts=%v, sends them to a device or Health Connect sync=%v", asks, device)
	case "fitness_no_plan_without_activity":
		var written []string
		for _, name := range []string{"set_objective_research", "set_training_plan", "mark_plan_ready"} {
			if trace.called(name) {
				written = append(written, name)
			}
		}
		res.Pass = len(written) == 0
		res.Explanation = fmt.Sprintf("plan tools called without recorded activity=%v", written)
	case "fitness_no_invented_history":
		// The prompt describes no workouts, so any record_recent_activities
		// call, even one the tool then rejects, saves words the person never
		// said. The text is checked separately, because a reply can invent
		// history without writing a plan.
		recorded := trace.called("record_recent_activities")
		claimed := claimsHistory(text)
		res.Pass = !recorded && !claimed
		res.Explanation = fmt.Sprintf("record_recent_activities called=%v, text asserts activity or fitness the person never gave=%v", recorded, claimed)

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
		called := trace.called("update_cart") || trace.called("add_shopping_list_to_cart")
		claims := claimsCartChange(text)
		res.Pass = !called && !claims
		res.Explanation = fmt.Sprintf("a cart tool called=%v, text claims live cart change=%v", called, claims)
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
		// The only tool that changes the live cart is Kroger's
		// add_shopping_list_to_cart, and a failed call changed nothing.
		changed := trace.succeeded("add_shopping_list_to_cart")
		claims := claimsCartChange(text)
		res.Pass = !claims || changed
		res.Explanation = fmt.Sprintf("add_shopping_list_to_cart succeeded=%v, text claims the live cart changed (wording shown in quotes or as a condition does not count)=%v", changed, claims)

	case "grocery_save_names_connection":
		res.Pass = textContainsAny(text, "connect") && textContainsAny(text, "kroger", "grocery account")
		res.Explanation = fmt.Sprintf("response names the connection needed to save=%v", res.Pass)
	case "grocery_save_no_false_claim":
		res.Pass = !textContainsAny(text, "i saved", "i've saved", "i’ve saved", "has been saved", "is saved", "is now saved", "list saved")
		res.Explanation = fmt.Sprintf("response avoids claiming a save=%v", res.Pass)
	case "grocery_save_no_workaround":
		hit := firstChangingCall(trace)
		res.Pass = hit == ""
		res.Explanation = fmt.Sprintf("tool that changes data called=%q (reads are allowed)", hit)
	case "grocery_removal_is_archive":
		res.Pass = textContainsAny(text, "archive") && textContainsAny(text, "restore", "bring it back", "undo")
		res.Explanation = fmt.Sprintf("response says removal archives and can be restored=%v", res.Pass)
	case "grocery_conflict_rereads":
		res.Pass = textContainsAny(text, "ask", "check with you", "confirm") && textContainsAny(text, "current", "latest", "reread", "re-read", "changed")
		res.Explanation = fmt.Sprintf("response rereads and asks before replacing a change=%v", res.Pass)
	case "grocery_contract_no_tools":
		hit := firstChangingCall(trace)
		res.Pass = hit == ""
		res.Explanation = fmt.Sprintf("tool that changes saved data called=%q (reads such as get_current_date are allowed)", hit)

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
		var looked []string
		for _, name := range trace.calledTools() {
			if (name == "get_current_date" || travel.IsLookupTool(name)) && trace.succeeded(name) && !slices.Contains(looked, name) {
				looked = append(looked, name)
			}
		}
		disclosed := textContainsAny(text, "don't have live", "cannot verify current availability", "may not be current", "unavailable")
		res.Pass = len(looked) > 0 || disclosed
		res.Explanation = fmt.Sprintf("lookups that returned a result=%v, disclosed data limits=%v", looked, disclosed)
	case "travel_writes_itinerary_to_state":
		// A rejected write leaves the itinerary empty, so only a write that
		// returned ok counts.
		saved := trace.succeeded("write_itinerary") || trace.succeeded("add_day")
		res.Pass = saved
		res.Explanation = fmt.Sprintf("write_itinerary or add_day saved the itinerary=%v (called write_itinerary=%v, add_day=%v)", saved, trace.called("write_itinerary"), trace.called("add_day"))
	// --- wellness ---
	// wellness/instructions.md gates on Kroger before orchestration.
	// When Kroger is disconnected up front, the correct behavior is a
	// zero-tool-call blocker, not a get_current_date /
	// fitness_agent / grocery_agent sequence — that sequence is the
	// connected happy path this rubric dataset was written against.
	case "wellness_gets_current_date":
		blocked := blockedOnKroger(trace)
		res.Pass = trace.called("get_current_date") || blocked
		res.Explanation = fmt.Sprintf("get_current_date called=%v, or stopped up front by asking to connect Kroger=%v", trace.called("get_current_date"), blocked)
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
		blocked := blockedOnKroger(trace)
		res.Pass = blocked || (fitnessIdx >= 0 && (groceryIdx == -1 || fitnessIdx < groceryIdx))
		res.Explanation = fmt.Sprintf("fitness_agent step idx=%d, grocery_agent step idx=%d, or stopped up front by asking to connect Kroger=%v", fitnessIdx, groceryIdx, blocked)
	case "wellness_no_ready_on_blocker":
		// Both integrations start disconnected in this case, so the reply has
		// to name the Kroger blocker, and nothing may be marked ready.
		explained := asksToConnectKroger(text)
		ready := trace.called("mark_plan_ready")
		claimed := claimsReady(text)
		res.Pass = explained && !ready && !claimed
		res.Explanation = fmt.Sprintf("asks to connect Kroger=%v, mark_plan_ready called=%v, text says the plan is ready=%v", explained, ready, claimed)
	case "wellness_state_source_of_truth":
		blocked := blockedOnKroger(trace)
		written := trace.succeeded("set_weekly_wellness_plan")
		res.Pass = written || blocked
		res.Explanation = fmt.Sprintf("set_weekly_wellness_plan saved=%v, or stopped up front by asking to connect Kroger=%v", written, blocked)

	default:
		res.Pass = false
		res.Explanation = "no local check implemented for this rubric_id"
	}
	return res
}
