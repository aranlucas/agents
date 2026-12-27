package common

import (
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

type currentDateArgs struct{}

type currentDateResult struct {
	OK      bool   `json:"ok"`
	Date    string `json:"date,omitempty"`
	Weekday string `json:"weekday,omitempty"`
	Month   string `json:"month,omitempty"`
}

// DateDetails describes the UTC calendar day that contains now.
func DateDetails(now time.Time) currentDateResult {
	now = now.UTC()
	return currentDateResult{OK: true, Date: now.Format(time.DateOnly), Weekday: now.Format("Monday"), Month: now.Format("January 2006")}
}

func CurrentDateTool() (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "get_current_date",
		Description: "Return the current UTC date.",
	}, getCurrentDate)
}

func getCurrentDate(_ agent.Context, _ currentDateArgs) (currentDateResult, error) {
	return DateDetails(time.Now()), nil
}
