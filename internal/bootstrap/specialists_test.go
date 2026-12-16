package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aranlucas/agents/internal/catalog"
	"google.golang.org/adk/v2/agent"
)

func TestSpecialistsDriveRegistryFromCatalog(t *testing.T) {
	specialists := testSpecialists(t)
	registry, err := specialists.Registry()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(registry.Entries()), len(catalog.All()); got != want {
		t.Fatalf("registry entries = %d, want %d", got, want)
	}
	for _, spec := range catalog.All() {
		entry, err := registry.Lookup(spec.Route)
		if err != nil {
			t.Fatal(err)
		}
		if entry.AppName != spec.AppName || entry.Public || entry.Timeout != spec.Timeout {
			t.Fatalf("registry entry for %s = %#v, spec = %#v", spec.Route, entry, spec)
		}
	}
}

func TestSpecialistsCarryHealthChecksIntoRegistry(t *testing.T) {
	specialists := testSpecialists(t)
	rejected := errors.New("trvl rejected the token")
	specialists.Travel.Health = func(context.Context) error { return rejected }
	registry, err := specialists.Registry()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := registry.Lookup("travel")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Health == nil || !errors.Is(entry.Health(t.Context()), rejected) {
		t.Fatal("travel health check did not reach the gateway registry; /travel/health would stay green")
	}
}

func TestSpecialistsRejectMissingOrMismatchedBindings(t *testing.T) {
	specialists := testSpecialists(t)
	specialists.Travel.Agent = nil
	if _, err := specialists.Registry(); err == nil || !strings.Contains(err.Error(), "travel") {
		t.Fatalf("missing travel error = %v", err)
	}

	specialists = testSpecialists(t)
	specialists.Fitness.Agent = namedAgent(t, "wrong_name")
	if _, err := specialists.Registry(); err == nil || !strings.Contains(err.Error(), "fitness_agent") {
		t.Fatalf("mismatched fitness error = %v", err)
	}

	specialists = testSpecialists(t)
	specialists.Grocery.StateDefaults = nil
	if _, err := specialists.Registry(); err == nil || !strings.Contains(err.Error(), "state defaults") {
		t.Fatalf("missing grocery state defaults error = %v", err)
	}
}

func testSpecialists(t *testing.T) Specialists {
	t.Helper()
	bindings := make(map[string]Binding, len(catalog.All()))
	for _, spec := range catalog.All() {
		bindings[spec.Route] = Binding{Agent: namedAgent(t, spec.AppName), StateDefaults: func() map[string]any { return map[string]any{} }}
	}
	return Specialists{
		Travel: bindings["travel"], Grocery: bindings["grocery"], Fitness: bindings["fitness"],
		Wellness: bindings["wellness"],
	}
}

func namedAgent(t *testing.T, name string) agent.Agent {
	t.Helper()
	built, err := agent.New(agent.Config{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return built
}
