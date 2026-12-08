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
			{Runner: runnerauth.Runner{Routing: runnerauth.Routing{DisplayName: "Runner A"}}},
			{Runner: runnerauth.Runner{Routing: runnerauth.Routing{DisplayName: "Runner B"}}},
		},
	}

	encoded := layout.Values(want)

	checkOnlyIdx := -1
	for i, col := range layout.Columns {
		if col.Name == "page_runners_item_runner_check_only" {
			checkOnlyIdx = i
			break
		}
	}
	if checkOnlyIdx < 0 {
		t.Fatal("page_runners_item_runner_check_only column not found in layout")
	}

	scanPtrs := make([]any, len(encoded))
	for i, v := range encoded {
		ptr := reflect.New(reflect.TypeOf(v))
		if i == checkOnlyIdx {
			ptr.Elem().Set(reflect.MakeSlice(reflect.TypeOf(v), 0, 0))
		} else {
			ptr.Elem().Set(reflect.ValueOf(v))
		}
		scanPtrs[i] = ptr.Interface()
	}

	got, err := layout.Project(scanPtrs)
	if err != nil {
		t.Fatalf("Project() with legacy empty check_only column error = %v", err)
	}
	if len(got.Runners) != 2 {
		t.Fatalf("len(got.Runners) = %d, want 2", len(got.Runners))
	}
	for i, entry := range got.Runners {
		if entry.Runner.DisplayName != want.Runners[i].Runner.DisplayName || entry.Runner.CheckOnly {
			t.Fatalf("runner[%d] = {DisplayName:%q CheckOnly:%v}, want {DisplayName:%q CheckOnly:false}", i, entry.Runner.DisplayName, entry.Runner.CheckOnly, want.Runners[i].Runner.DisplayName)
		}
	}
}
