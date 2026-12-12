package claimsource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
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
		{"local dirty checkpoint without version refuses other runner", withCheckpoint(hubrecords.ClaimSourceFacts{}, local), "machine_other", "runner_other", false, "Checkpoint attempt on source runner machine_checkpoint preserves local source; recover on source runner machine_checkpoint"},
		{"ambiguous PR creation without version allows reconciliation elsewhere", withCheckpoint(hubrecords.ClaimSourceFacts{}, &tracker.NativeCheckpoint{Storage: "local_only", Availability: "available", WorktreeState: "dirty", ExternalEffect: "pr_create", EffectState: "ambiguous"}), "machine_other", "runner_other", true, "No source is pinned to a runner"},
		{"pending push still requires recapture of an unverified version", withCheckpoint(unsourced, &tracker.NativeCheckpoint{Storage: "local_only", Availability: "available", WorktreeState: "dirty", ExternalEffect: "git_push", EffectState: "pending"}), "machine_other", "runner_other", false, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_checkpoint"},
		{"local dirty checkpoint without version admits owner", withCheckpoint(hubrecords.ClaimSourceFacts{}, local), "machine_checkpoint", "runner_checkpoint", true, "Checkpoint attempt on source runner machine_checkpoint preserves local source; recover on source runner machine_checkpoint"},
		{"git ref checkpoint", withCheckpoint(unsourced, gitRef), "machine_other", "runner_other", true, "Checkpoint refs/detent/example is in the project repository; any eligible runner restores it"},
		{"verified Hub source", withCheckpoint(stored, missing), "machine_other", "runner_other", true, "Verified Change source is stored on the Hub; any eligible runner restores it"},
		{"missing checkpoint allows any runner", withCheckpoint(unsourced, missing), "machine_other", "runner_other", true, "No usable local checkpoint; any eligible runner resumes from durable source"},
		{"inaccessible checkpoint allows any runner", withCheckpoint(hubrecords.ClaimSourceFacts{}, &tracker.NativeCheckpoint{Storage: "local_only", Availability: "inaccessible", WorktreeState: "dirty"}), "machine_other", "runner_other", true, "No usable local checkpoint; any eligible runner resumes from durable source"},
		{"customer store refuses", withCheckpoint(hubrecords.ClaimSourceFacts{}, customer), "machine_checkpoint", "runner_checkpoint", false, "Checkpoint attempt on source runner machine_checkpoint is available; restore and verify source before recovery"},
		{"unverified version admits checkpoint runner", withCheckpoint(unsourced, local), "machine_checkpoint", "runner_checkpoint", true, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_checkpoint"},
		{"unverified version refuses other runner on source machine", withCheckpoint(unsourced, local), "machine_checkpoint", "runner_other", false, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_checkpoint"},
		{"unverified version without checkpoint uses version attempt", unsourced, "machine_source", "runner_source", true, "Change change version version has no verified Hub source; recapture the exact head on source runner machine_source"},
		{"unreadable checkpoint without version allows any runner", hubrecords.ClaimSourceFacts{AttemptID: "attempt", CheckpointMachine: "machine_checkpoint", CheckpointUnreadable: true}, "machine_other", "runner_other", true, "No usable local checkpoint; any eligible runner resumes from durable source"},
		{"unreadable checkpoint with unverified version allows any runner", func() hubrecords.ClaimSourceFacts {
			f := unsourced
			f.AttemptID, f.CheckpointMachine, f.CheckpointUnreadable = "attempt", "machine_checkpoint", true
			return f
		}(), "machine_checkpoint", "runner_checkpoint", true, "No usable local checkpoint; any eligible runner resumes from durable source"},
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
	writer tenantstore.Writer
}

func (f durableSourceFakeRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(f.reader)
}

func (f durableSourceFakeRepo) WriteTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Writer) error) error {
	return fn(f.writer)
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

type corruptBundleReader struct {
	durableSourceFakeReader
	leasestore.CheckpointAttemptReader
	hubrecords.AttemptArchiveReader
	attempt     leasestore.Attempt
	lease       leasestore.Lease
	runner      string
	archives    map[string]artifactstore.ArchiveObject
	invalidated map[string]bool
}

type corruptBundleWriter struct {
	tenantstore.Writer
	invalidated map[string]bool
}

func (r corruptBundleReader) IsVersionSourceInvalidated(_ context.Context, changeID, versionID string) (bool, error) {
	return r.invalidated[changeID+":"+versionID], nil
}

func (w corruptBundleWriter) SetVersionSourceInvalidated(_ context.Context, changeID, versionID string, invalidated bool, _ time.Time) error {
	w.invalidated[changeID+":"+versionID] = invalidated
	return nil
}

func (r corruptBundleReader) ArchiveObjectByKey(_ context.Context, key string) (artifactstore.ArchiveObject, error) {
	if obj, ok := r.archives[key]; ok {
		return obj, nil
	}
	return artifactstore.ArchiveObject{}, corestore.ErrNotFound
}

func (r corruptBundleReader) Attempt(context.Context, string) (leasestore.Attempt, error) {
	return r.attempt, nil
}

func (r corruptBundleReader) SourceCheckpointAttempt(context.Context, int64) (leasestore.Attempt, error) {
	return r.attempt, nil
}

func (r corruptBundleReader) Lease(context.Context, string) (leasestore.Lease, error) {
	return r.lease, nil
}

func (r corruptBundleReader) RunnerForLease(context.Context, string) (runnerstore.Identity, error) {
	return runnerstore.Identity{RunnerID: r.runner}, nil
}

func (r corruptBundleReader) LatestRunEvent(context.Context, tracker.ProjectID, string) (eventstore.Event, error) {
	return eventstore.Event{}, nil
}

type missingBundleDetailStore struct {
	attachment.DetailStore
	payloadKey string
	payload    []byte
}

func (s missingBundleDetailStore) ReadDetail(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Key == s.payloadKey {
		return s.payload, nil
	}
	return nil, artifact.ErrMissing
}

func TestReadCorruptDurableBundleFallsBackToLocalCheckpoint(t *testing.T) {
	t.Parallel()
	versionID := "ver_corrupt"
	org := tracker.OrganizationID("org_example")
	project := tracker.ProjectID("prj_example")
	var encoder attachment.ArchiveEncoder
	bundleRef, _, err := encoder.Prepare(string(org), 1, bytes.NewReader([]byte("real-bundle-bytes")))
	if err != nil {
		t.Fatal(err)
	}
	verJSON, err := json.Marshal(tracker.ChangeVersion{
		ID:       versionID,
		ChangeID: "chg_1",
		ChangeVersionInput: tracker.ChangeVersionInput{
			Source: &tracker.ChangeSource{Format: "git_bundle", BundleSHA256: bundleRef.SHA256, Bytes: bundleRef.UncompressedSize},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	payloadRef, _, err := encoder.Prepare(string(org), 1, bytes.NewReader(verJSON))
	if err != nil {
		t.Fatal(err)
	}
	checkpointRef, _, err := encoder.Prepare(string(org), 1, bytes.NewReader([]byte(`{"schema":1}`)))
	if err != nil {
		t.Fatal(err)
	}
	checkpointKey := checkpointRef.Key
	preservesTrue := true
	versionRow := eventstore.Version{
		OrganizationID:      org,
		ID:                  versionID,
		ChangeID:            "chg_1",
		AttemptID:           "att_1",
		PayloadObjectKey:    payloadRef.Key,
		PayloadSHA256:       payloadRef.SHA256,
		PayloadBytes:        payloadRef.CompressedSize,
		PayloadContentBytes: payloadRef.UncompressedSize,
		SourceObjectKey:     bundleRef.Key,
		SourceSHA256:        bundleRef.SHA256,
		SourceBytes:         bundleRef.CompressedSize,
		SourceContentBytes:  bundleRef.UncompressedSize,
	}
	reader := corruptBundleReader{
		durableSourceFakeReader: durableSourceFakeReader{
			change:  eventstore.Change{ID: "chg_1", CurrentVersionID: &versionID},
			version: versionRow,
		},
		attempt: leasestore.Attempt{ID: "att_1", OrganizationID: org, IssueID: 7, LeaseID: "lease_1", PayloadObjectKey: checkpointRef.Key, CheckpointObjectKey: &checkpointKey, CheckpointPreservesSource: &preservesTrue},
		lease:   leasestore.Lease{LeaseID: "lease_1", MachineID: "machine_owner"},
		runner:  "runner_owner",
		archives: map[string]artifactstore.ArchiveObject{
			checkpointRef.Key: {OrganizationID: org, Reference: checkpointRef},
		},
		invalidated: make(map[string]bool),
	}
	details := missingBundleDetailStore{payloadKey: payloadRef.Key, payload: verJSON}
	deps := Deps{
		Repository: durableSourceFakeRepo{reader: reader, writer: corruptBundleWriter{invalidated: reader.invalidated}},
		Details:    details,
		Checkpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
			return &tracker.NativeCheckpoint{Storage: "local_only", Availability: "available", WorktreeState: "dirty"}, nil
		},
	}
	stored, err := VerifyAndReconcileVersionSource(t.Context(), deps, org, versionRow, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("VerifyAndReconcileVersionSource() error = %v", err)
	}
	if stored {
		t.Fatal("VerifyAndReconcileVersionSource() reported missing bundle stored")
	}
	facts, err := Read(t.Context(), deps, org, project, corestore.WorkItem{ID: 7, NativeID: "wi_1"})
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if facts.VersionStored {
		t.Fatal("Read() marked invalidated bundle as VersionStored=true")
	}
	if allowed, _ := Allowed(facts, "machine_owner", "runner_owner"); !allowed {
		t.Fatal("Allowed() refused original owner with usable local checkpoint")
	}
	if allowed, _ := Allowed(facts, "machine_other", "runner_other"); allowed {
		t.Fatal("Allowed() admitted unrelated runner when referenced bundle was invalidated")
	}
	staleFacts := hubrecords.ClaimSourceFacts{Loaded: true, ChangeID: "chg_1", VersionID: versionID, VersionStored: true}
	if _, err := Refusal(t.Context(), reader, project, corestore.WorkItem{ID: 7, NativeID: "wi_1"}, staleFacts, "machine_other", "runner_other"); !errors.Is(err, corestore.ErrRevisionConflict) {
		t.Fatalf("Refusal() with stale VersionStored after concurrent invalidation error = %v, want ErrRevisionConflict", err)
	}
}

type countingDetailStore struct {
	attachment.DetailStore
	reads int
}

func (c *countingDetailStore) ReadDetail(context.Context, string, attachment.ArchiveReference) ([]byte, error) {
	c.reads++
	return nil, errors.New("unexpected object-store read on claim poll")
}

func TestReadDurableHubSourceZeroBundleReadsOnRepeatedClaims(t *testing.T) {
	t.Parallel()
	versionID := "ver_zero_reads"
	org := tracker.OrganizationID("org_zero_reads")
	project := tracker.ProjectID("prj_zero_reads")
	counter := &countingDetailStore{}
	deps := Deps{
		Repository: durableSourceFakeRepo{reader: durableSourceFakeReader{
			change: eventstore.Change{ID: "chg_zr", CurrentVersionID: &versionID},
			version: eventstore.Version{
				OrganizationID:     org,
				ID:                 versionID,
				ChangeID:           "chg_zr",
				SourceObjectKey:    "org_zero_reads/bundle",
				SourceSHA256:       "3333333333333333333333333333333333333333333333333333333333333333",
				SourceBytes:        128,
				SourceContentBytes: 256,
			},
		}},
		Details: counter,
	}
	for range 5 {
		facts, err := Read(t.Context(), deps, org, project, corestore.WorkItem{ID: 9, NativeID: "wi_9"})
		if err != nil {
			t.Fatalf("Read() error = %v", err)
		}
		if !facts.VersionStored {
			t.Fatal("Read() did not mark durable published version stored")
		}
	}
	if counter.reads != 0 {
		t.Fatalf("repeated claim reads performed %d bundle object reads, want 0", counter.reads)
	}
}
