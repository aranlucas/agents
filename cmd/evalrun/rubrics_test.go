package main

import (
	"encoding/json/jsontext"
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

func TestFirstResponseDecodesTheRegisteredToolResult(t *testing.T) {
	trace := Trace{Steps: []Step{functionResponseStep("write_itinerary", `{"ok":true,"length":2}`)}}
	result, ok := trace.firstResponse[travel.Result]("write_itinerary")
	if !ok || !result.OK || result.Length != 2 {
		t.Fatalf("result = %#v, ok = %v", result, ok)
	}
}

func functionResponseStep(name, value string) Step {
	return Step{FunctionResponse: name, FunctionResponseValue: jsontext.Value(value)}
}
