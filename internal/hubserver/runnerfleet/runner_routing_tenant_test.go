package runnerfleet

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubLeaseValidationRepo struct {
	tenantstore.Repository
	reader *stubLeaseValidationReader
}

func (r stubLeaseValidationRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(r.reader)
}

type stubLeaseValidationReader struct {
	tenantstore.Reader
	credential       accessstore.Credential
	lease            leasestore.Lease
	project          corestore.Project
	item             corestore.WorkItem
	identity         runnerstore.Identity
	leasePolicy      policystore.LeasePolicy
	policyRevision   policystore.Revision
	policyReads      int
	projectPolicyErr error
}

func (r *stubLeaseValidationReader) AccessCredential(_ context.Context, _ string) (accessstore.Credential, error) {
	return r.credential, nil
}
func (r *stubLeaseValidationReader) Lease(_ context.Context, _ string) (leasestore.Lease, error) {
	return r.lease, nil
}
func (r *stubLeaseValidationReader) Project(_ context.Context, _ tracker.ProjectID) (corestore.Project, error) {
	return r.project, nil
}
func (r *stubLeaseValidationReader) WorkItemByID(_ context.Context, _ tracker.ProjectID, _ int64) (corestore.WorkItem, error) {
	return r.item, nil
}
func (r *stubLeaseValidationReader) RunnerForLease(_ context.Context, _ string) (runnerstore.Identity, error) {
	return r.identity, nil
}
func (r *stubLeaseValidationReader) LeasePolicy(_ context.Context, _ tracker.LeaseID) (policystore.LeasePolicy, error) {
	return r.leasePolicy, nil
}
func (r *stubLeaseValidationReader) ProjectPolicyRevision(_ context.Context, _ tracker.ProjectID, _ string) (policystore.Revision, error) {
	r.policyReads++
	if r.projectPolicyErr != nil {
		return policystore.Revision{}, r.projectPolicyErr
	}
	return r.policyRevision, nil
}
func (r *stubLeaseValidationReader) RunnerProjects(_ context.Context, _ string, _ int) ([]tracker.ProjectID, error) {
	return []tracker.ProjectID{r.project.ID}, nil
}

type stubPolicyDetails struct {
	data map[string][]byte
}

func (s *stubPolicyDetails) StoreDetail(_ context.Context, org string, data []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(org, 1, bytes.NewReader(data))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	if s.data == nil {
		s.data = map[string][]byte{}
	}
	s.data[ref.Key] = append([]byte(nil), data...)
	return ref, nil
}

func (s *stubPolicyDetails) ReadDetail(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	raw, ok := s.data[ref.Key]
	if !ok {
		return nil, corestore.ErrNotFound
	}
	return append([]byte(nil), raw...), nil
}

func TestValidateRunnerLeaseTenantSkipsPolicyLookupWhenSelectorPinned(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const (
		orgID     tracker.OrganizationID = "org_example"
		projectID tracker.ProjectID      = "prj_example"
		leaseID   tracker.LeaseID        = "lease_1"
		runnerID                         = "runner_1"
		machineID tracker.MachineID      = "machine_1"
		tokenID                          = "tok_1"
	)
	hash := apikey.HashToken("example-secret")
	descriptor := policy.Descriptor{ID: "pol_1", Requirements: policy.Requirements{RequiredTags: []string{"linux"}}}
	details := &stubPolicyDetails{}
	prepared, err := eventstore.NewContent(details).PrepareProjectPolicy(t.Context(), orgID, descriptor)
	if err != nil {
		t.Fatalf("prepare policy: %v", err)
	}
	prepared.ProjectID = projectID

	tests := []struct {
		name            string
		selector        *policy.Requirements
		runnerTags      []string
		wantPolicyReads int
		wantErrCode     string
	}{
		{
			name:            "pinned selector skips policy_revisions lookup",
			selector:        &policy.Requirements{RequiredTags: []string{"linux"}},
			runnerTags:      []string{"linux"},
			wantPolicyReads: 0,
		},
		{
			name:            "pinned selector still enforces mismatch without policy_revisions lookup",
			selector:        &policy.Requirements{RequiredTags: []string{"gpu"}},
			runnerTags:      []string{"linux"},
			wantPolicyReads: 0,
			wantErrCode:     "selector_no_match",
		},
		{
			name:            "legacy lease without pinned selector loads policy_revisions",
			selector:        nil,
			runnerTags:      []string{"linux"},
			wantPolicyReads: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			expires := now.Add(time.Hour)
			reader := &stubLeaseValidationReader{
				credential: accessstore.Credential{
					OrganizationID: orgID, ID: tokenID, Hash: hash, Scope: string(hubapi.APIScopeWorker),
					Kind: "service", CreatedAt: now.Add(-time.Minute), ExpiresAt: &expires,
				},
				lease: leasestore.Lease{
					OrganizationID: orgID, LeaseID: string(leaseID), IssueID: 42,
					MachineID: string(machineID), FencingToken: 7, ExpiresAt: expires,
				},
				project: corestore.Project{OrganizationID: orgID, ID: projectID},
				item:    corestore.WorkItem{OrganizationID: orgID, ProjectID: projectID, ID: 42},
				identity: runnerstore.Identity{
					OrganizationID: orgID, RunnerID: runnerID, MachineID: machineID, TokenID: tokenID,
					Scope: "organization", State: "active", Tags: tt.runnerTags,
					Operations: []string{runnerauth.Read, runnerauth.Claim}, ExpiresAt: expires,
				},
				leasePolicy: policystore.LeasePolicy{
					OrganizationID: orgID, ProjectID: projectID, LeaseID: leaseID,
					PolicyID: descriptor.ID, Selector: tt.selector,
				},
				policyRevision: prepared,
			}
			deps := RoutingDeps{
				Repository: stubLeaseValidationRepo{reader: reader},
				Now:        func() time.Time { return now },
				Details:    func() attachment.DetailStore { return details },
			}
			scope := hubscope.NativeScope{
				Organization: orgID,
				Project:      projectID,
				Credential: hubapi.APICredential{
					ID: tokenID, Hash: hash, Scope: hubapi.APIScopeWorker,
					Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: runnerID, MachineID: machineID}, OrganizationID: orgID},
				},
			}
			_, err := deps.ValidateRunnerLeaseTenant(t.Context(), scope, leaseID, 7)
			if tt.wantErrCode == "" {
				if err != nil {
					t.Fatalf("ValidateRunnerLeaseTenant() error = %v, want nil", err)
				}
			} else {
				var native *hubapi.NativeError
				if !errors.As(err, &native) || native.Code != tt.wantErrCode {
					t.Fatalf("ValidateRunnerLeaseTenant() error = %v, want code %q", err, tt.wantErrCode)
				}
			}
			if reader.policyReads != tt.wantPolicyReads {
				t.Fatalf("ProjectPolicyRevision calls = %d, want %d", reader.policyReads, tt.wantPolicyReads)
			}
		})
	}
}
