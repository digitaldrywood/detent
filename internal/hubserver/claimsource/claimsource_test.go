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
	}
	facts, err := Read(t.Context(), deps, org, project, corestore.WorkItem{ID: 7, NativeID: "wi_1"})
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if !facts.VersionStored {
		t.Fatalf("Read() facts = %+v, want VersionStored=true with no machine affinity", facts)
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

func TestReadCorruptDurableBundleAllowsExactSourceRecovery(t *testing.T) {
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
	staleFacts := hubrecords.ClaimSourceFacts{Loaded: true, ChangeID: "chg_1", VersionID: versionID, VersionStored: true}
	if _, err := Refusal(t.Context(), reader, project, corestore.WorkItem{ID: 7, NativeID: "wi_1"}, staleFacts, "machine_other", "runner_other"); err != nil {
		t.Fatalf("claim with invalidated bundle metadata: %v", err)
	}
	staleFacts.VersionID = "old_version"
	if _, err := Refusal(t.Context(), reader, project, corestore.WorkItem{ID: 7, NativeID: "wi_1"}, staleFacts, "machine_other", "runner_other"); !errors.Is(err, corestore.ErrRevisionConflict) {
		t.Fatalf("claim with superseded version: %v", err)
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
