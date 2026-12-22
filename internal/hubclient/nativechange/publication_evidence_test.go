package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestPublicationRetainsAttemptEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, role        string
		existing          bool
		cleanContinuation bool
		requireVisual     bool
	}{
		{name: "creation", role: runner.RoleCode, requireVisual: true},
		{name: "same head continuation", role: runner.RoleRework, existing: true, requireVisual: true},
		{name: "clean same head continuation", role: runner.RoleRework, existing: true, cleanContinuation: true, requireVisual: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			h := newNativeChangeHub(t, true)
			if tc.requireVisual {
				testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
					project, err := w.ProjectMetadata(ctx, h.project)
					if err != nil {
						return err
					}
					return w.UpdateProjectContent(ctx, h.project, project.Core.ContentSettingsRevision, true)
				})
			}
			if tc.cleanContinuation {
				if _, err := h.admin.ApproveChangeReviewPolicy(ctx, tracker.ApproveChangeReviewPolicy{Mutation: nativeMutationKey(), Policy: tracker.ChangeReviewPolicy{PolicyID: h.descriptor.ID, RequireReview: true, RequiredChecks: []tracker.ChangeCheckSpec{}}}); err != nil {
					t.Fatal(err)
				}
			}
			issue := h.createInProgress(t, tc.name)
			item := tracker.NativeWorkItemID(issue.ID)
			h.claim(t, issue.ID)
			e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			e.SetRepository(nativeChangeRepository)
			e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
				return nativeChangeSourceFixture(ctx, t, base, head), nil
			})
			startRole := tc.role
			if tc.cleanContinuation {
				startRole = runner.RoleCode
			}
			if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: startRole, Backend: "codex", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			head := nativeChangeFixtureHead("c")
			diffSource := nativeChangeDiff(head, "README.md")
			e.SetDiffSource(diffSource)
			if err := e.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
				t.Fatal(err)
			}
			diff, _ := diffSource(ctx)
			caption := "Screenshot captured from " + nativeChangeFixtureHead("d")
			type expectedEvidence struct {
				meta      attachment.Metadata
				attemptID string
			}
			seedEvidence := func(id, workItem, attempt string, deletedAt *time.Time) attachment.Metadata {
				t.Helper()
				evidence := attachment.Metadata{ID: id, ProjectID: string(h.project), WorkItemID: workItem, Name: "screen.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("f", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC(), DeletedAt: deletedAt}
				testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
					identity, err := w.RunnerForLease(ctx, string(e.claim.lease.ID))
					if err != nil {
						return err
					}
					evidence.Uploader = identity.TokenID
					return w.CreateAttachment(ctx, attachmentstore.Record{OrganizationID: h.organization, Metadata: evidence, Kind: "attachment", EvidenceAttemptID: attempt, EvidenceCaption: caption})
				})
				return evidence
			}
			evidence := seedEvidence("att_0123456789abcdef0123456789abcdef", issue.ID, e.data.AttemptID, nil)
			wantEvidence := []expectedEvidence{{meta: evidence, attemptID: e.data.AttemptID}}
			var original tracker.ChangeRequest
			var originalVersion string
			var deletedEvidence attachment.Metadata
			var humanDesign attachment.Metadata
			finalDiff := diff
			if tc.existing {
				humanDesign = attachment.Metadata{
					ID:          "att_4123456789abcdef0123456789abcdef",
					ProjectID:   string(h.project),
					Name:        "design.png",
					ContentType: "image/png",
					Size:        100,
					SHA256:      strings.Repeat("e", 64),
					Width:       2,
					Height:      2,
					CreatedAt:   time.Now().UTC(),
				}
				testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
					identity, err := w.RunnerForLease(ctx, string(e.claim.lease.ID))
					if err != nil {
						return err
					}
					humanDesign.Uploader = identity.TokenID
					return w.CreateAttachment(ctx, attachmentstore.Record{OrganizationID: h.organization, Metadata: humanDesign, Kind: "attachment"})
				})
				currentIssue, err := h.admin.Issue(ctx, item)
				if err != nil {
					t.Fatal(err)
				}
				bodyWithDesign := currentIssue.Body + "\n\nDesign: " + humanDesign.Markdown(string(h.organization))
				if _, err := h.admin.UpdateIssue(ctx, item, tracker.UpdateIssue{Mutation: nativeMutationKey(), ExpectedRevision: currentIssue.Revision, Body: &bodyWithDesign}); err != nil {
					t.Fatal(err)
				}
				original, err = h.admin.CreateChange(ctx, item, tracker.CreateChange{Mutation: nativeMutationKey(), Title: "Human title", Body: "Human description"})
				if err != nil {
					t.Fatal(err)
				}
				e.preparedOutcome = "succeeded"
				originalVersion, _, err = e.publishChangeVersion(ctx, original.ID, diff)
				if err != nil {
					t.Fatal(err)
				}
				if tc.cleanContinuation {
					if err := e.Finish(ctx, "succeeded"); err != nil {
						t.Fatal(err)
					}
					if err := h.scheduler.ReleaseClaim(ctx, issue.ID, "completed"); err != nil {
						t.Fatal(err)
					}
					h.move(t, issue.ID, "In Review")
					if _, err := h.admin.ReviewChange(ctx, item, original.ID, originalVersion, tracker.ReviewChange{
						Mutation: nativeMutationKey(),
						Decision: "changes_requested",
						Body:     "Attach remaining evidence and rationale.",
					}); err != nil {
						t.Fatal(err)
					}
					h.claim(t, issue.ID)
					e = h.scheduler.RunExecution(issue.ID).(*nativeExecution)
					e.SetRepository(nativeChangeRepository)
					e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
						return nativeChangeSourceFixture(ctx, t, base, head), nil
					})
					if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: tc.role, Backend: "codex", Model: "test"}); err != nil {
						t.Fatal(err)
					}
					recovered, err := e.RecoverChangeSource(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if recovered.Version.ID != originalVersion {
						t.Fatalf("recovered version = %q, want %q", recovered.Version.ID, originalVersion)
					}
					emptyDiffSource := func(context.Context) (tracker.AttemptDiffRequest, bool) {
						return tracker.AttemptDiffRequest{BaseSHA: head, HeadSHA: head, Files: []tracker.AttemptDiffFile{}, CommitBound: true}, true
					}
					e.SetDiffSource(emptyDiffSource)
					if err := e.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
						t.Fatal(err)
					}
					finalDiff, _ = emptyDiffSource(ctx)
				}
				added := seedEvidence("att_1123456789abcdef0123456789abcdef", issue.ID, e.data.AttemptID, nil)
				deletedEvidence = seedEvidence("att_2123456789abcdef0123456789abcdef", issue.ID, e.data.AttemptID, new(time.Now().UTC()))
				wantEvidence = append(wantEvidence,
					expectedEvidence{meta: added, attemptID: e.data.AttemptID},
					expectedEvidence{meta: deletedEvidence, attemptID: e.data.AttemptID},
				)
			}

			var published tracker.PublishChangeVersion
			publishPosts := 0
			transport := fixtureClient(h.native.Transport()).requests.Load()
			fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/versions") {
					publishPosts++
					body, err := r.GetBody()
					if err != nil {
						return nil, err
					}
					defer body.Close()
					if err := json.NewDecoder(body).Decode(&published); err != nil {
						return nil, err
					}
				}
				return transport.RoundTrip(r)
			}))
			rationale := "Replace the old command. The published evidence covers the same UI sources."
			status := "status: complete"
			if tc.existing {
				rationale += "\n\nMatches human design " + humanDesign.Markdown(string(h.organization))
				status = "status: blocked\nreason_code: host_publication_pending"
			}
			completionMessage := rationale + "\n\n```detent-status\nschema: 1\n" + status + "\nblockers: []\nhuman_action: null\n```"
			if tc.cleanContinuation {
				h.failChanges.dropVersions.Store(true)
				if err := e.PrepareFinish(ctx, "succeeded", completionMessage, nil); err != nil {
					t.Fatal(err)
				}
				first := e.NativeChange()
				if first == nil || first.VersionID != "" || first.Error == "" || e.settled {
					t.Fatalf("first PrepareFinish did not record lost publish acknowledgment: change=%+v settled=%v", first, e.settled)
				}
				if e.recoveredSource == nil || e.recoveredSource.VersionID != originalVersion {
					t.Fatalf("recoveredSource after dropped publish response = %+v, want prior version %q", e.recoveredSource, originalVersion)
				}
			}
			if err := e.PrepareFinish(ctx, "succeeded", completionMessage, nil); err != nil {
				t.Fatal(err)
			}
			fixtureClient(h.native.Transport()).requests.Store(transport)
			wantPosts := 1
			if tc.cleanContinuation {
				wantPosts = 2
			}
			if publishPosts != wantPosts {
				t.Fatalf("version publish POST count = %d, want %d", publishPosts, wantPosts)
			}
			change := e.NativeChange()
			if change == nil || change.VersionID == "" || change.VersionError != "" {
				t.Fatalf("completion did not publish: %+v", change)
			}
			if tc.existing && (change.ChangeID != original.ID || change.VersionID == originalVersion) {
				t.Fatalf("continuation did not publish a version on the existing Change: %+v", change)
			}
			detail, err := h.admin.Change(ctx, item, change.ChangeID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cleanContinuation && len(detail.Versions) != 2 {
				t.Fatalf("clean continuation created %d versions, want 2", len(detail.Versions))
			}
			var version tracker.ChangeVersion
			for _, candidate := range detail.Versions {
				if candidate.ID == detail.Change.CurrentVersion {
					version = candidate
				}
			}
			if version.BaseSHA != diff.BaseSHA || version.HeadSHA != head {
				t.Fatalf("published version source = %s..%s, want %s..%s", version.BaseSHA, version.HeadSHA, diff.BaseSHA, head)
			}
			if len(version.Artifacts) != len(wantEvidence) {
				t.Fatalf("retained screenshots missing or duplicated: %+v", version.Artifacts)
			}
			if len(version.EvidenceCaptures) != len(wantEvidence) {
				t.Fatalf("retained screenshot provenance missing or duplicated: %+v", version.EvidenceCaptures)
			}
			for i, want := range wantEvidence {
				meta := want.meta
				got := version.Artifacts[i]
				availability := "available"
				if meta.DeletedAt != nil {
					availability = "missing"
				}
				if got.URI != "attachment:"+meta.ID || got.SHA256 != meta.SHA256 || got.Availability != availability {
					t.Fatalf("screenshot lost identity or availability: %+v", got)
				}
				capture := version.EvidenceCaptures[i]
				if capture.AttachmentID != meta.ID || capture.AttemptID != want.attemptID || capture.Caption != caption {
					t.Fatalf("screenshot lost capture provenance: %+v", capture)
				}
			}
			if !strings.Contains(detail.Change.Body, rationale) || strings.Contains(detail.Change.Body, "detent-status") {
				t.Fatalf("Change description lost the outcome: %q", detail.Change.Body)
			}
			if tc.existing && !strings.HasPrefix(detail.Change.Body, original.Body+"\n\n") {
				t.Fatalf("human description replaced: %q", detail.Change.Body)
			}
			if tc.existing {
				for _, old := range detail.Versions {
					if old.ID == originalVersion && (len(old.Artifacts) != 1 || old.Outcome != "" || old.Artifacts[0].URI != "attachment:"+evidence.ID || old.BaseSHA != diff.BaseSHA || old.HeadSHA != head) {
						t.Fatalf("publication edited old version: %+v", old)
					}
				}
				currentIssue, err := h.admin.Issue(ctx, item)
				if err != nil {
					t.Fatal(err)
				}
				replacementBody := "Replacement issue body without design link\n\n" + issueContractTestSections
				if _, err := h.admin.UpdateIssue(ctx, item, tracker.UpdateIssue{Mutation: nativeMutationKey(), ExpectedRevision: currentIssue.Revision, Body: &replacementBody}); err != nil {
					t.Fatal(err)
				}
				var retained bool
				var gotRecord attachmentstore.Record
				testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
					refs, err := w.AttachmentReferences(ctx, h.project, humanDesign.ID, corestore.MaxPageSize)
					if err != nil {
						return err
					}
					for _, ref := range refs {
						if ref.WorkItemID == item && ref.CommentID == "" && ref.RetainWithWorkItem {
							retained = true
						}
					}
					gotRecord, err = w.Attachment(ctx, h.project, humanDesign.ID)
					return err
				})
				if !retained {
					t.Fatalf("outcome-linked human design lost retained work-item reference after issue body edit")
				}
				if gotRecord.Metadata.ID != humanDesign.ID || gotRecord.Metadata.WorkItemID != string(item) || gotRecord.Metadata.DeletedAt != nil || gotRecord.ObjectDeletedAt != nil {
					t.Fatalf("outcome-linked human design unreadable after issue body edit: %+v", gotRecord)
				}
			}
			bounded, err := h.native.RuntimeChange(ctx, item, change.ChangeID)
			if err != nil || bounded.Change.Body != detail.Change.Body {
				t.Fatalf("bounded Change read lost the description: %q, %v", bounded.Change.Body, err)
			}
			current := slices.IndexFunc(bounded.Versions, func(v tracker.ChangeVersion) bool { return v.ID == version.ID })
			if current < 0 || !slices.Equal(bounded.Versions[current].EvidenceCaptures, version.EvidenceCaptures) {
				t.Fatalf("bounded Change read lost capture provenance: %+v", bounded.Versions)
			}
			replay, err := h.native.PublishChangeVersion(ctx, item, change.ChangeID, published)
			if err != nil || replay.ID != version.ID || !slices.Equal(replay.EvidenceCaptures, version.EvidenceCaptures) {
				t.Fatalf("publication replay = %s, %v", replay.ID, err)
			}
			again, _, err := e.publishChangeVersion(ctx, change.ChangeID, finalDiff)
			if err != nil || again != version.ID {
				t.Fatalf("completion replay = %s, %v", again, err)
			}

			if tc.existing {
				t.Run("overlapping deleted caller artifact uses Hub metadata", func(t *testing.T) {
					overlap := published
					overlap.ExpectedVersionID = version.ID
					overlap.IdempotencyKey = nativeMutationKey().IdempotencyKey
					overlap.Artifacts = []tracker.ChangeArtifact{
						{
							Kind:         "artifact",
							URI:          "attachment:" + deletedEvidence.ID,
							SHA256:       strings.Repeat("0", 64),
							Availability: "available",
						},
						{
							Kind:         "artifact",
							URI:          "/organizations/" + string(h.organization) + "/api/v2/projects/" + string(h.project) + "/attachments/" + deletedEvidence.ID,
							SHA256:       strings.Repeat("0", 64),
							Availability: "available",
						},
					}
					got, err := h.native.PublishChangeVersion(t.Context(), item, change.ChangeID, overlap)
					if err != nil {
						t.Fatalf("PublishChangeVersion() error = %v", err)
					}
					if len(got.Artifacts) != len(wantEvidence) {
						t.Fatalf("overlapping artifact duplicated or dropped entries: %+v", got.Artifacts)
					}
					idx := slices.IndexFunc(got.Artifacts, func(a tracker.ChangeArtifact) bool { return a.URI == "attachment:"+deletedEvidence.ID })
					if idx < 0 {
						t.Fatalf("deleted attachment artifact missing: %+v", got.Artifacts)
					}
					if got.Artifacts[idx].SHA256 != deletedEvidence.SHA256 || got.Artifacts[idx].Availability != "missing" {
						t.Fatalf("caller metadata overrode Hub attachment record: %+v", got.Artifacts[idx])
					}
					version = got
				})
				otherIssue := h.createInProgress(t, "Evidence belongs to another work item")
				other := seedEvidence("att_3123456789abcdef0123456789abcdef", otherIssue.ID, "", nil)
				for _, refusal := range []struct {
					name          string
					client        *api.NativeClient
					edit          func(*tracker.PublishChangeVersion)
					status        int
					requireVisual bool
				}{
					{"un-uploaded visual artifact still rejected", h.native, func(q *tracker.PublishChangeVersion) {
						q.Artifacts = []tracker.ChangeArtifact{{
							Kind:         "artifact",
							URI:          "https://example.invalid/screen.png",
							SHA256:       strings.Repeat("b", 64),
							Availability: "available",
						}}
					}, http.StatusUnprocessableEntity, true},
					{"foreign attachment", h.native, func(q *tracker.PublishChangeVersion) {
						q.EvidenceAttachmentIDs = []string{other.ID}
					}, http.StatusUnprocessableEntity, false},
					{"foreign attachment linked in outcome", h.native, func(q *tracker.PublishChangeVersion) {
						q.EvidenceAttachmentIDs = nil
						q.Outcome = other.Markdown(string(h.organization))
					}, http.StatusUnprocessableEntity, false},
					{"operator publication cannot claim an implementation outcome", h.admin, func(q *tracker.PublishChangeVersion) {}, http.StatusUnprocessableEntity, false},
					{"stale fence", h.native, func(q *tracker.PublishChangeVersion) {
						q.FencingToken++
					}, http.StatusConflict, false},
				} {
					if refusal.requireVisual && !tc.requireVisual {
						continue
					}
					t.Run(refusal.name, func(t *testing.T) {
						request := published
						request.ExpectedVersionID = version.ID
						request.IdempotencyKey = nativeMutationKey().IdempotencyKey
						refusal.edit(&request)
						_, err := refusal.client.PublishChangeVersion(t.Context(), item, change.ChangeID, request)
						var apiErr *api.APIError
						if !errors.As(err, &apiErr) || apiErr.Status != refusal.status {
							t.Fatalf("publication refusal = %v, want HTTP %d", err, refusal.status)
						}
					})
				}
				if tc.cleanContinuation {
					t.Run("unrelated replacement version rejected", func(t *testing.T) {
						replacement := tracker.PublishChangeVersion{
							Mutation:          nativeMutationKey(),
							ExpectedVersionID: version.ID,
							SourceBundle:      published.SourceBundle,
							ChangeVersionInput: tracker.ChangeVersionInput{
								BaseSHA:      published.BaseSHA,
								HeadSHA:      published.HeadSHA,
								MergeBaseSHA: published.MergeBaseSHA,
								Repository:   published.Repository,
								Code:         published.Code,
								Artifacts:    []tracker.ChangeArtifact{},
								PolicyID:     published.PolicyID,
								Source:       published.Source,
							},
						}
						if _, err := h.admin.PublishChangeVersion(t.Context(), item, change.ChangeID, replacement); err != nil {
							t.Fatalf("operator replacement publish failed: %v", err)
						}
						if _, _, err := e.publishChangeVersion(t.Context(), change.ChangeID, finalDiff); err == nil || !strings.Contains(err.Error(), "differs from the recovered source") {
							t.Fatalf("unrelated replacement version error = %v, want recovered-source mismatch", err)
						}
					})
				}
			}

		})
	}
}

