package fitness

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aranlucas/agents/internal/agentruntime"
	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/fitnessdata"
	"github.com/aranlucas/agents/internal/userfacts"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

const (
	maxReportedActivities = 20
	maxActivityAge        = 366 * 24 * time.Hour
	maxNameRunes          = 120
	maxSportRunes         = 40

	modeReplace = "replace"
	modeAdd     = "add"
)

// ReportedActivity is one workout the person described in conversation. Every
// number must be one the person said, in the unit they said it.
type ReportedActivity struct {
	Name         string   `json:"name" jsonschema:"Short workout name, for example Easy run."`
	SportType    string   `json:"sport_type,omitempty" jsonschema:"Sport, for example run, ride, strength or hike."`
	StartDate    string   `json:"start_date" jsonschema:"Day the workout happened as YYYY-MM-DD. Work out relative days such as three days ago from get_current_date."`
	Distance     *float64 `json:"distance,omitempty" jsonschema:"Distance exactly as the person said it. Omit unless the quote contains this number and unit."`
	DistanceUnit string   `json:"distance_unit,omitempty" jsonschema:"km, mi or m, matching the unit in the quote. Required with distance."`
	Duration     *float64 `json:"duration,omitempty" jsonschema:"Duration exactly as the person said it. Omit unless the quote contains this number and unit."`
	DurationUnit string   `json:"duration_unit,omitempty" jsonschema:"min or hour, matching the unit in the quote. Required with duration."`
	Quote        string   `json:"quote" jsonschema:"The person's own words from this conversation that describe this workout, copied exactly."`
}

type RecordActivitiesArgs struct {
	Mode                  string             `json:"mode" jsonschema:"replace or add. replace: this call is the person's whole current list and supersedes every workout recorded before (earlier ones are kept in storage but no longer used). add: keep the current list and add or correct these workouts; use it when the person mentions extra workouts later."`
	Activities            []ReportedActivity `json:"activities,omitempty" jsonschema:"Workouts the person described. Omit when they have no recent activity."`
	NoRecentActivityQuote string             `json:"no_recent_activity_quote,omitempty" jsonschema:"The person's own words saying they have not trained recently. Only with mode replace; it clears the current list."`
}

// ActivityLog lets the fitness agent save workouts the person described in
// conversation, as the supported replacement for the removed device sync.
type ActivityLog struct {
	repository fitnessdata.Repository
	sessions   session.Service
	now        func() time.Time
}

// NewActivityLog builds the toolset. It reads sessions to check that every
// recorded workout comes from the person's own messages.
func NewActivityLog(repository fitnessdata.Repository, sessions session.Service, now func() time.Time) *ActivityLog {
	return &ActivityLog{repository: repository, sessions: sessions, now: now}
}

func (*ActivityLog) Name() string { return "fitness_activity_log" }

// Tools offers nothing to anonymous callers, who have no lasting identity, or
// to runs that must not leave anything behind.
func (l *ActivityLog) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	if l == nil || l.repository == nil || l.sessions == nil || auth.IsAnonymous(ctx.UserID()) || agentruntime.IsStateless(ctx) {
		return nil, nil
	}
	record, err := functiontool.New(functiontool.Config{
		Name: "record_recent_activities",
		Description: "Save recent workouts the person described in this conversation, or record that they have none. " +
			"The person's latest report is what plans use. mode replace makes this call their whole current list and " +
			"supersedes earlier reports (older ones stay stored but are ignored), so it is also how a corrected or " +
			"shorter list is saved; mode add keeps the current list and adds or corrects only the listed workouts. " +
			"Repeating a workout with the same name and day updates it instead of duplicating it. " +
			"Everything saved is the person's own unverified account.",
	}, l.record)
	if err != nil {
		return nil, err
	}
	return []tool.Tool{record}, nil
}

func (l *ActivityLog) record(ctx agent.Context, input RecordActivitiesArgs) (Result, error) {
	now := l.now()
	activities, mode, failure := validateReported(input, now)
	if failure != nil {
		return *failure, nil
	}
	conversation, err := l.sessions.Get(ctx, &session.GetRequest{AppName: ctx.AppName(), UserID: ctx.UserID(), SessionID: ctx.SessionID()})
	if err != nil {
		return fitnessFailure("activity_log_unavailable", "Recent activity could not be saved right now."), nil
	}
	if input.NoRecentActivityQuote != "" {
		if !userfacts.PersonSaid(conversation.Session, input.NoRecentActivityQuote) {
			return fitnessFailure("not_stated", "the quote must be copied exactly from something the person wrote in this conversation; if they did not say it, ask them first"), nil
		}
	}
	for index, reported := range input.Activities {
		if !userfacts.PersonSaid(conversation.Session, reported.Quote) {
			return fitnessFailure("not_stated", "each quote must be copied exactly from something the person wrote in this conversation; if they did not say it, ask them first"), nil
		}
		if !metricsStated(reported) {
			return fitnessFailure("not_stated", fmt.Sprintf("activity %d: distance and duration must be numbers, with the same unit, that appear in its quote; omit them if the person did not say them", index+1)), nil
		}
	}
	if _, err := l.repository.Record(ctx, ctx.UserID(), fitnessdata.SourceUserReported, activities, now, mode); err != nil {
		return fitnessFailure("activity_log_unavailable", "Recent activity could not be saved right now."), nil
	}
	return FetchActivities(ctx, FetchActivitiesArgs{}, l.repository)
}

