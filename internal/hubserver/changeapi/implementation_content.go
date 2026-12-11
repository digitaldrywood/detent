package changeapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations/contenthttp"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func validateImplementationContent(scope hubscope.NativeScope, request tracker.PublishChangeVersion) error {
	if len(request.Outcome) > workpad.MaxFinalSummaryBytes || strings.ContainsRune(request.Outcome, 0) {
		return hubapi.NativePublicInvalid("Implementation outcome exceeds the supported description format")
	}
	if (request.Outcome != "" || len(request.EvidenceAttachmentIDs) != 0) && (scope.Credential.Scope != hubapi.APIScopeWorker || !scope.Credential.Runner.Valid()) {
		return hubapi.NativePublicInvalid("Implementation outcome and evidence require a fenced runner publication")
	}
	return nil
}

type implementationEvidenceRequest struct {
	ids      []string
	explicit map[string]bool
}

func implementationEvidenceIDs(scope hubscope.NativeScope, request tracker.PublishChangeVersion, run *PreparedVersionRun) (implementationEvidenceRequest, error) {
	if request.Outcome == "" && len(request.EvidenceAttachmentIDs) == 0 {
		return implementationEvidenceRequest{}, nil
	}
	if run == nil || run.diff == nil || run.authority.Event.Data.Identity == nil {
		return implementationEvidenceRequest{}, hubapi.NativePublicInvalid("Implementation content must belong to the active publishing attempt")
	}
	role := run.authority.Event.Data.Identity.Role
	if role != "code" && role != "rework" {
		return implementationEvidenceRequest{}, hubapi.NativePublicInvalid("Implementation content requires a code or rework attempt")
	}
	refs, err := contenthttp.CloudContentAttachmentReferences(request.Outcome, scope)
	if err != nil {
		var refusal *attachment.VisualReferenceError
		if errors.As(err, &refusal) {
			return implementationEvidenceRequest{}, hubapi.NativePublicInvalid(fmt.Sprintf("outcome block %d: %s", refusal.Block, attachment.VisualReferenceMessage))
		}
		return implementationEvidenceRequest{}, err
	}
	explicit := make(map[string]bool, len(request.EvidenceAttachmentIDs))
	ids := slices.Clone(request.EvidenceAttachmentIDs)
	for _, id := range request.EvidenceAttachmentIDs {
		explicit[id] = true
	}
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(explicit)+1 > changerequest.MaxArtifacts {
		return implementationEvidenceRequest{}, hubapi.NativePublicInvalid("At most 64 artifact references are permitted")
	}
	for _, id := range ids {
		if _, valid := attachment.URIReference("attachment:"+id, "", ""); !valid {
			return implementationEvidenceRequest{}, hubapi.NativePublicInvalid("Invalid implementation evidence attachment identity")
		}
	}
	return implementationEvidenceRequest{ids: ids, explicit: explicit}, nil
}

func publishingImplementationRun(run *PreparedVersionRun) bool {
	if run == nil || run.diff == nil || run.authority.Event.Data.Identity == nil {
		return false
	}
	role := run.authority.Event.Data.Identity.Role
	return role == "code" || role == "rework"
}

