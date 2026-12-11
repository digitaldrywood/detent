package claimsource

import (
	"context"
	"errors"
	"testing"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAllowedFollowsDevelopSourceRule(t *testing.T) {
	t.Parallel()
	local := &tracker.NativeCheckpoint{Storage: "local_only", Availability: "available", WorktreeState: "dirty", Resume: "resume_session"}
	gitRef := &tracker.NativeCheckpoint{Storage: "git_ref", Ref: "refs/detent/example", CommitSHA: "commit", TreeSHA: "tree", Availability: "missing"}
	missing := &tracker.NativeCheckpoint{Storage: "local_only", Availability: "missing", WorktreeState: "dirty"}
	customer := &tracker.NativeCheckpoint{Storage: "customer_store", Availability: "available", WorktreeState: "dirty"}
	unsourced := hubrecords.ClaimSourceFacts{ChangeID: "change", VersionID: "version", VersionMachine: "machine_source", VersionRunner: "runner_source"}
	withCheckpoint := func(facts hubrecords.ClaimSourceFacts, checkpoint *tracker.NativeCheckpoint) hubrecords.ClaimSourceFacts {
		facts.AttemptID, facts.Checkpoint, facts.CheckpointMachine, facts.CheckpointRunner = "attempt", checkpoint, "machine_checkpoint", "runner_checkpoint"
		return facts
	}
	stored := unsourced
	stored.VersionStored = true
	for _, test := range []struct {
		name            string
		facts           hubrecords.ClaimSourceFacts
		machine, runner string
		allowed         bool
		reason          string
	}{
		{"no pinned source", hubrecords.ClaimSourceFacts{}, "machine_other", "runner_other", true, "No source is pinned to a runner"},
		{"local checkpoint without version", withCheckpoint(hubrecords.ClaimSourceFacts{}, local), "machine_other", "runner_other", true, "No source is pinned to a runner"},
		{"git ref checkpoint", withCheckpoint(unsourced, gitRef), "machine_other", "runner_other", true, "Checkpoint refs/detent/example is in the project repository; any eligible runner restores it"},
		{"verified Hub source", withCheckpoint(stored, missing), "machine_other", "runner_other", true, "Verified Change source is stored on the Hub; any eligible runner restores it"},
		{"missing checkpoint refuses source runner", withCheckpoint(unsourced, missing), "machine_checkpoint", "runner_checkpoint", false, "Checkpoint attempt on source runner machine_checkpoint is missing; restore and verify source before recovery"},
		{"customer store refuses", withCheckpoint(hubrecords.ClaimSourceFacts{}, customer), "machine_checkpoint", "runner_checkpoint", false, "Checkpoint attempt on source runner machine_checkpoint is available; restore and verify source before recovery"},
		{"unverified version admits checkpoint runner", withCheckpoint(unsourced, local), "machine_checkpoint", "runner_checkpoint", true, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_checkpoint"},
		{"unverified version refuses other runner on source machine", withCheckpoint(unsourced, local), "machine_checkpoint", "runner_other", false, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_checkpoint"},
		{"unverified version without checkpoint uses version attempt", unsourced, "machine_source", "runner_source", true, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_source"},
		{"unreadable checkpoint without version allows fresh claim", hubrecords.ClaimSourceFacts{AttemptID: "attempt", CheckpointMachine: "machine_checkpoint", CheckpointUnreadable: true}, "machine_other", "runner_other", true, "No source is pinned to a runner"},
		{"unreadable checkpoint with unverified version refuses every runner", func() hubrecords.ClaimSourceFacts {
			f := unsourced
			f.AttemptID, f.CheckpointMachine, f.CheckpointUnreadable = "attempt", "machine_checkpoint", true
			return f
		}(), "machine_checkpoint", "runner_checkpoint", false, "Checkpoint attempt on source runner machine_checkpoint is unreadable; restore and verify source before recovery"},
		{"unreadable checkpoint with verified Hub source", func() hubrecords.ClaimSourceFacts { f := stored; f.CheckpointUnreadable = true; return f }(), "machine_other", "runner_other", true, "Verified Change source is stored on the Hub; any eligible runner restores it"},
		{"unverified version without owner refuses", hubrecords.ClaimSourceFacts{ChangeID: "change", VersionID: "version"}, "machine_other", "runner_other", false, "Change change version version has no verified Hub source; recapture the exact head on source runner "},
	} {
		t.Run(test.name, func(t *testing.T) {
			allowed, reason := Allowed(test.facts, test.machine, test.runner)
			if allowed != test.allowed || reason != test.reason {
				t.Fatalf("Allowed = %t %q, want %t %q", allowed, reason, test.allowed, test.reason)
			}
		})
	}
}

func TestCandidateLocalSeparatesEvidenceFromOutages(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"none", nil, false},
		{"missing object", artifact.ErrMissing, true},
		{"corrupt object", errors.Join(artifact.ErrIntegrity, errors.New("decode")), true},
		{"invalid reference", attachment.ErrInvalid, true},
		{"storage outage", errors.Join(artifact.ErrIntegrity, artifact.ErrStorage), false},
		{"canceled", errors.Join(artifact.ErrMissing, context.Canceled), false},
		{"database failure", errors.New("connection reset"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := candidateLocal(test.err); got != test.want {
				t.Fatalf("candidateLocal(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

type durableSourceFakeRepo struct {
	tenantstore.Repository
	reader tenantstore.Reader
}

func (f durableSourceFakeRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(f.reader)
}

type durableSourceFakeReader struct {
	tenantstore.Reader
	change  eventstore.Change
	version eventstore.Version
}

func (f durableSourceFakeReader) IsWorkspaceWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (bool, error) {
	return false, nil
}

func (f durableSourceFakeReader) LatestChange(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (eventstore.Change, error) {
	return f.change, nil
}

func (f durableSourceFakeReader) Version(context.Context, string, string) (eventstore.Version, error) {
	return f.version, nil
}

func TestReadDurableHubSourceSkipsObjectStoreAndMachineAffinity(t *testing.T) {
	t.Parallel()
	versionID := "ver_durable"
	org := tracker.OrganizationID("org_example")
	project := tracker.ProjectID("prj_example")
	checkpointCalled := false
	deps := Deps{
		Repository: durableSourceFakeRepo{reader: durableSourceFakeReader{
			change: eventstore.Change{ID: "chg_1", CurrentVersionID: &versionID},
			version: eventstore.Version{
				OrganizationID:     org,
				ID:                 versionID,
				ChangeID:           "chg_1",
				SourceObjectKey:    "org_example/source-bundle",
				SourceSHA256:       "deadbeef",
				SourceBytes:        128,
				SourceContentBytes: 256,
			},
		}},
		Checkpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
			checkpointCalled = true
			return nil, errors.New("unexpected checkpoint object read")
		},
	}
	facts, err := Read(t.Context(), deps, org, project, corestore.WorkItem{ID: 7, NativeID: "wi_1"})
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if checkpointCalled {
		t.Fatal("Read() invoked checkpoint object reader despite durable Hub source")
	}
	if !facts.VersionStored || facts.VersionMachine != "" || facts.VersionRunner != "" {
		t.Fatalf("Read() facts = %+v, want VersionStored=true with no machine affinity", facts)
	}
	if allowed, _ := Allowed(facts, "machine_any", "runner_any"); !allowed {
		t.Fatal("Allowed() rejected unrelated runner despite durable Hub source")
	}
}
