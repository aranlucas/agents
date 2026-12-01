package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEvalAgentRoutesMatchCheckedInDatasets(t *testing.T) {
	datasets, err := filepath.Glob("../../internal/agents/*/eval/datasets/*.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, dataset := range datasets {
		want = append(want, strings.TrimSuffix(filepath.Base(dataset), ".json"))
	}
	slices.Sort(want)
	got := slices.Clone(allAgents)
	slices.Sort(got)
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("eval routes = %v, checked-in datasets = %v", got, want)
	}
}
