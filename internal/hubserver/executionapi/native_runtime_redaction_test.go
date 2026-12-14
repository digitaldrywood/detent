package executionapi

import (
	"testing"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRedactRuntimeProviderAccountLabelsByRole(t *testing.T) {
	t.Parallel()
	hosted := &auth.HostedIdentity{Subject: "user_1"}
	makeEvidence := func() tracker.NativeRuntimeEvidence {
		return tracker.NativeRuntimeEvidence{
			CurrentLease: &tracker.NativeLease{
				ProviderReservation: &providercapacity.Reservation{
					Report: providercapacity.Report{
						Provider:     "openai",
						Backend:      "codex",
						AccountAlias: "work",
						AccountLabel: "operator@example.com",
					},
				},
			},
			Capacity: []tracker.NativeRuntimeCapacity{{
				RunnerID: "runner_1",
				ProviderCapacity: []providercapacity.View{{
					Report: providercapacity.Report{
						Provider:     "anthropic",
						Backend:      "claude",
						AccountAlias: "work",
						AccountLabel: "operator@example.com",
					},
					State: "available",
				}},
			}},
		}
	}
	for _, tc := range []struct {
		name       string
		credential hubapi.APICredential
		wantLabel  string
	}{
		{name: "local admin", credential: hubapi.APICredential{Scope: hubapi.APIScopeAdmin}, wantLabel: "operator@example.com"},
		{name: "runner worker key", credential: hubapi.APICredential{Scope: hubapi.APIScopeWorker, Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: "runner_1"}}}, wantLabel: ""},
		{name: "hosted owner", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "owner"}, wantLabel: "operator@example.com"},
		{name: "hosted admin", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "admin"}, wantLabel: "operator@example.com"},
		{name: "hosted member", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "member"}, wantLabel: ""},
		{name: "hosted viewer", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "viewer"}, wantLabel: ""},
		{name: "hosted reporter", credential: hubapi.APICredential{Hosted: hosted, HostedRole: "reporter"}, wantLabel: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evidence := makeEvidence()
			if !hubscope.CanViewProviderAccountLabels(tc.credential) {
				redactRuntimeProviderAccountLabels(&evidence)
			}
			if got := evidence.CurrentLease.ProviderReservation.Report.AccountLabel; got != tc.wantLabel {
				t.Fatalf("reservation AccountLabel = %q, want %q", got, tc.wantLabel)
			}
			if got := evidence.Capacity[0].ProviderCapacity[0].AccountLabel; got != tc.wantLabel {
				t.Fatalf("capacity AccountLabel = %q, want %q", got, tc.wantLabel)
			}
		})
	}
}
