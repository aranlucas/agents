package railwaysdk

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type workflowStep struct {
	ID   string
	Uses string
	If   string
	With map[string]string
}

type workflowJob struct {
	Needs   string
	Timeout int `yaml:"timeout-minutes"`
	Steps   []workflowStep
}

func workflowJobs(t *testing.T, name string) map[string]workflowJob {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/railway-" + name + ".yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct{ Jobs map[string]workflowJob }
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow.Jobs
}

func TestPlanPublication(t *testing.T) {
	jobs := workflowJobs(t, "plan")
	if jobs["plan"].Needs != "lint" {
		t.Error("production planning must wait for the configuration lint job")
	}
	for _, name := range []string{"lint", "plan"} {
		if jobs[name].Timeout <= 0 {
			t.Errorf("%s needs an explicit job timeout", name)
		}
	}

	var apply map[string]string
	for _, step := range workflowJobs(t, "apply")["production"].Steps {
		if step.With["command"] == "apply" {
			apply = step.With
		}
	}
	target := apply["artifact-name"]
	if target == "" || apply["plan-path"] == "" {
		t.Fatal("missing production apply artifact or path")
	}

	// railwayapp/config uploads before commenting. A failed comment leaves
	// a complete plan behind, and apply looks it up by name and head SHA.
	var planner workflowStep
	var published bool
	for _, step := range jobs["plan"].Steps {
		if step.With["command"] == "plan" {
			planner = step
			if step.With["artifact-name"] == target {
				t.Errorf("a failed plan comment leaves %q available to apply", target)
			}
		}
		if !strings.HasPrefix(step.Uses, "actions/upload-artifact@") || step.With["name"] != target {
			continue
		}
		if planner.ID == "" || step.If != "success() && steps."+planner.ID+".outcome == 'success'" {
			t.Errorf("upload of %q must require a successful plan, got %q", target, step.If)
		}
		if step.With["path"] != planner.With["plan-path"] || step.With["path"] != apply["plan-path"] {
			t.Error("published plan path must match both plan and apply")
		}
		published = true
	}
	if !published {
		t.Errorf("no guarded upload of %q for successful plans", target)
	}
}
