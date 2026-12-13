package changeapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/changelanding"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestImplementationEvidenceAuthorizationAndProvenance(t *testing.T) {
	scope := hubscope.NativeScope{
		Organization: "org_example",
		Project:      "prj_example",
		Credential: hubapi.APICredential{
			Scope: hubapi.APIScopeWorker,
		},
	}
	item := tracker.NativeWorkItemID("wi_item_1")
	run := &PreparedVersionRun{
		diff: &leasestore.AttemptDiff{},
		authority: VersionRunAuthority{
			Event: tracker.NativeRunEvent{
				Data: tracker.NativeRunData{
					Identity: &tracker.NativeExecutionIdentity{Role: "rework"},
				},
			},
		},
	}
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	deletedAt := now.Add(-time.Minute)
	sha := strings.Repeat("a", 64)
	makeRecord := func(id, workItem, attemptID, caption, contentType string, deleted *time.Time) attachmentstore.Record {
		name, width, height := "evidence.png", 2, 2
		if contentType == "text/plain" {
			name, width, height = "handoff.txt", 0, 0
		}
		return attachmentstore.Record{
			OrganizationID: scope.Organization,
			Kind:           "attachment",
			Metadata: attachment.Metadata{
				ID:          id,
				ProjectID:   string(scope.Project),
				WorkItemID:  workItem,
				Name:        name,
				ContentType: contentType,
				Size:        128,
				SHA256:      sha,
				Width:       width,
				Height:      height,
				Uploader:    "tok_1",
				CreatedAt:   now,
				DeletedAt:   deleted,
			},
			EvidenceAttemptID: attemptID,
			EvidenceCaption:   caption,
		}
	}

	attExplicit := makeRecord("att_0123456789abcdef0123456789abcdef", string(item), "attempt_1", "Captured from head", "image/png", nil)
	attDeleted := makeRecord("att_1123456789abcdef0123456789abcdef", string(item), "attempt_1", "Deleted screenshot", "image/png", &deletedAt)
	attLinkedEvidence := makeRecord("att_2123456789abcdef0123456789abcdef", string(item), "attempt_0", "Prior handoff", "text/plain", nil)
	attHumanDesign := makeRecord("att_3123456789abcdef0123456789abcdef", string(item), "", "", "image/png", nil)
	attForeign := makeRecord("att_4123456789abcdef0123456789abcdef", "wi_other", "attempt_other", "Other item", "image/png", nil)

	records := map[string]attachmentstore.Record{
		attExplicit.Metadata.ID:       attExplicit,
		attDeleted.Metadata.ID:        attDeleted,
		attLinkedEvidence.Metadata.ID: attLinkedEvidence,
		attHumanDesign.Metadata.ID:    attHumanDesign,
		attForeign.Metadata.ID:        attForeign,
	}
	read := func(_ context.Context, _ tracker.ProjectID, id string) (attachmentstore.Record, error) {
		rec, ok := records[id]
		if !ok {
			return attachmentstore.Record{}, corestore.ErrNotFound
		}
		return rec, nil
	}

	t.Run("retains explicit, deleted, and markdown-linked evidence while allowing same-item human attachment in outcome", func(t *testing.T) {
		req := tracker.PublishChangeVersion{
			EvidenceAttachmentIDs: []string{attExplicit.Metadata.ID, attDeleted.Metadata.ID},
			ChangeVersionInput: tracker.ChangeVersionInput{
				Outcome: "Matches design " + attHumanDesign.Metadata.Markdown(string(scope.Organization)) + " and handoff " + attLinkedEvidence.Metadata.Markdown(string(scope.Organization)),
			},
		}
		evidenceReq, err := implementationEvidenceIDs(scope, req, run)
		if err != nil {
			t.Fatalf("implementationEvidenceIDs() error = %v", err)
		}
		got, err := readImplementationEvidence(t.Context(), scope, item, evidenceReq, read)
		if err != nil {
			t.Fatalf("readImplementationEvidence() error = %v", err)
		}
		want := []implementationEvidence{
			{
				artifact: tracker.ChangeArtifact{Kind: "artifact", URI: "attachment:" + attExplicit.Metadata.ID, SHA256: sha, Availability: "available"},
				capture:  tracker.ChangeEvidenceCapture{AttachmentID: attExplicit.Metadata.ID, AttemptID: "attempt_1", Caption: "Captured from head"},
			},
			{
				artifact: tracker.ChangeArtifact{Kind: "artifact", URI: "attachment:" + attDeleted.Metadata.ID, SHA256: sha, Availability: "missing"},
				capture:  tracker.ChangeEvidenceCapture{AttachmentID: attDeleted.Metadata.ID, AttemptID: "attempt_1", Caption: "Deleted screenshot"},
			},
			{
				artifact: tracker.ChangeArtifact{Kind: "log", URI: "attachment:" + attLinkedEvidence.Metadata.ID, SHA256: sha, Availability: "available"},
				capture:  tracker.ChangeEvidenceCapture{AttachmentID: attLinkedEvidence.Metadata.ID, AttemptID: "attempt_0", Caption: "Prior handoff"},
			},
		}
		if !slices.Equal(got.evidence, want) {
			t.Fatalf("readImplementationEvidence().evidence = %+v, want %+v", got.evidence, want)
		}
		wantRetained := []string{attExplicit.Metadata.ID, attLinkedEvidence.Metadata.ID, attHumanDesign.Metadata.ID}
		if !slices.Equal(got.retained, wantRetained) {
			t.Fatalf("readImplementationEvidence().retained = %+v, want %+v", got.retained, wantRetained)
		}
	})

	t.Run("overlapping caller artifact uses locked evidence metadata and deduplicates", func(t *testing.T) {
		forged := tracker.ChangeArtifact{
			Kind:         "artifact",
			URI:          "attachment:" + attDeleted.Metadata.ID,
			SHA256:       strings.Repeat("0", 64),
			Availability: "available",
		}
		forgedURL := tracker.ChangeArtifact{
			Kind:         "artifact",
			URI:          "/organizations/" + string(scope.Organization) + "/api/v2/projects/" + string(scope.Project) + "/attachments/" + attDeleted.Metadata.ID,
			SHA256:       strings.Repeat("0", 64),
			Availability: "available",
		}
		ordinary := tracker.ChangeArtifact{
			Kind:         "log",
			URI:          "https://example.invalid/build.log",
			SHA256:       strings.Repeat("b", 64),
			Availability: "available",
		}
		wantArtifacts := []tracker.ChangeArtifact{
			{Kind: "artifact", URI: "attachment:" + attDeleted.Metadata.ID, SHA256: sha, Availability: "missing"},
			ordinary,
		}
		wantCaptures := []tracker.ChangeEvidenceCapture{
			{AttachmentID: attDeleted.Metadata.ID, AttemptID: "attempt_1", Caption: "Deleted screenshot"},
		}
		for _, tc := range []struct {
			name      string
			artifacts []tracker.ChangeArtifact
		}{
			{
				name:      "attachment URI and project URL",
				artifacts: []tracker.ChangeArtifact{forged, forgedURL, forged, ordinary},
			},
			{
				name:      "project URL only",
				artifacts: []tracker.ChangeArtifact{forgedURL, ordinary},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := tracker.PublishChangeVersion{
					EvidenceAttachmentIDs: []string{attDeleted.Metadata.ID},
					ChangeVersionInput: tracker.ChangeVersionInput{
						Artifacts: tc.artifacts,
					},
				}
				evidenceReq, err := implementationEvidenceIDs(scope, req, run)
				if err != nil {
					t.Fatalf("implementationEvidenceIDs() error = %v", err)
				}
				evidence, err := readImplementationEvidence(t.Context(), scope, item, evidenceReq, read)
				if err != nil {
					t.Fatalf("readImplementationEvidence() error = %v", err)
				}
				remaining := nonEvidenceArtifacts(scope, req.Artifacts, evidence.evidence)
				if !slices.Equal(remaining, []tracker.ChangeArtifact{ordinary}) {
					t.Fatalf("nonEvidenceArtifacts() = %+v, want [%+v]", remaining, ordinary)
				}
				merged, captures, err := mergeImplementationEvidence(scope, req.Artifacts, evidence.evidence)
				if err != nil {
					t.Fatalf("mergeImplementationEvidence() error = %v", err)
				}
				if !slices.Equal(merged, wantArtifacts) {
					t.Fatalf("merged artifacts = %+v, want %+v", merged, wantArtifacts)
				}
				if !slices.Equal(captures, wantCaptures) {
					t.Fatalf("merged captures = %+v, want %+v", captures, wantCaptures)
				}
			})
		}
	})

	t.Run("artifact limit applies to resulting merged set", func(t *testing.T) {
		makeOrdinary := func(n int) []tracker.ChangeArtifact {
			artifacts := make([]tracker.ChangeArtifact, n)
			for i := range n {
				artifacts[i] = tracker.ChangeArtifact{
					Kind:         "log",
					URI:          fmt.Sprintf("https://example.invalid/artifact-%d.log", i),
					SHA256:       sha,
					Availability: "available",
				}
			}
			return artifacts
		}
		maxOrdinary := changerequest.MaxArtifacts - 1
		overlapping := makeOrdinary(maxOrdinary)
		overlapping[0] = tracker.ChangeArtifact{
			Kind:         "artifact",
			URI:          "attachment:" + attExplicit.Metadata.ID,
			SHA256:       sha,
			Availability: "available",
		}
		for _, tc := range []struct {
			name    string
			req     tracker.PublishChangeVersion
			wantErr bool
		}{
			{
				name: "63 ordinary artifacts with overlapping retained evidence fits",
				req: tracker.PublishChangeVersion{
					EvidenceAttachmentIDs: []string{attExplicit.Metadata.ID},
					ChangeVersionInput:    tracker.ChangeVersionInput{Artifacts: overlapping},
				},
			},
			{
				name: "63 ordinary artifacts with human attachment linked in outcome fits",
				req: tracker.PublishChangeVersion{
					ChangeVersionInput: tracker.ChangeVersionInput{
						Outcome:   "Matches " + attHumanDesign.Metadata.Markdown(string(scope.Organization)),
						Artifacts: makeOrdinary(maxOrdinary),
					},
				},
			},
			{
				name: "63 ordinary artifacts plus non-overlapping retained evidence exceeds limit",
				req: tracker.PublishChangeVersion{
					EvidenceAttachmentIDs: []string{attExplicit.Metadata.ID},
					ChangeVersionInput:    tracker.ChangeVersionInput{Artifacts: makeOrdinary(maxOrdinary)},
				},
				wantErr: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				evidenceReq, err := implementationEvidenceIDs(scope, tc.req, run)
				if err != nil {
					t.Fatalf("implementationEvidenceIDs() error = %v", err)
				}
				evidence, err := readImplementationEvidence(t.Context(), scope, item, evidenceReq, read)
				if err != nil {
					t.Fatalf("readImplementationEvidence() error = %v", err)
				}
				merged, _, err := mergeImplementationEvidence(scope, tc.req.Artifacts, evidence.evidence)
				if (err != nil) != tc.wantErr {
					t.Fatalf("mergeImplementationEvidence() err = %v, wantErr %v", err, tc.wantErr)
				}
				if !tc.wantErr && len(merged) != maxOrdinary {
					t.Fatalf("len(merged) = %d, want %d", len(merged), maxOrdinary)
				}
			})
		}
	})

	for _, tc := range []struct {
		name string
		req  tracker.PublishChangeVersion
	}{
		{
			name: "rejects explicit non-evidence attachment",
			req: tracker.PublishChangeVersion{
				EvidenceAttachmentIDs: []string{attHumanDesign.Metadata.ID},
			},
		},
		{
			name: "rejects foreign work-item attachment linked in outcome",
			req: tracker.PublishChangeVersion{
				ChangeVersionInput: tracker.ChangeVersionInput{
					Outcome: attForeign.Metadata.Markdown(string(scope.Organization)),
				},
			},
		},
		{
			name: "rejects explicit foreign work-item attachment",
			req: tracker.PublishChangeVersion{
				EvidenceAttachmentIDs: []string{attForeign.Metadata.ID},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidenceReq, err := implementationEvidenceIDs(scope, tc.req, run)
			if err != nil {
				t.Fatalf("implementationEvidenceIDs() error = %v", err)
			}
			if _, err := readImplementationEvidence(t.Context(), scope, item, evidenceReq, read); err == nil {
				t.Fatalf("readImplementationEvidence() succeeded, want rejection")
			}
		})
	}
}

