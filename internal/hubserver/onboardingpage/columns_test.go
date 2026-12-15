package onboardingpage

import (
	"reflect"
	"testing"

	"github.com/digitaldrywood/detent/internal/onboarding"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestLayoutProjectLegacyEmptyRunnerCheckOnly(t *testing.T) {
	layout := NewLayout()
	want := onboarding.Project{
		Runners: []runnerauth.Eligibility{
			{
				Runner: runnerauth.Runner{Routing: runnerauth.Routing{DisplayName: "Runner A"}},
				LocalChecks: &runnerauth.LocalChecks{
					BackendSignIn: []runnerauth.BackendSignIn{{ID: "agy", Kind: "antigravity", Status: runnerauth.BackendSignedIn}},
				},
			},
			{Runner: runnerauth.Runner{Routing: runnerauth.Routing{DisplayName: "Runner B"}}},
		},
	}

	encoded := layout.Values(want)

	for _, columnName := range []string{
		"page_runners_item_runner_check_only",
		"page_runners_item_runner_antigravity_home",
		"page_runners_item_local_checks_value_backend_sign_in_item_home",
	} {
		t.Run(columnName, func(t *testing.T) {
			legacyIdx := -1
			for i, col := range layout.Columns {
				if col.Name == columnName {
					legacyIdx = i
					break
				}
			}
			if legacyIdx < 0 {
				t.Fatalf("%s column not found in layout", columnName)
			}

			scanPtrs := make([]any, len(encoded))
			for i, v := range encoded {
				ptr := reflect.New(reflect.TypeOf(v))
				if i == legacyIdx {
					ptr.Elem().Set(reflect.MakeSlice(reflect.TypeOf(v), 0, 0))
				} else {
					ptr.Elem().Set(reflect.ValueOf(v))
				}
				scanPtrs[i] = ptr.Interface()
			}

			got, err := layout.Project(scanPtrs)
			if err != nil {
				t.Fatalf("Project() with legacy empty %s column error = %v", columnName, err)
			}
			if len(got.Runners) != 2 {
				t.Fatalf("len(got.Runners) = %d, want 2", len(got.Runners))
			}
			for i, entry := range got.Runners {
				if entry.Runner.DisplayName != want.Runners[i].Runner.DisplayName || entry.Runner.CheckOnly || entry.Runner.AntigravityHome != "" {
					t.Fatalf("runner[%d] = {DisplayName:%q CheckOnly:%v AntigravityHome:%q}, want {DisplayName:%q CheckOnly:false AntigravityHome:\"\"}", i, entry.Runner.DisplayName, entry.Runner.CheckOnly, entry.Runner.AntigravityHome, want.Runners[i].Runner.DisplayName)
				}
			}
			if got.Runners[0].LocalChecks == nil || !reflect.DeepEqual(got.Runners[0].LocalChecks.BackendSignIn, want.Runners[0].LocalChecks.BackendSignIn) {
				t.Fatalf("runner[0].LocalChecks = %+v, want BackendSignIn %+v", got.Runners[0].LocalChecks, want.Runners[0].LocalChecks.BackendSignIn)
			}
		})
	}
}