var (
	distanceUnits = map[string]struct {
		words  []string
		meters float64
	}{
		"km": {[]string{"km", "kms", "k", "kilometer", "kilometers", "kilometre", "kilometres"}, 1000},
		"mi": {[]string{"mi", "mile", "miles"}, 1609.344},
		"m":  {[]string{"m", "meter", "meters", "metre", "metres"}, 1},
	}
	durationUnits = map[string]struct {
		words   []string
		seconds float64
	}{
		"min":  {[]string{"min", "mins", "minute", "minutes"}, 60},
		"hour": {[]string{"h", "hr", "hrs", "hour", "hours"}, 3600},
	}
	// The hyphen covers "a 10-mile run" and "a 45-minute ride".
	numberWithUnit = regexp.MustCompile(`(\d+(?:[.,]\d+)*)(?:-|\s*)(\p{L}+)`)
	thousands      = regexp.MustCompile(`^\d{1,3}(,\d{3})+$`)
)

// metricsStated reports whether each number the model supplied appears in the
// person's quote together with a matching unit word, so a vague quote such as
// "I ran" cannot carry an invented distance.
func metricsStated(reported ReportedActivity) bool {
	if reported.Distance != nil {
		unit := distanceUnits[reported.DistanceUnit]
		if !statedIn(reported.Quote, *reported.Distance, unit.words) {
			return false
		}
	}
	if reported.Duration != nil {
		unit := durationUnits[reported.DurationUnit]
		if !statedIn(reported.Quote, *reported.Duration, unit.words) {
			return false
		}
	}
	return true
}

func statedIn(quote string, value float64, unitWords []string) bool {
	for _, match := range numberWithUnit.FindAllStringSubmatch(quote, -1) {
		text := match[1]
		if thousands.MatchString(text) {
			text = strings.ReplaceAll(text, ",", "")
		} else {
			text = strings.ReplaceAll(text, ",", ".")
		}
		number, err := strconv.ParseFloat(text, 64)
		if err == nil && number == value && slices.Contains(unitWords, strings.ToLower(match[2])) {
			return true
		}
	}
	return false
}

func validateReported(input RecordActivitiesArgs, now time.Time) ([]fitnessdata.Activity, fitnessdata.Mode, *Result) {
	reject := func(message string) ([]fitnessdata.Activity, fitnessdata.Mode, *Result) {
		result := fitnessFailure("invalid_activity", message)
		return nil, 0, &result
	}
	var mode fitnessdata.Mode
	switch input.Mode {
	case modeReplace:
		mode = fitnessdata.Replace
	case modeAdd:
		mode = fitnessdata.Extend
	default:
		return reject("mode must be replace or add")
	}
	none := strings.TrimSpace(input.NoRecentActivityQuote) != ""
	if none == (len(input.Activities) > 0) {
		return reject("provide either 1 to 20 activities or no_recent_activity_quote, not both and not neither")
	}
	if none && mode == fitnessdata.Extend {
		return reject("no_recent_activity_quote clears the list, so it needs mode replace")
	}
	if len(input.Activities) > maxReportedActivities {
		return reject(fmt.Sprintf("record at most %d activities", maxReportedActivities))
	}
	activities := make([]fitnessdata.Activity, 0, len(input.Activities))
	seen := map[string]bool{}
	for _, reported := range input.Activities {
		name := strings.TrimSpace(reported.Name)
		if name == "" || utf8.RuneCountInString(name) > maxNameRunes || hasControl(name) {
			return reject("name must be 1 to 120 characters")
		}
		sport := strings.TrimSpace(reported.SportType)
		if utf8.RuneCountInString(sport) > maxSportRunes || hasControl(sport) {
			return reject("sport_type must be at most 40 characters")
		}
		start, err := time.Parse(time.DateOnly, strings.TrimSpace(reported.StartDate))
		if err != nil || start.After(now.Add(24*time.Hour)) || start.Before(now.Add(-maxActivityAge)) {
			return reject("start_date must be YYYY-MM-DD, no later than tomorrow and within the last year")
		}
		activity := fitnessdata.Activity{Source: fitnessdata.SourceUserReported, Name: name}
		if reported.Distance != nil {
			unit, ok := distanceUnits[reported.DistanceUnit]
			if !ok || math.IsNaN(*reported.Distance) || *reported.Distance <= 0 || *reported.Distance*unit.meters > 1_000_000 {
				return reject("distance needs a positive value and distance_unit km, mi or m, at most 1000 km")
			}
			meters := *reported.Distance * unit.meters
			activity.DistanceM = &meters
		} else if reported.DistanceUnit != "" {
			return reject("distance_unit needs a distance")
		}
		if reported.Duration != nil {
			unit, ok := durationUnits[reported.DurationUnit]
			if !ok || math.IsNaN(*reported.Duration) || *reported.Duration <= 0 || *reported.Duration*unit.seconds > 172_800 {
				return reject("duration needs a positive value and duration_unit min or hour, at most 48 hours")
			}
			seconds := int(math.Round(*reported.Duration * unit.seconds))
			activity.MovingTimeS = &seconds
		} else if reported.DurationUnit != "" {
			return reject("duration_unit needs a duration")
		}
		startText := start.UTC().Format(time.RFC3339)
		// The ID comes from what the workout is, so repeating or correcting a
		// report updates it instead of adding a duplicate.
		sum := sha256.Sum256([]byte(strings.ToLower(name) + "\x00" + startText))
		activity.ID = "reported-" + hex.EncodeToString(sum[:8])
		if seen[activity.ID] {
			return reject("the same workout is listed twice")
		}
		seen[activity.ID] = true
		activity.StartDate = &startText
		if sport != "" {
			activity.SportType = &sport
		}
		activities = append(activities, activity)
	}
	return activities, mode, nil
}

func hasControl(text string) bool {
	return strings.IndexFunc(text, unicode.IsControl) >= 0
}