func TestDescribeImplementationPreservesHumanBody(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  tracker.ChangeRequest
		version tracker.ChangeVersion
		want    string
	}{
		{
			name:    "appends rationale without replacing human description",
			change:  tracker.ChangeRequest{CurrentVersion: "ver_2", Body: "Human description"},
			version: tracker.ChangeVersion{ID: "ver_2", ChangeVersionInput: tracker.ChangeVersionInput{Outcome: "Verified rationale"}},
			want:    "Human description\n\n## Implementation outcome\n\nVerified rationale",
		},
		{
			name:    "ignores non-current version",
			change:  tracker.ChangeRequest{CurrentVersion: "ver_2", Body: "Human description"},
			version: tracker.ChangeVersion{ID: "ver_1", ChangeVersionInput: tracker.ChangeVersionInput{Outcome: "Old rationale"}},
			want:    "Human description",
		},
		{
			name:    "ignores empty outcome",
			change:  tracker.ChangeRequest{CurrentVersion: "ver_2", Body: "Human description"},
			version: tracker.ChangeVersion{ID: "ver_2"},
			want:    "Human description",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := tc.change
			describeImplementation(&change, tc.version)
			if change.Body != tc.want {
				t.Fatalf("change.Body = %q, want %q", change.Body, tc.want)
			}
		})
	}
}

