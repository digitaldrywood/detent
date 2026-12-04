package leasestore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const MaxStartRefusalsPerRead = 50

type StartRefusalReceipt struct {
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	LeaseID        string
	FencingToken   int64
	IssueID        int64
	WorkItemID     tracker.NativeWorkItemID
	RunnerID       string
	Stage          string
	Signature      string
	RefusedAt      time.Time
	EvidenceID     string
	RecordedAt     time.Time
}

func (r StartRefusalReceipt) MatchesNormalized(refusal tracker.NativePreStartRefusal) bool {
	return r.Stage == refusal.Stage && r.Signature == refusal.Signature
}

func (r StartRefusalReceipt) TrackerReceipt() tracker.NativeStartRefusalReceipt {
	return tracker.NativeStartRefusalReceipt{
		Reservation: tracker.LeaseID(r.LeaseID),
		RunnerID:    r.RunnerID,
		WorkItemID:  r.WorkItemID,
		Generation:  tracker.FencingToken(r.FencingToken),
		Stage:       r.Stage,
		Signature:   r.Signature,
		RefusedAt:   r.RefusedAt.UTC(),
		EvidenceID:  r.EvidenceID,
	}
}

type StartRefusalReader interface {
	LeaseStartRefusal(ctx context.Context, leaseID string) (StartRefusalReceipt, error)
	ListWorkItemStartRefusals(ctx context.Context, project tracker.ProjectID, issueID int64, limit int) ([]StartRefusalReceipt, error)
	HasAttemptForLease(ctx context.Context, leaseID string) (bool, error)
}

type ProjectStartRefusalReader interface {
	ListProjectStartRefusals(ctx context.Context, project tracker.ProjectID, from, to time.Time, limit int) ([]StartRefusalReceipt, bool, error)
}

type StartRefusalWriter interface {
	StartRefusalReader
	RecordLeaseStartRefusal(ctx context.Context, receipt StartRefusalReceipt) (StartRefusalReceipt, bool, error)
}
