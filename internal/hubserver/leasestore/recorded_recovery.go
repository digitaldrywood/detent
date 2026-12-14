package leasestore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type RecordedRecovery struct {
	AuditReviewEvidenceRevision int64
	AuditEvidenceSequence       int64
	Source                      *tracker.NativeChangeReference
	ExpectedRevision            int64
	EventSequence               int64
	ProjectID                   tracker.ProjectID
	WorkItemID                  tracker.NativeWorkItemID
	IssueID                     int64
	Attempt                     Attempt
	WorkflowEventID             string
	WorkflowSequence            int64
	WorkflowObjectKey           string
	Policy                      policystore.Revision
	FromState                   string
	State                       string
	ChangeSnapshot              *eventstore.Change
	ChangeVersionID             string
	Now                         time.Time
}

type RecordedRecoveryWriter interface {
	AuthorizeRecordedRecovery(context.Context, RecordedRecovery) error
}