type barrierEvidenceRepo struct {
	tenantstore.Repository
	writer    *barrierEvidenceWriter
	onWrite   func()
	writeRuns int
}

func (r *barrierEvidenceRepo) ReadTenant(ctx context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(r.writer)
}

func (r *barrierEvidenceRepo) WriteTenant(ctx context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Writer) error) error {
	r.writeRuns++
	if r.writeRuns == 1 && r.onWrite != nil {
		r.onWrite()
	}
	return fn(r.writer)
}

type barrierEvidenceWriter struct {
	tenantstore.Writer
	workItem    corestore.WorkItem
	attempt     leasestore.Attempt
	lease       leasestore.Lease
	event       eventstore.Event
	diff        leasestore.AttemptDiff
	change      eventstore.Change
	attachments map[string]attachmentstore.Record
	order       []string
	bound       []string
	created     *eventstore.Version
}

func (w *barrierEvidenceWriter) WorkItem(_ context.Context, _ tracker.ProjectID, _ tracker.NativeWorkItemID) (corestore.WorkItem, error) {
	return w.workItem, nil
}
func (w *barrierEvidenceWriter) Attempt(_ context.Context, _ string) (leasestore.Attempt, error) {
	return w.attempt, nil
}
func (w *barrierEvidenceWriter) Lease(_ context.Context, _ string) (leasestore.Lease, error) {
	return w.lease, nil
}
func (w *barrierEvidenceWriter) LockLease(_ context.Context, _ string) (leasestore.Lease, error) {
	return w.lease, nil
}
func (w *barrierEvidenceWriter) RunnerForLease(_ context.Context, _ string) (runnerstore.Identity, error) {
	return runnerstore.Identity{RunnerID: "runner_1", MachineID: "machine_1"}, nil
}
func (w *barrierEvidenceWriter) LatestRunEvent(_ context.Context, _ tracker.ProjectID, _ string) (eventstore.Event, error) {
	return w.event, nil
}
func (w *barrierEvidenceWriter) LatestAttemptDiff(_ context.Context, _ tracker.ProjectID, _, _ string) (leasestore.AttemptDiff, error) {
	return w.diff, nil
}
func (w *barrierEvidenceWriter) AttachmentEvidence(_ context.Context, _ tracker.ProjectID, _ tracker.NativeWorkItemID, _ string, _ int) ([]attachmentstore.Record, error) {
	out := make([]attachmentstore.Record, 0, len(w.order))
	for _, id := range w.order {
		out = append(out, w.attachments[id])
	}
	return out, nil
}
func (w *barrierEvidenceWriter) Attachment(_ context.Context, _ tracker.ProjectID, id string) (attachmentstore.Record, error) {
	rec, ok := w.attachments[id]
	if !ok {
		return attachmentstore.Record{}, corestore.ErrNotFound
	}
	return rec, nil
}
func (w *barrierEvidenceWriter) LockAttachment(ctx context.Context, p tracker.ProjectID, id string) (attachmentstore.Record, error) {
	return w.Attachment(ctx, p, id)
}
func (w *barrierEvidenceWriter) BindAttachment(_ context.Context, ref attachmentstore.Reference) error {
	w.bound = append(w.bound, ref.AttachmentID)
	return nil
}
func (w *barrierEvidenceWriter) Receipt(_ context.Context, _, _, _ string) (eventstore.Receipt, error) {
	return eventstore.Receipt{}, corestore.ErrNotFound
}
func (w *barrierEvidenceWriter) Change(_ context.Context, _ string) (eventstore.Change, error) {
	return w.change, nil
}
func (w *barrierEvidenceWriter) CreateVersion(_ context.Context, v eventstore.Version) (eventstore.Version, error) {
	copyV := v
	w.created = &copyV
	return v, nil
}
func (w *barrierEvidenceWriter) UpdateChange(_ context.Context, c eventstore.Change) (eventstore.Change, error) {
	return c, nil
}
func (w *barrierEvidenceWriter) AppendEvent(_ context.Context, e eventstore.Event) (eventstore.Event, error) {
	return e, nil
}
func (w *barrierEvidenceWriter) PutReceipt(_ context.Context, r eventstore.Receipt) (eventstore.Receipt, error) {
	return r, nil
}

