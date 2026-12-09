package changeapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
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
