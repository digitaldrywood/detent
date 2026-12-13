package policyauthority_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { hubtest.Main(m) }

type integrationUpdate struct {
	tracker.Mutation
	States            *[]tracker.NativeState `json:"states,omitempty"`
	WorkflowMarkdown  *string                `json:"workflow_markdown,omitempty"`
	ExpectedRevision  tracker.Revision       `json:"expected_revision,string"`
	Intake            string                 `json:"intake"`
	Projection        string                 `json:"projection"`
	RepositoryEnabled bool                   `json:"repository_enabled"`
}

func updateProject(t *testing.T, p hubfixture.Native, update func(*projectstore.Record)) {
	t.Helper()
	if err := p.Hub.Repository.WriteTenant(t.Context(), p.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), p.Project.ID)
		if err != nil {
			return err
		}
		update(&project)
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func saveGuidance(t *testing.T, p hubfixture.Native, markdown string) {
	t.Helper()
	raw, err := json.Marshal(markdown)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := eventstore.NewContent(p.Hub.Config.RunDetails).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: p.Project.OrganizationID}, raw)
	if err != nil {
		t.Fatal(err)
	}
	updateProject(t, p, func(project *projectstore.Record) {
		project.Settings.WorkflowKey, project.Settings.WorkflowSHA256, project.Settings.WorkflowBytes, project.Settings.WorkflowContentBytes = ref.PayloadObjectKey, ref.PayloadSHA256, ref.PayloadBytes, ref.PayloadContentBytes
	})
}

func seedPolicy(t *testing.T, p hubfixture.Native) {
	t.Helper()
	hubtest.Policy(t, p.Hub.Repository, p.Hub.Config.RunDetails, p.Project, hubtest.PolicyOptions{Now: p.Hub.Now()})
}

func readApproval(t *testing.T, p hubfixture.Native) (policy.Approval, policystore.Revision) {
	t.Helper()
	var revision policystore.Revision
	err := p.Hub.Repository.ReadTenant(t.Context(), p.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		revision, err = r.ProjectPolicy(t.Context(), p.Project.ID)
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) {
		return policy.Approval{}, policystore.Revision{}
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, err := eventstore.NewContent(p.Hub.Config.RunDetails).Receipt(t.Context(), eventstore.Receipt{OrganizationID: p.Project.OrganizationID, PayloadObjectKey: revision.PayloadObjectKey, PayloadSHA256: revision.PayloadSHA256, PayloadBytes: revision.PayloadBytes, PayloadContentBytes: revision.PayloadContentBytes})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := hubrecords.DecodeResolvedProjectPolicy(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return policy.Approval{Policy: resolved.Descriptor(), ApprovedBy: revision.ApprovedBy, ApprovedAt: hubapi.FormatHubTime(revision.ApprovedAt)}, revision
}

func readProject(t *testing.T, p hubfixture.Native) projectstore.Record {
	t.Helper()
	var project projectstore.Record
	if err := p.Hub.Repository.ReadTenant(t.Context(), p.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		project, err = r.ProjectRecord(t.Context(), p.Project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return project
}

func requireClaimRefusedWithoutLease(t *testing.T, p hubfixture.Native, token string, claim tracker.NativeClaim, status int, code string) {
	t.Helper()
	hubfixture.RequireCode(t, p.Hub.Request(t, http.MethodPost, p.Base+"/claims", token, claim), status, code)
	var leases int
	if err := p.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM leases l JOIN issues i ON i.organization_id=l.organization_id AND i.id=l.issue_id WHERE l.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3 AND l.released_at IS NULL", p.Project.OrganizationID, p.Project.ID, claim.WorkItemID).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("refused claim for policy %s left %d active leases: %v", claim.PolicyID, leases, err)
	}
}