type barrierAuthority struct {
	approval hubrecords.ChangeVersionApproval
}

func (a barrierAuthority) Prepare(context.Context, hubscope.NativeScope, tracker.ChangeRequest, tracker.PublishChangeVersion, time.Time) (hubrecords.ChangeVersionApproval, error) {
	return a.approval, nil
}
func (a barrierAuthority) Authorize(context.Context, tenantstore.Writer, hubscope.NativeScope, tracker.ChangeRequest, tracker.PublishChangeVersion, hubrecords.ChangeVersionApproval, time.Time) error {
	return nil
}

type memDetailStore struct {
	blobs map[string][]byte
}

func (m *memDetailStore) StoreDetail(_ context.Context, org string, raw []byte) (attachment.ArchiveReference, error) {
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	key, err := attachment.ArchiveKey(org, digest)
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	m.blobs[key] = slices.Clone(raw)
	return attachment.ArchiveReference{Key: key, SHA256: digest, CompressedSize: int64(len(raw)), UncompressedSize: int64(len(raw)), Codec: "gzip", SchemaVersion: 1, Kind: "archive", Retention: attachment.ArchiveRetention}, nil
}

func (m *memDetailStore) ReadDetail(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	raw, ok := m.blobs[ref.Key]
	if !ok {
		return nil, corestore.ErrNotFound
	}
	return slices.Clone(raw), nil
}

