package publication

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type stubAuthority struct {
	authErr     error
	checkErr    error
	checkpoints []tracker.NativeCheckpoint
}

func (s *stubAuthority) Authorize(context.Context) error { return s.authErr }
func (s *stubAuthority) ExecutionError(_ context.Context, err error) error {
	return err
}
func (s *stubAuthority) Checkpoint(_ context.Context, cp tracker.NativeCheckpoint) error {
	s.checkpoints = append(s.checkpoints, cp)
	return nil
}
func (s *stubAuthority) CheckSource(tracker.ChangeDetail, tracker.AttemptDiffRequest) error {
	return s.checkErr
}

func TestValidateReceipt(t *testing.T) {
	t.Parallel()
	headSHA := strings.Repeat("b", 40)
	change := &runner.NativeChange{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: headSHA}
	diff := &tracker.AttemptDiffRequest{HeadSHA: headSHA}
	receipt := &tracker.NativePRPublication{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: headSHA, Repository: "owner/repo"}
	ref := tracker.NativeChangeReference{ChangeID: "chg_1", VersionID: "ver_1", HeadSHA: headSHA}
	cp := &tracker.NativeCheckpoint{
		HeadSHA:        headSHA,
		ExternalEffect: "pr_create",
		EffectState:    "confirmed",
		EffectID:       receipt.EffectID("pr_create"),
		Change:         &ref,
	}

	if err := ValidateReceipt(change, nil, diff, nil); err != nil {
		t.Fatalf("nil receipt error = %v", err)
	}
	if err := ValidateReceipt(change, receipt, diff, cp); err != nil {
		t.Fatalf("valid receipt error = %v", err)
	}
	if err := ValidateReceipt(change, receipt, &tracker.AttemptDiffRequest{HeadSHA: strings.Repeat("c", 40)}, cp); err == nil {
		t.Fatal("expected error for mismatched diff head")
	}
	if err := ValidateReceipt(change, receipt, diff, nil); err == nil {
		t.Fatal("expected error for missing confirmed checkpoint")
	}
}

func TestPrepareSkipsWhenGitHubPRGateDisabled(t *testing.T) {
	t.Parallel()
	headSHA := strings.Repeat("b", 40)
	detail := tracker.ChangeDetail{
		Change: tracker.ChangeRequest{ID: "change_1", OrganizationID: "org_1", ProjectID: "prj_1", WorkItemID: "wi_1", CurrentVersion: "ver_1"},
		Versions: []tracker.ChangeVersion{
			{
				ID: "ver_1",
				ChangeVersionInput: tracker.ChangeVersionInput{
					HeadSHA:    headSHA,
					Repository: "owner/repo",
				},
				Policy: policy.Descriptor{Gates: policy.Gates{GitHubPullRequest: false}},
			},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(operatortool.ChangeResult{
			OrganizationID: "org_1",
			ProjectID:      "prj_1",
			WorkItemID:     "wi_1",
			ChangeID:       "change_1",
			Detail:         &detail,
			Read: &operatortool.ChangeRead{
				VersionID: "ver_1",
				Sections: map[string]operatortool.ChangeReadPage{
					"versions":   {Complete: true},
					"reviews":    {Complete: true},
					"checks":     {Complete: true},
					"discussion": {Complete: true},
				},
			},
		})
	}))
	t.Cleanup(server.Close)

	baseClient, err := api.New(api.Config{URL: server.URL, TokenSource: func() string { return "token" }, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	client, err := baseClient.Native("org_1", "prj_1")
	if err != nil {
		t.Fatal(err)
	}
	res, err := Prepare(t.Context(), &stubAuthority{}, State{
		Client:     client,
		Lease:      tracker.NativeLease{WorkItemID: "wi_1"},
		Data:       &tracker.NativeRunData{},
		Repository: "owner/repo",
		Diff:       func() *tracker.AttemptDiffRequest { return &tracker.AttemptDiffRequest{HeadSHA: headSHA} },
		Publish: func(context.Context, tracker.ChangeVersion, workspace.LandOptions) (workspace.GitHubPublication, error) {
			t.Fatal("Publish should not be called when GitHubPullRequest gate is false")
			return workspace.GitHubPublication{}, nil
		},
	}, &runner.NativeChange{ChangeID: "change_1", VersionID: "ver_1", HeadSHA: headSHA})
	if err != nil || res.Receipt != nil {
		t.Fatalf("Prepare() = (%+v, %v), want empty result", res, err)
	}
}
