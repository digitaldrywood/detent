package nativechange

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReleaseDeliveryLandingTarget(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ordinary source", "release delivery", "stale association", "stale base", "unreviewed delivery"} {
		t.Run(name, func(t *testing.T) {
			version := tracker.ChangeVersion{ID: "version_release", ChangeID: "change_release", ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), Repository: "https://github.com/example-org/example-project", External: &tracker.ChangeExternalReference{Provider: "github", ID: "7", URL: "https://github.com/example-org/example-project/pull/7"}}}
			version.Policy.Gates.SecurityAudit = true
			change := tracker.ChangeRequest{ID: version.ChangeID, OrganizationID: "org_example", ProjectID: "prj_example", WorkItemID: "wi_delivery", CurrentVersion: version.ID}
			detail := tracker.ChangeDetail{Change: change, Versions: []tracker.ChangeVersion{version}, Summary: tracker.ChangeSummary{Status: "reviewed"}}
			if name == "unreviewed delivery" {
				detail.Summary.Status = "pending_review"
			}
			client, err := newTestClient(t, Config{URL: "https://hub.example", TokenSource: func() string { return "token" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(request *http.Request) (*http.Response, error) {
				var value any
				switch {
				case strings.HasSuffix(request.URL.Path, "/projects/prj_example"):
					value = tracker.NativeProject{OrganizationID: change.OrganizationID, ID: change.ProjectID, Repository: strings.TrimPrefix(version.Repository, "https://github.com/"), CloneURL: version.Repository + ".git"}
				case strings.HasSuffix(request.URL.Path, "/changes"):
					value = []tracker.ChangeRequest{change}
				default:
					sections := map[string]operatortool.ChangeReadPage{}
					for _, section := range []string{"versions", "reviews", "checks", "discussion"} {
						sections[section] = operatortool.ChangeReadPage{Complete: true}
					}
					value = operatortool.ChangeResult{OrganizationID: "org_example", ProjectID: "prj_example", WorkItemID: "wi_delivery", Detail: &detail, Read: &operatortool.ChangeRead{VersionID: version.ID, Sections: sections}}
				}
				raw, err := json.Marshal(value)
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})}})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{WorkItemID: "wi_delivery"}}
			if name != "ordinary source" {
				issue.ReleaseDelivery = &tracker.ReleaseDelivery{ReleasePickInput: tracker.ReleasePickInput{SourceIssueID: "wi_source", SourceChangeID: "change_source", SourceMergeSHA: strings.Repeat("d", 40), Repository: version.Repository, PRNumber: 7, HeadRef: "pick/fix", HeadSHA: version.HeadSHA, BaseRef: "release/v1.2", BaseSHA: version.BaseSHA}, ChangeID: change.ID, VersionID: version.ID}
			}
			if name == "stale association" {
				issue.ReleaseDelivery.HeadSHA = strings.Repeat("c", 40)
			}
			if name == "stale base" {
				issue.ReleaseDelivery.BaseSHA = strings.Repeat("c", 40)
			}
			converted := issueFromNative(issue)
			if name == "release delivery" {
				for _, want := range []string{"wi_source", "change_source", issue.ReleaseDelivery.SourceMergeSHA, "required acceptance scope", "does not establish graph coverage", "unverified required scope requires Rework"} {
					if !strings.Contains(converted.Description, want) {
						t.Fatalf("delivery review lost source scope %q: %s", want, converted.Description)
					}
				}
				if strings.Contains(converted.Description, "requires its own current-head security audit") {
					t.Fatalf("delivery review still mandates hard-coded security audit: %s", converted.Description)
				}
			}
			if name == "release delivery" && (converted.PullRequest == nil || converted.PullRequest.BaseRef != "release/v1.2" || converted.PullRequest.HeadSHA != version.HeadSHA || converted.BranchName != "pick/fix" || converted.PRRepository != version.Repository) {
				t.Fatalf("runner issue lost release identity: %+v", converted)
			}
			if name == "ordinary source" && converted.PullRequest != nil {
				t.Fatal("ordinary issue received a release override")
			}
			execution := &nativeExecution{claim: nativeClaim{source: fixtureConnector(native), lease: tracker.NativeLease{WorkItemID: issue.WorkItemID}, recovery: tracker.NativeRecovery{Issue: issue}}}
			target, err := execution.LandingTarget(t.Context())
			if name == "stale association" || name == "stale base" || name == "unreviewed delivery" {
				if !errors.Is(err, runner.ErrLandingNotReviewed) {
					t.Fatalf("unsafe landing target=%+v error=%v", target, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expected := ""
			if name == "release delivery" {
				expected = "release/v1.2"
			}
			if name == "release delivery" && target.SourceMergeSHA != strings.Repeat("d", 40) {
				t.Fatalf("landing lost source provenance: %+v", target)
			}
			if target.GitHubPullRequest != (name == "release delivery") || target.SecurityAudit || target.BaseRef != expected || target.HeadSHA != version.HeadSHA || target.External == nil || target.External.ID != "7" {
				t.Fatalf("landing target=%+v", target)
			}
		})
	}
}