func TestPublishChangeVersionRetriesWhenAttemptEvidenceCommitsBeforeWrite(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	scope := hubscope.NativeScope{
		Organization: "org_example",
		Project:      "prj_example",
		Credential: hubapi.APICredential{
			ID:     "cred_1",
			Scope:  hubapi.APIScopeWorker,
			Runner: runnerauth.Identity{OrganizationID: "org_example", Binding: runnerauth.Binding{RunnerID: "runner_1", MachineID: "machine_1"}},
		},
	}
	item := tracker.NativeWorkItemID("wi_example")
	changeID := "chg_example"
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	detailStore := &memDetailStore{blobs: map[string][]byte{}}
	contentStore := eventstore.NewContent(detailStore)
	runEventRaw, err := json.Marshal(tracker.CollaborationEvent{
		ID: "evt_run_1", OrganizationID: scope.Organization, Type: "run.started", ProjectID: scope.Project, AggregateType: "issue", AggregateID: item, SchemaVersion: 1, RecordedAt: now,
		Data: tracker.CollaborationData{
			Run: &tracker.NativeRunData{
				AttemptID: "att_1", RunID: "run_1", LeaseID: "lease_1", FencingToken: 1, PolicyID: "pol_1",
				MachineID: "machine_1", SessionID: "1",
				Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	preparedEvent, err := contentStore.PrepareEvent(t.Context(), scope.Organization, runEventRaw)
	if err != nil {
		t.Fatal(err)
	}
	preparedEvent.AttemptID = "att_1"
	preparedEvent.RunID = "run_1"
	preparedEvent.ProjectID = scope.Project
	preparedEvent.WorkItemID = item
	lateAtt := attachmentstore.Record{
		OrganizationID: scope.Organization, Kind: "attachment", EvidenceAttemptID: "att_1", EvidenceCaption: "Late screenshot",
		Metadata: attachment.Metadata{
			ID: "att_0123456789abcdef0123456789abcdef", ProjectID: string(scope.Project), WorkItemID: string(item),
			Name: "late.png", ContentType: "image/png", Size: 64, SHA256: strings.Repeat("c", 64), Width: 2, Height: 2, CreatedAt: now,
		},
	}
	writer := &barrierEvidenceWriter{
		workItem:    corestore.WorkItem{ID: 7, NativeID: item},
		attempt:     leasestore.Attempt{ID: "att_1", IssueID: 7, RunID: "run_1", LeaseID: "lease_1", FencingToken: 1, Status: "running", DispatchGeneration: 1},
		lease:       leasestore.Lease{LeaseID: "lease_1", IssueID: 7, FencingToken: 1, MachineID: "machine_1", SessionID: "sess_1"},
		event:       preparedEvent,
		diff:        leasestore.AttemptDiff{OrganizationID: scope.Organization, AttemptID: "att_1", WorkItemID: item, IssueID: 7, BaseSHA: baseSHA, HeadSHA: headSHA, FileCount: 1, Producer: tracker.DiffProducer{ID: "att_1", RunnerID: "runner_1", LeaseID: "lease_1", FencingToken: 1}},
		change:      eventstore.Change{ID: changeID, Revision: 1},
		attachments: map[string]attachmentstore.Record{},
	}
	repo := &barrierEvidenceRepo{
		writer: writer,
		onWrite: func() {
			writer.attachments[lateAtt.Metadata.ID] = lateAtt
			writer.order = append(writer.order, lateAtt.Metadata.ID)
		},
	}
	desc := policy.Descriptor{ID: "pol_1"}
	reviewPolicy := tracker.ChangeReviewPolicy{PolicyID: "pol_1", RequireReview: true}
	reviewPolicy.ID = changerequest.PolicyID(reviewPolicy)
	pub := NewVersionPublication(VersionPublicationDeps{
		RunEventsAvailable: func() bool { return true },
		ValidateRunOwner:   func(context.Context, tenantstore.Reader, VersionRunAuthority) error { return nil },
		ExecutionConflict:  func(msg string) error { return errors.New(msg) },
		Repository:         repo,
		CurrentTime:        func() (time.Time, error) { return now, nil },
		Authority:          barrierAuthority{approval: hubrecords.ChangeVersionApproval{Policy: desc, ReviewPolicy: reviewPolicy}},
		ValidateVersionAttachments: func(context.Context, tenantstore.Reader, hubscope.NativeScope, []tracker.ChangeArtifact) error {
			return nil
		},
		BindVersionAttachments: func(context.Context, tenantstore.Writer, hubscope.NativeScope, string, []tracker.ChangeArtifact) error {
			return nil
		},
		RunDetailStore: func() attachment.DetailStore { return detailStore },
		ChangeOperationRecordReceipt: func(context.Context, hubscope.NativeScope, string, string, string, string, string, string) (json.RawMessage, bool, error) {
			return nil, false, nil
		},
		ReadChangeRecord: func(context.Context, hubscope.NativeScope, string, string) (tracker.ChangeRequest, error) {
			return tracker.ChangeRequest{ID: changeID, OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: item, Title: "Test change", Revision: 1, LinkedIssues: []tracker.NativeWorkItemID{item}}, nil
		},
		LockChangeRecordOperation: func(context.Context, tenantstore.Writer, hubscope.NativeScope, string, string, string) (eventstore.Change, error) {
			return writer.change, nil
		},
		PrepareChangeWorkflowTransition: func(context.Context, hubscope.NativeScope, tracker.ChangeRequest, hubrecords.ChangeVersionApproval, bool, time.Time) (*changelanding.WorkflowTransition, bool, error) {
			return nil, false, nil
		},
		LockChangeWorkflowTransition: func(context.Context, tenantstore.Writer, hubscope.NativeScope, *changelanding.WorkflowTransition) (bool, error) {
			return false, nil
		},
		LockRunnerCredential:          func(context.Context, tenantstore.Writer, hubscope.NativeScope) error { return nil },
		ValidateChangeVersion:         func(tracker.ChangeVersionInput) error { return nil },
		ValidateChangeVersionEvidence: func(hubscope.NativeScope, string, tracker.PublishChangeVersion) error { return nil },
	})
	req := tracker.PublishChangeVersion{
		Mutation: tracker.Mutation{IdempotencyKey: "key_barrier", LeaseID: "lease_1", FencingToken: 1},
		ChangeVersionInput: tracker.ChangeVersionInput{
			BaseSHA: baseSHA, HeadSHA: headSHA, Repository: "https://example.com/org/repo",
			Code:      tracker.ChangeArtifact{Kind: "code", URI: "https://example.com/org/repo/commit/" + headSHA, SHA256: strings.Repeat("d", 64), Availability: "unverified"},
			Artifacts: []tracker.ChangeArtifact{}, RunID: "run_1", AttemptID: "att_1", PolicyID: "pol_1",
		},
	}
	raw, err := pub.PublishChangeVersionRecordCommand(t.Context(), scope, string(item), changeID, "POST /versions", req)
	if err != nil {
		t.Fatalf("PublishChangeVersionRecordCommand() error = %v", err)
	}
	if repo.writeRuns != 2 {
		t.Fatalf("WriteTenant runs = %d, want 2 (retry after late evidence commit)", repo.writeRuns)
	}
	var returned tracker.ChangeVersion
	if err := json.Unmarshal(raw, &returned); err != nil {
		t.Fatal(err)
	}
	if len(returned.EvidenceCaptures) != 1 || returned.EvidenceCaptures[0].AttachmentID != lateAtt.Metadata.ID {
		t.Fatalf("returned EvidenceCaptures = %+v, want [%s]", returned.EvidenceCaptures, lateAtt.Metadata.ID)
	}
	if writer.created == nil {
		t.Fatal("version was not persisted")
	}
	persisted, err := contentStore.Version(t.Context(), *writer.created)
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted.EvidenceCaptures) != 1 || persisted.EvidenceCaptures[0].AttachmentID != lateAtt.Metadata.ID {
		t.Fatalf("persisted EvidenceCaptures = %+v, want [%s]", persisted.EvidenceCaptures, lateAtt.Metadata.ID)
	}
}