func TestPublicationSameHeadIdempotentReuseWithoutNewEvidence(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t)
	issue := h.createInProgress(t, "Same head idempotent reuse")
	item := tracker.NativeWorkItemID(issue.ID)
	h.claim(t, issue.ID)
	e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	ctx, stop1, err := e1.Guard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop1()
	if _, err := h.admin.ApproveChangeReviewPolicy(ctx, tracker.ApproveChangeReviewPolicy{Mutation: nativeMutationKey(), Policy: tracker.ChangeReviewPolicy{PolicyID: h.descriptor.ID, RequireReview: true, RequiredChecks: []tracker.ChangeCheckSpec{}}}); err != nil {
		t.Fatal(err)
	}
	head := nativeChangeFixtureHead("c")
	e1.SetRepository(nativeChangeRepository)
	e1.SetDiffSource(nativeChangeDiff(head, "README.md"))
	e1.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
		return nativeChangeSourceFixture(ctx, t, base, head), nil
	})
	if err := e1.Start(ctx, tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := e1.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatal(err)
	}
	msg := "Implemented feature.\n\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
	if err := e1.PrepareFinish(ctx, "succeeded", msg, nil); err != nil {
		t.Fatal(err)
	}
	firstChange := e1.NativeChange()
	if firstChange == nil || firstChange.VersionID == "" {
		t.Fatalf("first publish failed: %+v", firstChange)
	}
	if err := e1.Finish(ctx, "succeeded"); err != nil {
		t.Fatal(err)
	}
	if err := h.scheduler.ReleaseClaim(ctx, issue.ID, "done"); err != nil {
		t.Fatal(err)
	}
	stop1()
	h.move(t, issue.ID, "In Review")
	if _, err := h.admin.ReviewChange(t.Context(), item, firstChange.ChangeID, firstChange.VersionID, tracker.ReviewChange{
		Mutation: nativeMutationKey(),
		Decision: "changes_requested",
		Body:     "Check again.",
	}); err != nil {
		t.Fatal(err)
	}
	claimed2 := h.claim(t, issue.ID)
	e2 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	ctx2, stop2, err := e2.Guard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	e2.SetRepository(nativeChangeRepository)
	e2.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
		return nativeChangeSourceFixture(ctx, t, base, head), nil
	})
	if err := e2.Start(ctx2, tracker.NativeExecutionIdentity{Role: "rework", Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.RecoverChangeSource(ctx2); err != nil {
		t.Fatal(err)
	}
	emptyDiff := tracker.AttemptDiffRequest{BaseSHA: head, HeadSHA: head, Files: []tracker.AttemptDiffFile{}, CommitBound: true}
	e2.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return emptyDiff, true })
	if err := e2.Checkpoint(ctx2, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatal(err)
	}
	if err := e2.PrepareFinish(ctx2, "succeeded", msg, nil); err != nil {
		t.Fatal(err)
	}
	secondChange := e2.NativeChange()
	if secondChange == nil || secondChange.VersionID != firstChange.VersionID {
		t.Fatalf("same-head without new evidence created duplicate version: got=%+v want version=%q", secondChange, firstChange.VersionID)
	}
	detail, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Versions) != 1 {
		t.Fatalf("version count = %d, want 1", len(detail.Versions))
	}

	t.Run("reused receipt replays identically after later upload and rejects mutated payload", func(t *testing.T) {
		replayKey := nativeMutationKey()
		req := tracker.PublishChangeVersion{
			Mutation:          tracker.Mutation{IdempotencyKey: replayKey.IdempotencyKey, LeaseID: e2.claim.lease.ID, FencingToken: e2.claim.lease.FencingToken},
			ExpectedVersionID: firstChange.VersionID,
			ChangeVersionInput: tracker.ChangeVersionInput{
				Outcome:      detail.Versions[0].Outcome,
				BaseSHA:      detail.Versions[0].BaseSHA,
				HeadSHA:      detail.Versions[0].HeadSHA,
				MergeBaseSHA: detail.Versions[0].MergeBaseSHA,
				Repository:   detail.Versions[0].Repository,
				Code:         detail.Versions[0].Code,
				Artifacts:    []tracker.ChangeArtifact{},
				RunID:        e2.data.RunID,
				AttemptID:    e2.data.AttemptID,
				PolicyID:     e2.data.PolicyID,
			},
		}
		firstReuse, err := h.native.PublishChangeVersion(ctx2, item, firstChange.ChangeID, req)
		if err != nil {
			t.Fatalf("initial reuse publish failed: %v", err)
		}
		if firstReuse.ID != firstChange.VersionID {
			t.Fatalf("reused version = %q, want %q", firstReuse.ID, firstChange.VersionID)
		}
		extra := attachment.Metadata{ID: "att_9123456789abcdef0123456789abcdef", ProjectID: string(h.project), WorkItemID: issue.ID, Name: "late.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("d", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctx2, string(e2.claim.lease.ID))
			if err != nil {
				return err
			}
			extra.Uploader = identity.TokenID
			return w.CreateAttachment(ctx2, attachmentstore.Record{OrganizationID: h.organization, Metadata: extra, Kind: "attachment", EvidenceAttemptID: e2.data.AttemptID, EvidenceCaption: "Late screenshot"})
		})
		replay, err := h.native.PublishChangeVersion(ctx2, item, firstChange.ChangeID, req)
		if err != nil {
			t.Fatalf("idempotent replay after later upload failed: %v", err)
		}
		if replay.ID != firstChange.VersionID {
			t.Fatalf("replayed version = %q, want %q", replay.ID, firstChange.VersionID)
		}
		mutated := req
		mutated.Outcome = "Different outcome with same idempotency key"
		if _, err := h.native.PublishChangeVersion(ctx2, item, firstChange.ChangeID, mutated); err == nil {
			t.Fatal("mutated payload with same idempotency key succeeded, want conflict")
		}
		seqBefore := e2.data.Sequence
		publishedID, _, err := e2.publishChangeVersion(ctx2, firstChange.ChangeID, emptyDiff)
		if err != nil {
			t.Fatalf("publish after second upload under same attempt failed: %v", err)
		}
		if e2.data.Sequence != seqBefore {
			t.Fatalf("expected same sequence %d, got %d", seqBefore, e2.data.Sequence)
		}
		if publishedID == firstChange.VersionID {
			t.Fatal("second upload under same attempt with unchanged head/outcome reused stale version")
		}
		updated, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		if len(updated.Versions) != 2 || len(updated.Versions[1].EvidenceCaptures) != 1 || updated.Versions[1].EvidenceCaptures[0].AttachmentID != extra.ID {
			t.Fatalf("updated versions missing new evidence: %+v", updated.Versions)
		}
	})

	t.Run("same-head non-empty original diff after durable upload routes through Hub and replays uncertain publish with same key", func(t *testing.T) {
		nonEmptyDiff := tracker.AttemptDiffRequest{
			BaseSHA:     detail.Versions[0].BaseSHA,
			HeadSHA:     head,
			Files:       []tracker.AttemptDiffFile{{Path: "README.md", Status: "modified", Additions: 1}},
			CommitBound: true,
		}
		e2.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return nonEmptyDiff, true })
		extra2 := attachment.Metadata{ID: "att_a123456789abcdef0123456789abcdef", ProjectID: string(h.project), WorkItemID: issue.ID, Name: "nonempty.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("e", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctx2, string(e2.claim.lease.ID))
			if err != nil {
				return err
			}
			extra2.Uploader = identity.TokenID
			return w.CreateAttachment(ctx2, attachmentstore.Record{OrganizationID: h.organization, Metadata: extra2, Kind: "attachment", EvidenceAttemptID: e2.data.AttemptID, EvidenceCaption: "Non-empty diff screenshot"})
		})
		baseTransport := fixtureClient(h.native.Transport()).requests.Load()
		var seenKeys []string
		failedOnce := false
		fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				body, err := io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				request.Body = io.NopCloser(bytes.NewReader(body))
				var payload struct {
					IdempotencyKey string `json:"idempotency_key"`
				}
				_ = json.Unmarshal(body, &payload)
				seenKeys = append(seenKeys, payload.IdempotencyKey)
				if !failedOnce {
					failedOnce = true
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"transient"}`)),
						Request:    request,
					}, nil
				}
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(h.native.Transport()).requests.Store(baseTransport)

		seqBefore := e2.data.Sequence
		if _, _, err := e2.publishChangeVersion(ctx2, firstChange.ChangeID, nonEmptyDiff); err == nil {
			t.Fatal("first uncertain publish unexpectedly succeeded")
		}
		publishedID, _, err := e2.publishChangeVersion(ctx2, firstChange.ChangeID, nonEmptyDiff)
		if err != nil {
			t.Fatalf("retry of uncertain publish failed: %v", err)
		}
		if e2.data.Sequence != seqBefore {
			t.Fatalf("expected same sequence %d, got %d", seqBefore, e2.data.Sequence)
		}
		if len(seenKeys) != 2 || seenKeys[0] == "" || seenKeys[0] != seenKeys[1] {
			t.Fatalf("uncertain publish retry did not reuse idempotency key: %v", seenKeys)
		}
		updated, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		latest := updated.Versions[len(updated.Versions)-1]
		if latest.ID != publishedID {
			t.Fatalf("latest version = %q, want %q", latest.ID, publishedID)
		}
		foundExtra2 := false
		for _, cap := range latest.EvidenceCaptures {
			if cap.AttachmentID == extra2.ID {
				foundExtra2 = true
			}
		}
		if !foundExtra2 {
			t.Fatalf("non-empty diff republication missing attachment %q: %+v", extra2.ID, latest.EvidenceCaptures)
		}
		e2.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return emptyDiff, true })
	})

	t.Run("response loss after commit replays across restart then fresh publish at same sequence sees late upload", func(t *testing.T) {
		nonEmptyDiff := tracker.AttemptDiffRequest{
			BaseSHA:     detail.Versions[0].BaseSHA,
			HeadSHA:     head,
			Files:       []tracker.AttemptDiffFile{{Path: "README.md", Status: "modified", Additions: 1}},
			CommitBound: true,
		}
		e2.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return nonEmptyDiff, true })
		committedAtt := attachment.Metadata{ID: "att_b123456789abcdef0123456789abcdef", ProjectID: string(h.project), WorkItemID: issue.ID, Name: "preloss.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("1", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctx2, string(e2.claim.lease.ID))
			if err != nil {
				return err
			}
			committedAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctx2, attachmentstore.Record{OrganizationID: h.organization, Metadata: committedAtt, Kind: "attachment", EvidenceAttemptID: e2.data.AttemptID, EvidenceCaption: "Pre-loss screenshot"})
		})

		baseTransport := fixtureClient(h.native.Transport()).requests.Load()
		var seenKeys []string
		dropAfterCommit := true
		fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				body, err := io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				request.Body = io.NopCloser(bytes.NewReader(body))
				var payload struct {
					IdempotencyKey string `json:"idempotency_key"`
				}
				_ = json.Unmarshal(body, &payload)
				seenKeys = append(seenKeys, payload.IdempotencyKey)
				resp, err := baseTransport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if dropAfterCommit {
					dropAfterCommit = false
					_ = resp.Body.Close()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"response lost after commit"}`)),
						Request:    request,
					}, nil
				}
				return resp, nil
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(h.native.Transport()).requests.Store(baseTransport)

		seqBefore := e2.data.Sequence
		preDispatchSaved := e2.CompletionState()
		if _, _, err := e2.publishChangeVersion(ctx2, firstChange.ChangeID, nonEmptyDiff); err == nil {
			t.Fatal("publish with post-commit response loss unexpectedly succeeded")
		}
		committedDetail, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		committedVersionID := committedDetail.Change.CurrentVersion
		committedCount := len(committedDetail.Versions)

		postCommitAtt := attachment.Metadata{ID: "att_c123456789abcdef0123456789abcdef", ProjectID: string(h.project), WorkItemID: issue.ID, Name: "postcommit.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("2", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctx2, string(e2.claim.lease.ID))
			if err != nil {
				return err
			}
			postCommitAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctx2, attachmentstore.Record{OrganizationID: h.organization, Metadata: postCommitAtt, Kind: "attachment", EvidenceAttemptID: e2.data.AttemptID, EvidenceCaption: "Post-commit screenshot"})
		})

		restartedPreDispatch, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedPreDispatch.RestoreCompletion(ctx2, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, claimed2, preDispatchSaved); err != nil {
			t.Fatalf("RestoreCompletion from pre-dispatch snapshot failed: %v", err)
		}
		e3Pre := restartedPreDispatch.RunExecution(issue.ID).(*nativeExecution)
		reconciledID, _, err := e3Pre.publishChangeVersion(ctx2, firstChange.ChangeID, nonEmptyDiff)
		if err != nil {
			t.Fatalf("reconcile from pre-dispatch snapshot failed: %v", err)
		}
		if reconciledID != committedVersionID {
			t.Fatalf("reconciled version from pre-dispatch snapshot = %q, want original committed %q", reconciledID, committedVersionID)
		}
		afterPreDispatch, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterPreDispatch.Versions) != committedCount {
			t.Fatalf("pre-dispatch reconcile created extra version: got %d want %d", len(afterPreDispatch.Versions), committedCount)
		}

		saved := e2.CompletionState()
		restarted, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.RestoreCompletion(ctx2, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, claimed2, saved); err != nil {
			t.Fatalf("RestoreCompletion failed: %v", err)
		}
		e3 := restarted.RunExecution(issue.ID).(*nativeExecution)
		replayedID, _, err := e3.publishChangeVersion(ctx2, firstChange.ChangeID, nonEmptyDiff)
		if err != nil {
			t.Fatalf("replayed publish after restart failed: %v", err)
		}
		if replayedID != committedVersionID {
			t.Fatalf("replayed version = %q, want original committed %q", replayedID, committedVersionID)
		}
		if len(seenKeys) != 3 || seenKeys[0] == "" || seenKeys[0] != seenKeys[1] || seenKeys[1] != seenKeys[2] {
			t.Fatalf("post-commit replay across restart did not reuse idempotency key: %v", seenKeys)
		}
		afterReplay, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterReplay.Versions) != committedCount {
			t.Fatalf("replay created extra version: got %d want %d", len(afterReplay.Versions), committedCount)
		}
		if e3.data.Sequence != seqBefore {
			t.Fatalf("expected unchanged sequence %d, got %d", seqBefore, e3.data.Sequence)
		}

		freshID, _, err := e3.publishChangeVersion(ctx2, firstChange.ChangeID, nonEmptyDiff)
		if err != nil {
			t.Fatalf("fresh publish after replay at same sequence failed: %v", err)
		}
		if freshID == committedVersionID {
			t.Fatalf("fresh publish at same sequence reused stale version %q instead of capturing post-commit upload", freshID)
		}
		if len(seenKeys) != 4 || seenKeys[3] == seenKeys[2] {
			t.Fatalf("fresh publish did not generate a fresh idempotency key: %v", seenKeys)
		}
		afterFresh, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		latest := afterFresh.Versions[len(afterFresh.Versions)-1]
		foundPostCommit := false
		for _, cap := range latest.EvidenceCaptures {
			if cap.AttachmentID == postCommitAtt.ID {
				foundPostCommit = true
			}
		}
		if !foundPostCommit {
			t.Fatalf("fresh version missing post-commit attachment %q: %+v", postCommitAtt.ID, latest.EvidenceCaptures)
		}
		e2.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return emptyDiff, true })
	})

	t.Run("strengthened review policy under same main policy ID publishes new version", func(t *testing.T) {
		if _, err := h.admin.ApproveChangeReviewPolicy(t.Context(), tracker.ApproveChangeReviewPolicy{
			Mutation: nativeMutationKey(),
			Policy: tracker.ChangeReviewPolicy{
				PolicyID:       h.descriptor.ID,
				RequireReview:  false,
				RequiredChecks: []tracker.ChangeCheckSpec{},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := e2.Checkpoint(ctx2, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, WorkspaceDigest: strings.Repeat("1", 64), ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		unreviewedID, _, err := e2.publishChangeVersion(ctx2, firstChange.ChangeID, emptyDiff)
		if err != nil {
			t.Fatalf("publish under relaxed review policy failed: %v", err)
		}
		if _, err := h.admin.ApproveChangeReviewPolicy(t.Context(), tracker.ApproveChangeReviewPolicy{
			Mutation: nativeMutationKey(),
			Policy: tracker.ChangeReviewPolicy{
				PolicyID:       h.descriptor.ID,
				RequireReview:  true,
				RequiredChecks: []tracker.ChangeCheckSpec{},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := e2.Checkpoint(ctx2, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, WorkspaceDigest: strings.Repeat("2", 64), ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		publishedID, _, err := e2.publishChangeVersion(ctx2, firstChange.ChangeID, emptyDiff)
		if err != nil {
			t.Fatalf("publish after strengthened review policy failed: %v", err)
		}
		if publishedID == unreviewedID {
			t.Fatal("strengthened review policy reused old version")
		}
	})

	t.Run("PrepareFinish replays pending reuse receipt across superseding reviewed version without inheriting reviewed status", func(t *testing.T) {
		e2.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return emptyDiff, true })
		if err := e2.Checkpoint(ctx2, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, WorkspaceDigest: strings.Repeat("9", 64), ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatalf("checkpoint before reuse replay failed: %v", err)
		}
		if err := e2.postDiff(ctx2, e2.data.Sequence+1); err != nil {
			t.Fatalf("postDiff failed: %v", err)
		}
		beforeReuse, err := h.admin.Change(ctx2, item, firstChange.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		reusedTarget := beforeReuse.Versions[len(beforeReuse.Versions)-1]

		baseTransport := fixtureClient(h.native.Transport()).requests.Load()
		dropAfterCommit := true
		fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				resp, err := baseTransport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if dropAfterCommit {
					dropAfterCommit = false
					_ = resp.Body.Close()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"response lost after reuse commit"}`)),
						Request:    request,
					}, nil
				}
				return resp, nil
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(h.native.Transport()).requests.Store(baseTransport)

		e2.mu.Lock()
		e2.settled = false
		e2.change = nil
		e2.mu.Unlock()
		if err := e2.PrepareFinish(ctx2, "succeeded", msg, nil); err != nil {
			t.Fatalf("PrepareFinish with post-commit response loss failed: %v", err)
		}
		if e2.NativeChange() == nil || e2.NativeChange().Error == "" || e2.pendingVersionPublish == nil {
			t.Fatalf("expected unsettled change with pending version publish after response loss, got change=%+v pending=%+v", e2.NativeChange(), e2.pendingVersionPublish)
		}
		supersedingHead := nativeChangeFixtureHead("f")
		superseding, err := h.admin.PublishChangeVersion(ctx2, item, firstChange.ChangeID, tracker.PublishChangeVersion{
			Mutation:          nativeMutationKey(),
			ExpectedVersionID: reusedTarget.ID,
			ChangeVersionInput: tracker.ChangeVersionInput{
				BaseSHA:      reusedTarget.BaseSHA,
				HeadSHA:      supersedingHead,
				MergeBaseSHA: reusedTarget.MergeBaseSHA,
				Repository:   reusedTarget.Repository,
				Code:         tracker.ChangeArtifact{Kind: "code", URI: reusedTarget.Repository + "/commit/" + supersedingHead, SHA256: strings.Repeat("f", 64), Availability: "unverified"},
				Artifacts:    []tracker.ChangeArtifact{},
				PolicyID:     h.descriptor.ID,
			},
		})
		if err != nil {
			t.Fatalf("publish superseding version failed: %v", err)
		}
		if _, err := h.admin.ReviewChange(ctx2, item, firstChange.ChangeID, superseding.ID, tracker.ReviewChange{
			Mutation: nativeMutationKey(),
			Decision: "approved",
			Body:     "Approved superseding version.",
		}); err != nil {
			t.Fatalf("approve superseding version failed: %v", err)
		}
		if err := e2.PrepareFinish(ctx2, "succeeded", msg, nil); err != nil {
			t.Fatalf("PrepareFinish replay after superseding current version failed: %v", err)
		}
		replayedChange := e2.NativeChange()
		if replayedChange == nil || replayedChange.VersionID != reusedTarget.ID {
			t.Fatalf("PrepareFinish replay version = %+v, want reused %q", replayedChange, reusedTarget.ID)
		}
		if replayedChange.Reviewed {
			t.Fatalf("PrepareFinish replay falsely marked older reused version %q reviewed from superseding version %q", reusedTarget.ID, superseding.ID)
		}
		if reusedTarget.AttemptID != e2.data.AttemptID {
			fin := e2.preparedFinalization()
			if fin == nil || fin.SourceVersion == nil || fin.SourceVersion.VersionID != reusedTarget.ID || fin.SourceAttemptID != reusedTarget.AttemptID {
				t.Fatalf("replayed empty-diff reuse lost finalization provenance: fin=%+v want version=%q attempt=%q", fin, reusedTarget.ID, reusedTarget.AttemptID)
			}
		}
	})

	t.Run("pre-dispatch crash recovery replays committed reuse and superseding admin version", func(t *testing.T) {
		t.Parallel()
		hCrash := newNativeChangeHub(t)
		if _, err := hCrash.admin.ApproveChangeReviewPolicy(t.Context(), tracker.ApproveChangeReviewPolicy{
			Mutation: nativeMutationKey(),
			Policy: tracker.ChangeReviewPolicy{
				PolicyID:       hCrash.descriptor.ID,
				RequireReview:  true,
				RequiredChecks: []tracker.ChangeCheckSpec{},
			},
		}); err != nil {
			t.Fatal(err)
		}
		issueCrash := hCrash.createInProgress(t, "Pre-dispatch crash recovery")
		itemCrash := tracker.NativeWorkItemID(issueCrash.ID)
		hCrash.claim(t, issueCrash.ID)
		eA := hCrash.scheduler.RunExecution(issueCrash.ID).(*nativeExecution)
		ctxA, stopA, err := eA.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		headCrash := nativeChangeFixtureHead("b")
		eA.SetRepository(nativeChangeRepository)
		eA.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eA.SetDiffSource(nativeChangeDiff(headCrash, "README.md"))
		if err := eA.Start(ctxA, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := eA.Checkpoint(ctxA, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: headCrash, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		msgCrash := "Complete.\n\n```json detent-signal\n{\"status\":\"complete\",\"outcome\":\"Done\"}\n```"
		if err := eA.PrepareFinish(ctxA, "succeeded", msgCrash, nil); err != nil {
			t.Fatal(err)
		}
		v1Change := eA.NativeChange()
		if err := eA.Finish(ctxA, "succeeded"); err != nil {
			t.Fatal(err)
		}
		if err := hCrash.scheduler.ReleaseClaim(ctxA, issueCrash.ID, "done"); err != nil {
			t.Fatal(err)
		}
		stopA()
		hCrash.move(t, issueCrash.ID, "In Review")
		if _, err := hCrash.admin.ReviewChange(t.Context(), itemCrash, v1Change.ChangeID, v1Change.VersionID, tracker.ReviewChange{
			Mutation: nativeMutationKey(),
			Decision: "changes_requested",
			Body:     "Check again.",
		}); err != nil {
			t.Fatal(err)
		}
		claimedB := hCrash.claim(t, issueCrash.ID)
		eB := hCrash.scheduler.RunExecution(issueCrash.ID).(*nativeExecution)
		ctxB, stopB, err := eB.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stopB()
		eB.SetRepository(nativeChangeRepository)
		eB.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		if err := eB.Start(ctxB, tracker.NativeExecutionIdentity{Role: "rework", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eB.RecoverChangeSource(ctxB); err != nil {
			t.Fatal(err)
		}
		emptyCrashDiff := tracker.AttemptDiffRequest{BaseSHA: headCrash, HeadSHA: headCrash, Files: []tracker.AttemptDiffFile{}, CommitBound: true}
		eB.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return emptyCrashDiff, true })
		if err := eB.Checkpoint(ctxB, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: headCrash, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		eB.mu.Lock()
		eB.preparedOutcome = "succeeded"
		eB.preparedMessage = msgCrash
		eB.mu.Unlock()
		if err := eB.postDiff(ctxB, eB.data.Sequence+1); err != nil {
			t.Fatal(err)
		}

		baseTransport := fixtureClient(hCrash.native.Transport()).requests.Load()
		dropAfterCommit := true
		fixtureClient(hCrash.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				resp, err := baseTransport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if dropAfterCommit {
					dropAfterCommit = false
					_ = resp.Body.Close()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"response lost after commit"}`)),
						Request:    request,
					}, nil
				}
				return resp, nil
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(hCrash.native.Transport()).requests.Store(baseTransport)

		preDispatchReuse := eB.CompletionState()
		if _, _, err := eB.publishChangeVersion(ctxB, v1Change.ChangeID, emptyCrashDiff); err == nil {
			t.Fatal("reuse publish with post-commit response loss unexpectedly succeeded")
		}
		lateReuseAtt := attachment.Metadata{ID: "att_d123456789abcdef0123456789abcdef", ProjectID: string(hCrash.project), WorkItemID: issueCrash.ID, Name: "latereuse.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("3", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, hCrash.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctxB, string(eB.claim.lease.ID))
			if err != nil {
				return err
			}
			lateReuseAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctxB, attachmentstore.Record{OrganizationID: hCrash.organization, Metadata: lateReuseAtt, Kind: "attachment", EvidenceAttemptID: eB.data.AttemptID, EvidenceCaption: "Late reuse screenshot"})
		})
		restartedReuse, err := newTestScheduler(hCrash.native.Transport(), SchedulerConfig{OrganizationID: hCrash.organization, NativeProjects: map[string]tracker.ProjectID{"local": hCrash.project}, Machine: fixtureSchedulerMachine(hCrash.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: hCrash.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedReuse.RestoreCompletion(ctxB, orchestrator.SchedulingRequest{ProjectID: "local", Policy: hCrash.descriptor, Repository: nativeChangeRepository}, claimedB, preDispatchReuse); err != nil {
			t.Fatal(err)
		}
		eBReuse := restartedReuse.RunExecution(issueCrash.ID).(*nativeExecution)
		eBReuse.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		replayedReuseID, _, err := eBReuse.publishChangeVersion(ctxB, v1Change.ChangeID, emptyCrashDiff)
		if err != nil {
			t.Fatalf("pre-dispatch reuse recovery failed: %v", err)
		}
		if replayedReuseID != v1Change.VersionID {
			t.Fatalf("pre-dispatch reuse recovery = %q, want original reused %q", replayedReuseID, v1Change.VersionID)
		}
		if eBReuse.finalizationSource == nil || eBReuse.finalizationSource.VersionID != v1Change.VersionID || eBReuse.finalizationAttempt != eA.data.AttemptID {
			t.Fatalf("pre-dispatch reuse recovery lost provenance: source=%+v attempt=%q want %q/%q", eBReuse.finalizationSource, eBReuse.finalizationAttempt, v1Change.VersionID, eA.data.AttemptID)
		}

		dropAfterCommit = true
		preDispatchCreate := eBReuse.CompletionState()
		if _, _, err := eBReuse.publishChangeVersion(ctxB, v1Change.ChangeID, emptyCrashDiff); err == nil {
			t.Fatal("fresh create publish with post-commit response loss unexpectedly succeeded")
		}
		afterCreate, err := hCrash.admin.Change(ctxB, itemCrash, v1Change.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		committedV2 := afterCreate.Versions[len(afterCreate.Versions)-1]
		if committedV2.ID == v1Change.VersionID {
			t.Fatal("fresh publish after reuse recovery did not create new version with late attachment")
		}
		adminHead := nativeChangeFixtureHead("e")
		adminV3, err := hCrash.admin.PublishChangeVersion(ctxB, itemCrash, v1Change.ChangeID, tracker.PublishChangeVersion{
			Mutation:          nativeMutationKey(),
			ExpectedVersionID: committedV2.ID,
			ChangeVersionInput: tracker.ChangeVersionInput{
				BaseSHA:      committedV2.BaseSHA,
				HeadSHA:      adminHead,
				MergeBaseSHA: committedV2.MergeBaseSHA,
				Repository:   committedV2.Repository,
				Code:         tracker.ChangeArtifact{Kind: "code", URI: committedV2.Repository + "/commit/" + adminHead, SHA256: strings.Repeat("e", 64), Availability: "unverified"},
				Artifacts:    []tracker.ChangeArtifact{},
				PolicyID:     hCrash.descriptor.ID,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		restartedCreate, err := newTestScheduler(hCrash.native.Transport(), SchedulerConfig{OrganizationID: hCrash.organization, NativeProjects: map[string]tracker.ProjectID{"local": hCrash.project}, Machine: fixtureSchedulerMachine(hCrash.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: hCrash.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedCreate.RestoreCompletion(ctxB, orchestrator.SchedulingRequest{ProjectID: "local", Policy: hCrash.descriptor, Repository: nativeChangeRepository}, claimedB, preDispatchCreate); err != nil {
			t.Fatal(err)
		}
		eBCreate := restartedCreate.RunExecution(issueCrash.ID).(*nativeExecution)
		eBCreate.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eBCreate.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) { return emptyCrashDiff, true })
		if err := eBCreate.PrepareFinish(ctxB, "succeeded", msgCrash, nil); err != nil {
			t.Fatalf("PrepareFinish pre-dispatch recovery after superseding admin version failed: %v", err)
		}
		recoveredChange := eBCreate.NativeChange()
		if recoveredChange == nil || recoveredChange.Error != "" || recoveredChange.VersionID != committedV2.ID {
			t.Fatalf("recovered change = %+v, want original committed %q with no error", recoveredChange, committedV2.ID)
		}
		finalChange, err := hCrash.admin.Change(ctxB, itemCrash, v1Change.ChangeID)
		if err != nil {
			t.Fatal(err)
		}
		if finalChange.Change.CurrentVersion != adminV3.ID {
			t.Fatalf("current version = %q, want superseding admin version %q", finalChange.Change.CurrentVersion, adminV3.ID)
		}
	})

	t.Run("first publication pre-dispatch crash recovery with late attachment", func(t *testing.T) {
		t.Parallel()
		hFirst := newNativeChangeHub(t)
		issueFirst := hFirst.createInProgress(t, "First publication pre-dispatch crash")
		itemFirst := tracker.NativeWorkItemID(issueFirst.ID)
		claimedFirst := hFirst.claim(t, issueFirst.ID)
		eFirst := hFirst.scheduler.RunExecution(issueFirst.ID).(*nativeExecution)
		ctxFirst, stopFirst, err := eFirst.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stopFirst()
		headFirst := nativeChangeFixtureHead("c")
		firstDiffSource := nativeChangeDiff(headFirst, "README.md")
		eFirst.SetRepository(nativeChangeRepository)
		eFirst.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eFirst.SetDiffSource(firstDiffSource)
		if err := eFirst.Start(ctxFirst, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := eFirst.Checkpoint(ctxFirst, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: headFirst, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		msgFirst := "Complete.\n\n```json detent-signal\n{\"status\":\"complete\",\"outcome\":\"Done\"}\n```"
		baseTransport := fixtureClient(hFirst.native.Transport()).requests.Load()
		dropAfterCommit := true
		fixtureClient(hFirst.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				resp, err := baseTransport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if dropAfterCommit {
					dropAfterCommit = false
					_ = resp.Body.Close()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"response lost after first commit"}`)),
						Request:    request,
					}, nil
				}
				return resp, nil
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(hFirst.native.Transport()).requests.Store(baseTransport)

		preDispatchFirst := eFirst.CompletionState()
		if err := eFirst.PrepareFinish(ctxFirst, "succeeded", msgFirst, nil); err != nil {
			t.Fatalf("PrepareFinish with post-commit response loss failed: %v", err)
		}
		currentAfterFirst, err := hFirst.admin.CurrentChange(ctxFirst, itemFirst)
		if err != nil {
			t.Fatal(err)
		}
		if currentAfterFirst.Change.ID == "" || currentAfterFirst.Change.CurrentVersion == "" {
			t.Fatalf("expected committed first version, got %+v", currentAfterFirst.Change)
		}
		committedV1ID := currentAfterFirst.Change.CurrentVersion

		lateFirstAtt := attachment.Metadata{ID: "att_e123456789abcdef0123456789abcdef", ProjectID: string(hFirst.project), WorkItemID: issueFirst.ID, Name: "latefirst.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("5", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, hFirst.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctxFirst, string(eFirst.claim.lease.ID))
			if err != nil {
				return err
			}
			lateFirstAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctxFirst, attachmentstore.Record{OrganizationID: hFirst.organization, Metadata: lateFirstAtt, Kind: "attachment", EvidenceAttemptID: eFirst.data.AttemptID, EvidenceCaption: "Late first screenshot"})
		})

		restartedFirst, err := newTestScheduler(hFirst.native.Transport(), SchedulerConfig{OrganizationID: hFirst.organization, NativeProjects: map[string]tracker.ProjectID{"local": hFirst.project}, Machine: fixtureSchedulerMachine(hFirst.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: hFirst.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedFirst.RestoreCompletion(ctxFirst, orchestrator.SchedulingRequest{ProjectID: "local", Policy: hFirst.descriptor, Repository: nativeChangeRepository}, claimedFirst, preDispatchFirst); err != nil {
			t.Fatalf("RestoreCompletion from first pre-dispatch snapshot failed: %v", err)
		}
		eRecovered := restartedFirst.RunExecution(issueFirst.ID).(*nativeExecution)
		eRecovered.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eRecovered.SetDiffSource(firstDiffSource)
		seqBefore := eRecovered.data.Sequence
		if err := eRecovered.PrepareFinish(ctxFirst, "succeeded", msgFirst, nil); err != nil {
			t.Fatalf("recovered PrepareFinish failed: %v", err)
		}
		gotRecovered := eRecovered.NativeChange()
		if gotRecovered == nil || gotRecovered.Error != "" || gotRecovered.VersionID != committedV1ID {
			t.Fatalf("first publication pre-dispatch recovery = %+v, want original %q", gotRecovered, committedV1ID)
		}
		afterRecovery, err := hFirst.admin.Change(ctxFirst, itemFirst, currentAfterFirst.Change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterRecovery.Versions) != 1 {
			t.Fatalf("first publication recovery created extra version: %d", len(afterRecovery.Versions))
		}

		eRecovered.mu.Lock()
		eRecovered.settled = false
		eRecovered.change = nil
		eRecovered.mu.Unlock()
		if err := eRecovered.PrepareFinish(ctxFirst, "succeeded", msgFirst, nil); err != nil {
			t.Fatalf("next deliberate PrepareFinish failed: %v", err)
		}
		if eRecovered.data.Sequence != seqBefore {
			t.Fatalf("expected unchanged sequence %d, got %d", seqBefore, eRecovered.data.Sequence)
		}
		gotNext := eRecovered.NativeChange()
		if gotNext == nil || gotNext.Error != "" || gotNext.VersionID == committedV1ID {
			t.Fatalf("next deliberate generation did not publish new version with late attachment: %+v", gotNext)
		}
		afterNext, err := hFirst.admin.Change(ctxFirst, itemFirst, currentAfterFirst.Change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterNext.Versions) != 2 || len(afterNext.Versions[1].EvidenceCaptures) != 1 || afterNext.Versions[1].EvidenceCaptures[0].AttachmentID != lateFirstAtt.ID {
			t.Fatalf("next deliberate version missing late attachment: %+v", afterNext.Versions)
		}
	})

	t.Run("HTTP 429 during receipt recovery retries under original identity without creating duplicate version", func(t *testing.T) {
		t.Parallel()
		h429 := newNativeChangeHub(t)
		issue429 := h429.createInProgress(t, "Receipt probe 429 throttling")
		item429 := tracker.NativeWorkItemID(issue429.ID)
		claimed429 := h429.claim(t, issue429.ID)
		e429 := h429.scheduler.RunExecution(issue429.ID).(*nativeExecution)
		ctx429, stop429, err := e429.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop429()
		head429 := nativeChangeFixtureHead("d")
		diff429 := nativeChangeDiff(head429, "README.md")
		e429.SetRepository(nativeChangeRepository)
		e429.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		e429.SetDiffSource(diff429)
		if err := e429.Start(ctx429, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := e429.Checkpoint(ctx429, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head429, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		msg429 := "Complete.\n\n```json detent-signal\n{\"status\":\"complete\",\"outcome\":\"Done\"}\n```"
		baseTransport := fixtureClient(h429.native.Transport()).requests.Load()
		dropAfterCommit := true
		throttleCount := 0
		versionPOSTs := 0
		fixtureClient(h429.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				versionPOSTs++
				if throttleCount > 0 {
					throttleCount--
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"rate_limited","error":"too many requests"}`)),
						Request:    request,
					}, nil
				}
				resp, err := baseTransport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if dropAfterCommit {
					dropAfterCommit = false
					_ = resp.Body.Close()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"response lost after commit"}`)),
						Request:    request,
					}, nil
				}
				return resp, nil
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(h429.native.Transport()).requests.Store(baseTransport)

		preDispatch429 := e429.CompletionState()
		if err := e429.PrepareFinish(ctx429, "succeeded", msg429, nil); err != nil {
			t.Fatalf("PrepareFinish with post-commit response loss failed: %v", err)
		}
		cur429, err := h429.admin.CurrentChange(ctx429, item429)
		if err != nil {
			t.Fatal(err)
		}
		committedV1 := cur429.Change.CurrentVersion

		lateAtt := attachment.Metadata{ID: "att_f123456789abcdef0123456789abcdef", ProjectID: string(h429.project), WorkItemID: issue429.ID, Name: "late429.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("6", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, h429.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctx429, string(e429.claim.lease.ID))
			if err != nil {
				return err
			}
			lateAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctx429, attachmentstore.Record{OrganizationID: h429.organization, Metadata: lateAtt, Kind: "attachment", EvidenceAttemptID: e429.data.AttemptID, EvidenceCaption: "Late 429 screenshot"})
		})

		restarted429, err := newTestScheduler(h429.native.Transport(), SchedulerConfig{OrganizationID: h429.organization, NativeProjects: map[string]tracker.ProjectID{"local": h429.project}, Machine: fixtureSchedulerMachine(h429.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h429.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restarted429.RestoreCompletion(ctx429, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h429.descriptor, Repository: nativeChangeRepository}, claimed429, preDispatch429); err != nil {
			t.Fatal(err)
		}
		eRec429 := restarted429.RunExecution(issue429.ID).(*nativeExecution)
		eRec429.mu.Lock()
		eRec429.sourceRequired = true
		eRec429.retainedSource = nil
		eRec429.mu.Unlock()
		sourceCalls := 0
		eRec429.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			sourceCalls++
			if sourceCalls == 1 {
				return tracker.ChangeSourceCapture{}, ErrUnavailable
			}
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eRec429.SetDiffSource(diff429)

		postsBeforeBuilderErr := versionPOSTs
		diffReq, ok := diff429(ctx429)
		if !ok {
			t.Fatal("diff429 returned ok=false")
		}
		_, _, recovered, probeErr := eRec429.recoverCommittedReceipt(ctx429, eRec429.claim.source.NativeClient(), item429, cur429, diffReq)
		if !errors.Is(probeErr, ErrUnavailable) || recovered {
			t.Fatalf("recoverCommittedReceipt with unavailable source = (recovered=%v, err=%v), want (false, ErrUnavailable)", recovered, probeErr)
		}
		if sourceCalls != 1 {
			t.Fatalf("sourceCalls = %d, want 1", sourceCalls)
		}
		if versionPOSTs != postsBeforeBuilderErr {
			t.Fatalf("builder error sent %d version POSTs, want 0", versionPOSTs-postsBeforeBuilderErr)
		}
		if eRec429.publicationGeneration != 0 {
			t.Fatalf("builder error advanced publicationGeneration to %d, want 0", eRec429.publicationGeneration)
		}
		duringBuilderErr, err := h429.admin.Change(ctx429, item429, cur429.Change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(duringBuilderErr.Versions) != 1 {
			t.Fatalf("version count during builder error = %d, want 1", len(duringBuilderErr.Versions))
		}

		throttleCount = 2
		_ = eRec429.PrepareFinish(ctx429, "succeeded", msg429, nil)
		duringThrottle, err := h429.admin.Change(ctx429, item429, cur429.Change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(duringThrottle.Versions) != 1 {
			t.Fatalf("version count during 429 throttling = %d, want 1", len(duringThrottle.Versions))
		}
		throttleCount = 0
		if err := eRec429.PrepareFinish(ctx429, "succeeded", msg429, nil); err != nil {
			t.Fatalf("PrepareFinish after 429 cleared failed: %v", err)
		}
		got := eRec429.NativeChange()
		if got == nil || got.Error != "" || got.VersionID != committedV1 {
			t.Fatalf("recovered change after 429 = %+v, want original %q", got, committedV1)
		}
		afterClear, err := h429.admin.Change(ctx429, item429, cur429.Change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterClear.Versions) != 1 {
			t.Fatalf("version count after 429 recovery = %d, want 1", len(afterClear.Versions))
		}
	})

	t.Run("first publication recovery runs PR publisher for current version and refuses obsolete superseded version", func(t *testing.T) {
		t.Parallel()
		hPR := newNativeChangeHub(t)
		prevPolicyID := hPR.descriptor.ID
		desc := hPR.descriptor
		desc.Gates.GitHubPullRequest = true
		hPR.descriptor = desc.WithID()
		if _, err := hPR.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: prevPolicyID, Policy: hPR.descriptor}); err != nil {
			t.Fatal(err)
		}
		issuePR := hPR.createInProgress(t, "PR gate recovery")
		itemPR := tracker.NativeWorkItemID(issuePR.ID)
		claimedPR := hPR.claim(t, issuePR.ID)
		ePR := hPR.scheduler.RunExecution(issuePR.ID).(*nativeExecution)
		ctxPR, stopPR, err := ePR.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stopPR()
		headPR := nativeChangeFixtureHead("c")
		diffPR := nativeChangeDiff(headPR, "README.md")
		ePR.SetRepository(nativeChangeRepository)
		ePR.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		ePR.SetDiffSource(diffPR)
		if err := ePR.Start(ctxPR, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := ePR.Checkpoint(ctxPR, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: headPR, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		msgPR := "Complete.\n\n```json detent-signal\n{\"status\":\"complete\",\"outcome\":\"Done\"}\n```"
		baseTransport := fixtureClient(hPR.native.Transport()).requests.Load()
		dropAfterCommit := true
		fixtureClient(hPR.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") {
				resp, err := baseTransport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if dropAfterCommit {
					dropAfterCommit = false
					_ = resp.Body.Close()
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","error":"response lost after commit"}`)),
						Request:    request,
					}, nil
				}
				return resp, nil
			}
			return baseTransport.RoundTrip(request)
		}))
		defer fixtureClient(hPR.native.Transport()).requests.Store(baseTransport)

		preDispatchPR := ePR.CompletionState()
		if err := ePR.PrepareFinish(ctxPR, "succeeded", msgPR, nil); err != nil {
			t.Fatalf("PrepareFinish with post-commit response loss failed: %v", err)
		}
		curPR, err := hPR.admin.CurrentChange(ctxPR, itemPR)
		if err != nil {
			t.Fatal(err)
		}
		committedV1 := curPR.Versions[0]

		restartedCurrent, err := newTestScheduler(hPR.native.Transport(), SchedulerConfig{OrganizationID: hPR.organization, NativeProjects: map[string]tracker.ProjectID{"local": hPR.project}, Machine: fixtureSchedulerMachine(hPR.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: hPR.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedCurrent.RestoreCompletion(ctxPR, orchestrator.SchedulingRequest{ProjectID: "local", Policy: hPR.descriptor, Repository: nativeChangeRepository}, claimedPR, preDispatchPR); err != nil {
			t.Fatal(err)
		}
		eRecCurrent := restartedCurrent.RunExecution(issuePR.ID).(*nativeExecution)
		eRecCurrent.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eRecCurrent.SetDiffSource(diffPR)
		prCalls := 0
		var prVersionIDs []string
		eRecCurrent.SetPublicationSource(func(pubCtx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
			prCalls++
			prVersionIDs = append(prVersionIDs, version.ID)
			if prCalls == 1 {
				return workspace.GitHubPublication{}, forgeavailability.ErrUnavailable
			}
			pub := workspace.GitHubPublication{
				Repository: version.Repository,
				BaseRef:    "main",
				Branch:     "detent/test-pr",
				HeadSHA:    version.HeadSHA,
				External:   tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: version.Repository + "/pull/42"},
			}
			if err := opts.PublicationEffect(pubCtx, "pr_create", "confirmed", pub); err != nil {
				return workspace.GitHubPublication{}, err
			}
			return pub, nil
		})
		if err := eRecCurrent.PrepareFinish(ctxPR, "succeeded", msgPR, nil); err != nil {
			t.Fatalf("first PrepareFinish with transient PR outage failed: %v", err)
		}
		if eRecCurrent.settled {
			t.Fatal("PrepareFinish settled despite transient PR outage")
		}
		latePRAtt := attachment.Metadata{ID: "att_0223456789abcdef0123456789abcdef", ProjectID: string(hPR.project), WorkItemID: issuePR.ID, Name: "latepr.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("7", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, hPR.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctxPR, string(ePR.claim.lease.ID))
			if err != nil {
				return err
			}
			latePRAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctxPR, attachmentstore.Record{OrganizationID: hPR.organization, Metadata: latePRAtt, Kind: "attachment", EvidenceAttemptID: ePR.data.AttemptID, EvidenceCaption: "Late PR retry screenshot"})
		})
		if err := eRecCurrent.PrepareFinish(ctxPR, "succeeded", msgPR, nil); err != nil {
			t.Fatalf("retry PrepareFinish on current recovered version with PR gate failed: %v", err)
		}
		if prCalls != 2 || prVersionIDs[0] != committedV1.ID || prVersionIDs[1] != committedV1.ID {
			t.Fatalf("PR publisher calls = %d versions=%v, want 2 calls on %q", prCalls, prVersionIDs, committedV1.ID)
		}
		afterPRRetry, err := hPR.admin.Change(ctxPR, itemPR, curPR.Change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterPRRetry.Versions) != 1 {
			t.Fatalf("version count after PR retry with late attachment = %d, want 1", len(afterPRRetry.Versions))
		}
		if !eRecCurrent.settled || eRecCurrent.settledPublication() == nil || eRecCurrent.settledPublication().External.ID != "42" {
			t.Fatalf("expected settled PR publication receipt, got settled=%v pub=%+v change=%+v", eRecCurrent.settled, eRecCurrent.settledPublication(), eRecCurrent.NativeChange())
		}

		supersedingHead := nativeChangeFixtureHead("f")
		if _, err := hPR.admin.PublishChangeVersion(ctxPR, itemPR, curPR.Change.ID, tracker.PublishChangeVersion{
			Mutation:          nativeMutationKey(),
			ExpectedVersionID: committedV1.ID,
			ChangeVersionInput: tracker.ChangeVersionInput{
				BaseSHA:      committedV1.BaseSHA,
				HeadSHA:      supersedingHead,
				MergeBaseSHA: committedV1.MergeBaseSHA,
				Repository:   committedV1.Repository,
				Code:         tracker.ChangeArtifact{Kind: "code", URI: committedV1.Repository + "/commit/" + supersedingHead, SHA256: strings.Repeat("f", 64), Availability: "unverified"},
				Artifacts:    []tracker.ChangeArtifact{},
				PolicyID:     hPR.descriptor.ID,
			},
		}); err != nil {
			t.Fatal(err)
		}
		restartedObsolete, err := newTestScheduler(hPR.native.Transport(), SchedulerConfig{OrganizationID: hPR.organization, NativeProjects: map[string]tracker.ProjectID{"local": hPR.project}, Machine: fixtureSchedulerMachine(hPR.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: hPR.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedObsolete.RestoreCompletion(ctxPR, orchestrator.SchedulingRequest{ProjectID: "local", Policy: hPR.descriptor, Repository: nativeChangeRepository}, claimedPR, preDispatchPR); err != nil {
			t.Fatal(err)
		}
		eRecObsolete := restartedObsolete.RunExecution(issuePR.ID).(*nativeExecution)
		eRecObsolete.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eRecObsolete.SetDiffSource(diffPR)
		obsoleteCalls := 0
		eRecObsolete.SetPublicationSource(func(_ context.Context, version tracker.ChangeVersion, _ workspace.LandOptions) (workspace.GitHubPublication, error) {
			obsoleteCalls++
			return workspace.GitHubPublication{
				Repository: version.Repository,
				Branch:     "detent/obsolete-pr",
				External:   tracker.ChangeExternalReference{Provider: "github", ID: "99", URL: version.Repository + "/pull/99"},
			}, nil
		})
		_ = eRecObsolete.PrepareFinish(ctxPR, "succeeded", msgPR, nil)
		if obsoleteCalls != 0 {
			t.Fatalf("PR publisher called %d times for obsolete superseded version, want 0", obsoleteCalls)
		}
		if eRecObsolete.settledPublication() != nil || eRecObsolete.NativeChange() == nil || eRecObsolete.NativeChange().VersionError == "" {
			t.Fatalf("expected refusal to publish obsolete PR version, got pub=%+v change=%+v", eRecObsolete.settledPublication(), eRecObsolete.NativeChange())
		}
	})

	t.Run("PR outage after publishing over existing admin version with nil recoveredSource retries without duplicate version", func(t *testing.T) {
		t.Parallel()
		hEx := newNativeChangeHub(t)
		prevPolicyID := hEx.descriptor.ID
		desc := hEx.descriptor
		desc.Gates.GitHubPullRequest = true
		hEx.descriptor = desc.WithID()
		if _, err := hEx.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: prevPolicyID, Policy: hEx.descriptor}); err != nil {
			t.Fatal(err)
		}
		issueEx := hEx.createInProgress(t, "PR outage over existing admin version")
		itemEx := tracker.NativeWorkItemID(issueEx.ID)
		claimedEx := hEx.claim(t, issueEx.ID)
		adminHead := nativeChangeFixtureHead("a")
		adminBase := strings.Repeat("0", 40)
		createdChange, err := hEx.admin.CreateChange(t.Context(), itemEx, tracker.CreateChange{
			Mutation: nativeMutationKey(),
			Title:    "Admin change",
			Body:     "Initial admin version",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hEx.admin.PublishChangeVersion(t.Context(), itemEx, createdChange.ID, tracker.PublishChangeVersion{
			Mutation: nativeMutationKey(),
			ChangeVersionInput: tracker.ChangeVersionInput{
				BaseSHA:      adminBase,
				HeadSHA:      adminHead,
				MergeBaseSHA: adminBase,
				Repository:   nativeChangeRepository,
				Code:         tracker.ChangeArtifact{Kind: "code", URI: nativeChangeRepository + "/commit/" + adminHead, SHA256: strings.Repeat("a", 64), Availability: "unverified"},
				Artifacts:    []tracker.ChangeArtifact{},
				PolicyID:     hEx.descriptor.ID,
			},
		}); err != nil {
			t.Fatal(err)
		}
		eEx := hEx.scheduler.RunExecution(issueEx.ID).(*nativeExecution)
		ctxEx, stopEx, err := eEx.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stopEx()
		codeHead := nativeChangeFixtureHead("b")
		diffEx := nativeChangeDiff(codeHead, "README.md")
		eEx.SetRepository(nativeChangeRepository)
		eEx.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eEx.SetDiffSource(diffEx)
		if err := eEx.Start(ctxEx, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := eEx.Checkpoint(ctxEx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: codeHead, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		var prVersionIDs []string
		eEx.SetPublicationSource(func(_ context.Context, version tracker.ChangeVersion, _ workspace.LandOptions) (workspace.GitHubPublication, error) {
			prVersionIDs = append(prVersionIDs, version.ID)
			return workspace.GitHubPublication{}, forgeavailability.ErrUnavailable
		})
		msgEx := "Complete.\n\n```json detent-signal\n{\"status\":\"complete\",\"outcome\":\"Done\"}\n```"
		if err := eEx.PrepareFinish(ctxEx, "succeeded", msgEx, nil); err != nil {
			t.Fatalf("PrepareFinish with PR outage failed: %v", err)
		}
		if eEx.settled || len(prVersionIDs) != 1 {
			t.Fatalf("expected unsettled PR outage after 1 publisher call, got settled=%v calls=%v", eEx.settled, prVersionIDs)
		}
		committedV2ID := prVersionIDs[0]

		lateExAtt := attachment.Metadata{ID: "att_0323456789abcdef0123456789abcdef", ProjectID: string(hEx.project), WorkItemID: issueEx.ID, Name: "lateex.png", ContentType: "image/png", Size: 100, SHA256: strings.Repeat("8", 64), Width: 2, Height: 2, CreatedAt: time.Now().UTC()}
		testsupport.NativeChangeWrite(t, hEx.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctxEx, string(eEx.claim.lease.ID))
			if err != nil {
				return err
			}
			lateExAtt.Uploader = identity.TokenID
			return w.CreateAttachment(ctxEx, attachmentstore.Record{OrganizationID: hEx.organization, Metadata: lateExAtt, Kind: "attachment", EvidenceAttemptID: eEx.data.AttemptID, EvidenceCaption: "Late existing-version screenshot"})
		})

		savedEx := eEx.CompletionState()
		restartedEx, err := newTestScheduler(hEx.native.Transport(), SchedulerConfig{OrganizationID: hEx.organization, NativeProjects: map[string]tracker.ProjectID{"local": hEx.project}, Machine: fixtureSchedulerMachine(hEx.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: hEx.leaseHold})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restartedEx.RestoreCompletion(ctxEx, orchestrator.SchedulingRequest{ProjectID: "local", Policy: hEx.descriptor, Repository: nativeChangeRepository}, claimedEx, savedEx); err != nil {
			t.Fatal(err)
		}
		eExRetry := restartedEx.RunExecution(issueEx.ID).(*nativeExecution)
		eExRetry.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		eExRetry.SetDiffSource(diffEx)
		eExRetry.SetPublicationSource(func(pubCtx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
			prVersionIDs = append(prVersionIDs, version.ID)
			pub := workspace.GitHubPublication{
				Repository: version.Repository,
				BaseRef:    "main",
				Branch:     "detent/existing-pr",
				HeadSHA:    version.HeadSHA,
				External:   tracker.ChangeExternalReference{Provider: "github", ID: "77", URL: version.Repository + "/pull/77"},
			}
			if err := opts.PublicationEffect(pubCtx, "pr_create", "confirmed", pub); err != nil {
				return workspace.GitHubPublication{}, err
			}
			return pub, nil
		})
		baseExTransport := fixtureClient(hEx.native.Transport()).requests.Load()
		throttleReplay := true
		fixtureClient(hEx.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/versions") && throttleReplay {
				throttleReplay = false
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":"rate_limited","error":"too many requests"}`)),
					Request:    request,
				}, nil
			}
			return baseExTransport.RoundTrip(request)
		}))
		defer fixtureClient(hEx.native.Transport()).requests.Store(baseExTransport)

		if err := eExRetry.PrepareFinish(ctxEx, "succeeded", msgEx, nil); err != nil {
			t.Fatalf("throttled retry PrepareFinish failed: %v", err)
		}
		if eExRetry.settled || eExRetry.pendingVersionPublish == nil {
			t.Fatalf("expected throttled replay to stay unsettled with pendingVersionPublish preserved, got settled=%v pending=%+v", eExRetry.settled, eExRetry.pendingVersionPublish)
		}
		if err := eExRetry.PrepareFinish(ctxEx, "succeeded", msgEx, nil); err != nil {
			t.Fatalf("retry PrepareFinish after lifting 429 failed: %v", err)
		}
		if len(prVersionIDs) != 2 || prVersionIDs[0] != committedV2ID || prVersionIDs[1] != committedV2ID {
			t.Fatalf("PR publisher version IDs = %v, want 2 calls on %q", prVersionIDs, committedV2ID)
		}
		if !eExRetry.settled || eExRetry.settledPublication() == nil || eExRetry.settledPublication().External.ID != "77" {
			t.Fatalf("expected settled PR #77 receipt, got settled=%v pub=%+v", eExRetry.settled, eExRetry.settledPublication())
		}
		afterEx, err := hEx.admin.Change(ctxEx, itemEx, createdChange.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterEx.Versions) != 2 {
			t.Fatalf("version count after PR retry over admin version = %d, want 2", len(afterEx.Versions))
		}
	})
}

func TestVersionEvidenceInputsBoundsToMaxArtifacts(t *testing.T) {
	t.Parallel()
	e := &nativeExecution{
		data: tracker.NativeRunData{
			Identity: &tracker.NativeExecutionIdentity{Role: runner.RoleRework},
		},
	}
	version := tracker.ChangeVersion{}
	for i := range 70 {
		version.EvidenceCaptures = append(version.EvidenceCaptures, tracker.ChangeEvidenceCapture{
			AttachmentID: fmt.Sprintf("att_%032x", 70-i),
			AttemptID:    "att_1",
		})
		version.Artifacts = append(version.Artifacts, tracker.ChangeArtifact{
			Kind:         "log",
			URI:          fmt.Sprintf("https://example.invalid/log-%02d.txt", i+1),
			SHA256:       strings.Repeat("a", 64),
			Availability: "available",
		})
	}
	_, evidence, artifacts := e.versionEvidenceInputs(version, "Outcome")
	maxAllowed := changerequest.MaxArtifacts - 1
	if len(evidence) != maxAllowed {
		t.Fatalf("len(evidence) = %d, want %d", len(evidence), maxAllowed)
	}
	if len(artifacts) != maxAllowed {
		t.Fatalf("len(artifacts) = %d, want %d", len(artifacts), maxAllowed)
	}
	if evidence[len(evidence)-1] != fmt.Sprintf("att_%032x", 1) {
		t.Fatalf("latest evidence = %q, want newest chronological ID %q", evidence[len(evidence)-1], fmt.Sprintf("att_%032x", 1))
	}
	if evidence[0] != fmt.Sprintf("att_%032x", maxAllowed) {
		t.Fatalf("oldest kept evidence = %q, want %q", evidence[0], fmt.Sprintf("att_%032x", maxAllowed))
	}
	if artifacts[len(artifacts)-1].URI != "https://example.invalid/log-70.txt" {
		t.Fatalf("latest artifact = %q, want newest URI", artifacts[len(artifacts)-1].URI)
	}
}

func TestPublicationRetainsAttemptEvidenceOverflow(t *testing.T) {
	ctx := t.Context()
	h := newNativeChangeHub(t, true)
	issue := h.createInProgress(t, "Overflow evidence publication")
	item := tracker.NativeWorkItemID(issue.ID)
	otherIssue := h.createInProgress(t, "Foreign evidence issue")
	h.claim(t, issue.ID)
	e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	e.SetRepository(nativeChangeRepository)
	e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
		return nativeChangeSourceFixture(ctx, t, base, head), nil
	})
	if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	head := nativeChangeFixtureHead("c")
	diffSource := nativeChangeDiff(head, "README.md")
	e.SetDiffSource(diffSource)
	if err := e.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatal(err)
	}
	diff, _ := diffSource(ctx)
	change, err := h.admin.CreateChange(ctx, item, tracker.CreateChange{Mutation: nativeMutationKey(), Title: "Overflow change", Body: "Human body"})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("f", 64)
	baseTime := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)

	var uploader string
	testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
		identity, err := w.RunnerForLease(ctx, string(e.claim.lease.ID))
		if err != nil {
			return err
		}
		uploader = identity.TokenID
		return nil
	})
	seedBatch := func(records []attachmentstore.Record) {
		t.Helper()
		testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
			for _, rec := range records {
				if err := w.CreateAttachment(ctx, rec); err != nil {
					return err
				}
			}
			return nil
		})
	}
	makeRec := func(id, workItem, attempt string, createdAt time.Time) attachmentstore.Record {
		return attachmentstore.Record{
			OrganizationID:    h.organization,
			Kind:              "attachment",
			EvidenceAttemptID: attempt,
			EvidenceCaption:   "Capture " + id,
			Metadata: attachment.Metadata{
				ID: id, ProjectID: string(h.project), WorkItemID: workItem,
				Name: "screen.png", ContentType: "image/png", Size: 64, SHA256: sha, Width: 2, Height: 2,
				Uploader: uploader, CreatedAt: createdAt,
			},
		}
	}

	foreignID := "att_99000000000000000000000000000001"
	seedBatch([]attachmentstore.Record{makeRec(foreignID, otherIssue.ID, "", baseTime)})

	t.Run("205 uploads keeps newest capture and sees 206th upload", func(t *testing.T) {
		batch := make([]attachmentstore.Record, 0, 205)
		for i := 1; i <= 205; i++ {
			id := fmt.Sprintf("att_20%030x", i)
			batch = append(batch, makeRec(id, issue.ID, e.data.AttemptID, baseTime.Add(time.Duration(i)*time.Second)))
		}
		seedBatch(batch)
		req, err := e.buildPublishChangeVersionRequest(ctx, h.native, item, change.ID, "", nil, diff, "Outcome 205", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		v1, err := h.native.PublishChangeVersion(ctx, item, change.ID, req)
		if err != nil {
			t.Fatalf("PublishChangeVersion(205) error = %v", err)
		}
		if len(v1.Artifacts) != changerequest.MaxArtifacts-1 || len(v1.EvidenceCaptures) != changerequest.MaxArtifacts-1 {
			t.Fatalf("v1 counts = artifacts:%d captures:%d, want %d", len(v1.Artifacts), len(v1.EvidenceCaptures), changerequest.MaxArtifacts-1)
		}
		id205 := fmt.Sprintf("att_20%030x", 205)
		if !slices.ContainsFunc(v1.EvidenceCaptures, func(c tracker.ChangeEvidenceCapture) bool { return c.AttachmentID == id205 }) {
			t.Fatalf("v1 missing 205th capture %q", id205)
		}
		id206 := fmt.Sprintf("att_20%030x", 206)
		seedBatch([]attachmentstore.Record{makeRec(id206, issue.ID, e.data.AttemptID, baseTime.Add(206*time.Second))})
		req2 := req
		req2.ExpectedVersionID = v1.ID
		req2.IdempotencyKey = nativeMutationKey().IdempotencyKey
		v2, err := h.native.PublishChangeVersion(ctx, item, change.ID, req2)
		if err != nil {
			t.Fatalf("PublishChangeVersion(206) error = %v", err)
		}
		if v2.ID == v1.ID {
			t.Fatal("206th upload reused stale version")
		}
		if !slices.ContainsFunc(v2.EvidenceCaptures, func(c tracker.ChangeEvidenceCapture) bool { return c.AttachmentID == id206 }) {
			t.Fatalf("v2 missing 206th capture %q", id206)
		}
	})

	t.Run("reverse-ordered 70 carried IDs selects by created_at and enforces ownership on all IDs", func(t *testing.T) {
		if err := e.Finish(ctx, "succeeded"); err != nil {
			t.Fatal(err)
		}
		if err := h.scheduler.ReleaseClaim(ctx, issue.ID, "completed"); err != nil {
			t.Fatal(err)
		}
		h.move(t, issue.ID, "In Review")
		detail, err := h.admin.Change(ctx, item, change.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.admin.ReviewChange(ctx, item, change.ID, detail.Change.CurrentVersion, tracker.ReviewChange{
			Mutation: nativeMutationKey(),
			Decision: "changes_requested",
			Body:     "Rework for overflow check",
		}); err != nil {
			t.Fatal(err)
		}
		h.claim(t, issue.ID)
		e = h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		e.SetRepository(nativeChangeRepository)
		e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
			return nativeChangeSourceFixture(ctx, t, base, head), nil
		})
		if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: runner.RoleRework, Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		e.SetDiffSource(diffSource)
		if err := e.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "resume_session", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
			t.Fatal(err)
		}
		var reworkUploader string
		testsupport.NativeChangeWrite(t, h.config, func(w tenantstore.Writer) error {
			identity, err := w.RunnerForLease(ctx, string(e.claim.lease.ID))
			if err != nil {
				return err
			}
			reworkUploader = identity.TokenID
			return nil
		})
		uploader = reworkUploader

		carriedBatch := make([]attachmentstore.Record, 0, 70)
		carriedIDs := make([]string, 0, 70)
		for i := range 70 {
			id := fmt.Sprintf("att_30%030x", i+1)
			createdAt := baseTime.Add(time.Hour + time.Duration(70-i)*time.Second)
			carriedBatch = append(carriedBatch, makeRec(id, issue.ID, detail.Versions[0].AttemptID, createdAt))
			carriedIDs = append(carriedIDs, id)
		}
		seedBatch(carriedBatch)

		req, err := e.buildPublishChangeVersionRequest(ctx, h.native, item, change.ID, detail.Change.CurrentVersion, nil, diff, "Reverse carried", carriedIDs, nil)
		if err != nil {
			t.Fatal(err)
		}
		v3, err := h.native.PublishChangeVersion(ctx, item, change.ID, req)
		if err != nil {
			t.Fatalf("PublishChangeVersion(70 reverse carried) error = %v", err)
		}
		if len(v3.EvidenceCaptures) != changerequest.MaxArtifacts-1 {
			t.Fatalf("len(v3.EvidenceCaptures) = %d, want %d", len(v3.EvidenceCaptures), changerequest.MaxArtifacts-1)
		}
		if !slices.ContainsFunc(v3.EvidenceCaptures, func(c tracker.ChangeEvidenceCapture) bool { return c.AttachmentID == carriedIDs[0] }) {
			t.Fatalf("newest by created_at %q (smallest ID) was dropped", carriedIDs[0])
		}
		if slices.ContainsFunc(v3.EvidenceCaptures, func(c tracker.ChangeEvidenceCapture) bool { return c.AttachmentID == carriedIDs[69] }) {
			t.Fatalf("oldest by created_at %q (largest ID) should have been dropped", carriedIDs[69])
		}

		foreignCarried := slices.Clone(carriedIDs)
		foreignCarried[0] = foreignID
		reqForeign := req
		reqForeign.ExpectedVersionID = v3.ID
		reqForeign.IdempotencyKey = nativeMutationKey().IdempotencyKey
		reqForeign.EvidenceAttachmentIDs = foreignCarried
		_, err = h.native.PublishChangeVersion(ctx, item, change.ID, reqForeign)
		var apiErr *api.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
			t.Fatalf("foreign ID in 70 carried IDs error = %v, want HTTP 422", err)
		}

		newBatch := make([]attachmentstore.Record, 0, 30)
		for i := range 30 {
			id := fmt.Sprintf("att_40%030x", i+1)
			newBatch = append(newBatch, makeRec(id, issue.ID, e.data.AttemptID, baseTime.Add(2*time.Hour+time.Duration(i)*time.Second)))
		}
		seedBatch(newBatch)
		oldestFifty := carriedIDs[20:]
		oldestCarried := carriedBatch[69].Metadata
		ordinary := []tracker.ChangeArtifact{
			{Kind: "log", URI: "https://example.invalid/build-0.log", SHA256: sha, Availability: "available"},
			{Kind: "log", URI: "https://example.invalid/build-1.log", SHA256: sha, Availability: "available"},
		}
		reqOutcome := req
		reqOutcome.ExpectedVersionID = v3.ID
		reqOutcome.IdempotencyKey = nativeMutationKey().IdempotencyKey
		reqOutcome.EvidenceAttachmentIDs = oldestFifty
		reqOutcome.Artifacts = ordinary
		reqOutcome.Outcome = "Verified oldest screenshot " + oldestCarried.Markdown(string(h.organization))
		v4, err := h.native.PublishChangeVersion(ctx, item, change.ID, reqOutcome)
		if err != nil {
			t.Fatalf("PublishChangeVersion(50+30+2+outcome) error = %v", err)
		}
		if len(v4.Artifacts) != changerequest.MaxArtifacts-1 || len(v4.EvidenceCaptures) != changerequest.MaxArtifacts-3 {
			t.Fatalf("v4 counts = artifacts:%d captures:%d, want %d/%d", len(v4.Artifacts), len(v4.EvidenceCaptures), changerequest.MaxArtifacts-1, changerequest.MaxArtifacts-3)
		}
		if !slices.ContainsFunc(v4.EvidenceCaptures, func(c tracker.ChangeEvidenceCapture) bool { return c.AttachmentID == oldestCarried.ID }) {
			t.Fatalf("Outcome-linked oldest carried capture %q missing", oldestCarried.ID)
		}
		if !slices.ContainsFunc(v4.Artifacts, func(a tracker.ChangeArtifact) bool { return a.URI == "attachment:"+oldestCarried.ID }) {
			t.Fatalf("Outcome-linked oldest carried artifact %q missing", oldestCarried.ID)
		}
		if !strings.Contains(v4.Outcome, oldestCarried.ID) {
			t.Fatalf("Outcome link missing %q: %q", oldestCarried.ID, v4.Outcome)
		}
	})
}
