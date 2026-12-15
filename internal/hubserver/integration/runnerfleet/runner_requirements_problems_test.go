package runnerfleet_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestRunnerRequirementProblemsAcrossTwoOrganizations(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	h := hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }})

	orgA := h.CreateOrganization(t, "Requirements Org A")
	orgB := h.CreateOrganization(t, "Requirements Org B")
	fixA := hubfixture.NewNative(t, h, orgA, "Project Alpha")
	fixB := hubfixture.NewNative(t, h, orgB, "Project Beta")

	runnerA := hubfixture.PrepareRunner(t, fixA, runnerauth.Read, runnerauth.Heartbeat, runnerauth.Claim)
	runnerA.Enroll(t)
	runnerB := hubfixture.PrepareRunner(t, fixB, runnerauth.Read, runnerauth.Heartbeat, runnerauth.Claim)
	runnerB.Enroll(t)

	toolProblem := runnerauth.NewProblem("tool_missing")
	toolProblem.ProjectID = string(fixA.Project.ID)
	toolProblem.Subject = "initdb"
	toolProblem.Check = "requirements"
	toolProblem.Message = "missing required tool initdb"
	toolProblem.FixHint = "Install initdb on this darwin runner."
	toolProblem.FixCommand = "brew install postgresql@18"
	toolProblem.ReportedAt = now

	platformProblem := runnerauth.NewProblem("platform_incompatible")
	platformProblem.ProjectID = string(fixB.Project.ID)
	platformProblem.Subject = "platform"
	platformProblem.Check = "os/arch"
	platformProblem.Message = "unsupported platform darwin/arm64: requires linux/amd64"
	platformProblem.FixHint = "Remove this project from this darwin/arm64 runner or enroll a runner matching linux/amd64."
	platformProblem.ReportedAt = now

	postHeartbeat := func(fix hubfixture.Native, runner hubfixture.Runner, problems []runnerauth.Problem) {
		t.Helper()
		payload := map[string]any{
			"display_name":      "Runner",
			"capacity":          2,
			"version":           "test",
			"protocol_major":    2,
			"os":                "darwin",
			"architecture":      "arm64",
			"backend_isolation": isolation.Report{"codex": {isolation.NativeTrusted}},
		}
		if len(problems) > 0 {
			payload["problems"] = problems
		}
		hubfixture.RequireStatus(t, fix.Hub.Request(t, http.MethodPost, fix.Base+"/machines/"+string(runner.Binding.MachineID)+"/heartbeat", runner.Redemption.Credential, payload), http.StatusOK)
	}

	postHeartbeat(fixA, runnerA, []runnerauth.Problem{toolProblem})
	postHeartbeat(fixB, runnerB, []runnerauth.Problem{platformProblem})

	viewA := readProblemFixtureRouting(t, fixA, runnerA)
	if viewA.Health != "needs_attention" || len(viewA.Problems) != 1 {
		t.Fatalf("orgA runner = %+v, want needs_attention with 1 tool_missing problem", viewA)
	}
	if got := viewA.Problems[0]; got.Code != "tool_missing" || got.ProjectID != string(fixA.Project.ID) || got.Subject != "initdb" || got.FixCommand != "brew install postgresql@18" {
		t.Fatalf("orgA problem = %+v", got)
	}

	viewB := readProblemFixtureRouting(t, fixB, runnerB)
	if viewB.Health != "needs_attention" || len(viewB.Problems) != 1 {
		t.Fatalf("orgB runner = %+v, want needs_attention with 1 platform_incompatible problem", viewB)
	}
	if got := viewB.Problems[0]; got.Code != "platform_incompatible" || got.ProjectID != string(fixB.Project.ID) || got.Subject != "platform" || got.FixCommand != "" {
		t.Fatalf("orgB problem = %+v", got)
	}

	postHeartbeat(fixA, runnerA, nil)
	viewA = readProblemFixtureRouting(t, fixA, runnerA)
	if viewA.Health != "online" || len(viewA.Problems) != 0 {
		t.Fatalf("orgA runner after clearing = %+v, want online with 0 problems", viewA)
	}
	viewB = readProblemFixtureRouting(t, fixB, runnerB)
	if viewB.Health != "needs_attention" || len(viewB.Problems) != 1 || viewB.Problems[0].Code != "platform_incompatible" {
		t.Fatalf("orgB runner affected by orgA clear: %+v", viewB)
	}
}