func attemptEvidenceIDs(records []attachmentstore.Record) []string {
	if len(records) == 0 {
		return nil
	}
	ids := make([]string, 0, len(records))
	for _, record := range records {
		if record.Metadata.ID != "" {
			ids = append(ids, record.Metadata.ID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func sameHeadVersionReusable(current *tracker.ChangeVersion, request tracker.PublishChangeVersion, desc policy.Descriptor, reviewPolicy tracker.ChangeReviewPolicy, captures []tracker.ChangeEvidenceCapture) bool {
	if current == nil || current.AttemptID == "" || len(request.ReviewDispositions) != 0 {
		return false
	}
	if current.HeadSHA != request.HeadSHA || current.BaseSHA != request.BaseSHA || current.Outcome != request.Outcome || current.Policy.ID != request.PolicyID || current.Policy.ID != desc.ID || current.ReviewPolicy.ID != reviewPolicy.ID {
		return false
	}
	return slices.Equal(current.EvidenceCaptures, captures)
}

func mergeAttemptEvidenceIDs(req implementationEvidenceRequest, records []attachmentstore.Record) (implementationEvidenceRequest, error) {
	if len(records) == 0 {
		return req, nil
	}
	explicit := make(map[string]bool, len(req.explicit)+len(records))
	for id := range req.explicit {
		explicit[id] = true
	}
	ids := slices.Clone(req.ids)
	for _, record := range records {
		id := record.Metadata.ID
		if id == "" {
			continue
		}
		explicit[id] = true
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(explicit)+1 > changerequest.MaxArtifacts {
		return implementationEvidenceRequest{}, hubapi.NativePublicInvalid("At most 64 artifact references are permitted")
	}
	for _, id := range ids {
		if _, valid := attachment.URIReference("attachment:"+id, "", ""); !valid {
			return implementationEvidenceRequest{}, hubapi.NativePublicInvalid("Invalid implementation evidence attachment identity")
		}
	}
	return implementationEvidenceRequest{ids: ids, explicit: explicit}, nil
}

type implementationEvidence struct {
	artifact tracker.ChangeArtifact
	capture  tracker.ChangeEvidenceCapture
}

type implementationAttachments struct {
	evidence []implementationEvidence
	retained []string
}

func readImplementationEvidence(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, req implementationEvidenceRequest, read func(context.Context, tracker.ProjectID, string) (attachmentstore.Record, error)) (implementationAttachments, error) {
	var result implementationAttachments
	for _, id := range req.ids {
		row, err := read(ctx, scope.Project, id)
		if errors.Is(err, corestore.ErrNotFound) {
			return implementationAttachments{}, hubapi.NativePublicInvalid("Implementation evidence must be a retained attachment of this work item")
		}
		if err != nil {
			return implementationAttachments{}, err
		}
		meta := row.Metadata
		if row.OrganizationID != scope.Organization || meta.ProjectID != string(scope.Project) || meta.WorkItemID != string(item) ||
			meta.ID != id || meta.Validate() != nil || row.Kind != "attachment" ||
			meta.AuthorizedPrincipal != "" || row.PendingContent != nil {
			return implementationAttachments{}, hubapi.NativePublicInvalid("Implementation evidence must be a retained attachment of this work item")
		}
		available := meta.DeletedAt == nil && row.ObjectDeletedAt == nil
		if row.EvidenceAttemptID == "" {
			if req.explicit[id] {
				return implementationAttachments{}, hubapi.NativePublicInvalid("Implementation evidence must be a retained attachment of this work item")
			}
			if available {
				result.retained = append(result.retained, id)
			}
			continue
		}
		availability := "available"
		if !available {
			availability = "missing"
		} else {
			result.retained = append(result.retained, id)
		}
		kind := "log"
		switch meta.ContentType {
		case "image/png", "image/jpeg", "application/pdf":
			kind = "artifact"
		}
		result.evidence = append(result.evidence, implementationEvidence{
			artifact: tracker.ChangeArtifact{Kind: kind, URI: "attachment:" + id, SHA256: meta.SHA256, Availability: availability},
			capture:  tracker.ChangeEvidenceCapture{AttachmentID: id, AttemptID: row.EvidenceAttemptID, Caption: row.EvidenceCaption},
		})
	}
	return result, nil
}

func nonEvidenceArtifacts(scope hubscope.NativeScope, base []tracker.ChangeArtifact, evidence []implementationEvidence) []tracker.ChangeArtifact {
	if len(evidence) == 0 || len(base) == 0 {
		return base
	}
	owned := make(map[string]bool, len(evidence))
	for _, retained := range evidence {
		owned[retained.capture.AttachmentID] = true
	}
	remaining := make([]tracker.ChangeArtifact, 0, len(base))
	for _, artifact := range base {
		if ref, ok := attachment.URIReference(artifact.URI, string(scope.Organization), string(scope.Project)); ok && owned[ref.ID] {
			continue
		}
		remaining = append(remaining, artifact)
	}
	return remaining
}

func mergeImplementationEvidence(scope hubscope.NativeScope, base []tracker.ChangeArtifact, evidence []implementationEvidence) ([]tracker.ChangeArtifact, []tracker.ChangeEvidenceCapture, error) {
	if len(evidence) == 0 {
		return slices.Clone(base), nil, nil
	}
	byID := make(map[string]tracker.ChangeArtifact, len(evidence))
	for _, retained := range evidence {
		byID[retained.capture.AttachmentID] = retained.artifact
	}
	merged := make([]tracker.ChangeArtifact, 0, len(base)+len(evidence))
	included := make(map[string]bool, len(evidence))
	for _, artifact := range base {
		if ref, ok := attachment.URIReference(artifact.URI, string(scope.Organization), string(scope.Project)); ok {
			if retained, ok := byID[ref.ID]; ok {
				if !included[ref.ID] {
					merged = append(merged, retained)
					included[ref.ID] = true
				}
				continue
			}
		}
		merged = append(merged, artifact)
	}
	captures := make([]tracker.ChangeEvidenceCapture, 0, len(evidence))
	for _, retained := range evidence {
		if !included[retained.capture.AttachmentID] {
			merged = append(merged, retained.artifact)
			included[retained.capture.AttachmentID] = true
		}
		captures = append(captures, retained.capture)
	}
	if len(merged)+1 > changerequest.MaxArtifacts {
		return nil, nil, hubapi.NativePublicInvalid("At most 64 artifact references are permitted")
	}
	return merged, captures, nil
}

func bindImplementationEvidence(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, item tracker.NativeWorkItemID, req implementationEvidenceRequest, expected implementationAttachments) error {
	if len(req.ids) == 0 {
		return nil
	}
	locker, ok := w.(attachmentstore.LockingReader)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	current, err := readImplementationEvidence(ctx, scope, item, req, locker.LockAttachment)
	if err != nil {
		return err
	}
	if !slices.Equal(expected.evidence, current.evidence) || !slices.Equal(expected.retained, current.retained) {
		return corestore.ErrRevisionConflict
	}
	for _, id := range current.retained {
		if err := w.BindAttachment(ctx, attachmentstore.Reference{ProjectID: scope.Project, AttachmentID: id, WorkItemID: item, RetainWithWorkItem: true}); err != nil {
			return err
		}
	}
	return nil
}

func describeImplementation(change *tracker.ChangeRequest, version tracker.ChangeVersion) {
	if version.ID != change.CurrentVersion || version.Outcome == "" {
		return
	}
	if change.Body != "" {
		change.Body += "\n\n"
	}
	change.Body += "## Implementation outcome\n\n" + version.Outcome
}
