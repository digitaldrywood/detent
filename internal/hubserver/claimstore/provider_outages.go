package claimstore

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/providercapacity"
)

var (
	ErrProviderProbeUnavailable = errors.New("provider outage probe is not eligible to claim")
	ErrProviderProbeNotOwned    = errors.New("provider outage probe ownership does not match")
)

type ProviderOutageProbeOwner struct {
	ClaimID      string
	IssueID      string
	RunnerID     string
	LeaseID      string
	FencingToken int64
	ProbeAttempt int
}

type ProviderOutageProbeClaim struct {
	Scope        providercapacity.OutageScope
	IssueID      string
	RunnerID     string
	LeaseID      string
	FencingToken int64
	ClaimedAt    time.Time
	ExpiresAt    time.Time
}

type ProviderOutageProbeDefer struct {
	Scope           providercapacity.OutageScope
	Owner           ProviderOutageProbeOwner
	FailedAt        time.Time
	NextProbeAt     time.Time
	LastProbeResult string
	LastProbeDetail string
	UpdatedAt       time.Time
}

type ProviderOutageObserved struct {
	ObservedAt       time.Time
	DetectedAt       time.Time
	ProbeAttempts    int
	HasProbeAttempts bool
	UpdatedAt        time.Time
}

type ProviderOutageReader interface {
	ListProviderOutages(context.Context) ([]providercapacity.Outage, error)
	ListProviderOutagesByLease(context.Context, string, int64) ([]providercapacity.Outage, error)
	ProviderOutage(context.Context, providercapacity.OutageScope) (providercapacity.Outage, bool, error)
	OwnedProviderOutageProbe(context.Context, providercapacity.OutageScope, ProviderOutageProbeOwner, time.Time) (providercapacity.Outage, bool, error)
	MatchingProviderOutage(context.Context, providercapacity.OutageScope) (providercapacity.Outage, bool, error)
	MatchingProviderOutageForReport(context.Context, providercapacity.Report) (providercapacity.Outage, bool, error)
}

type ProviderOutageWriter interface {
	ProviderOutageReader
	UpsertProviderOutage(context.Context, providercapacity.Outage) (providercapacity.Outage, error)
	ScheduleProviderOutageProbe(context.Context, providercapacity.OutageScope, time.Time) (providercapacity.Outage, bool, error)
	ObserveProviderOutageStatus(context.Context, providercapacity.Outage, ProviderOutageObserved) (providercapacity.Outage, bool, error)
	ClaimProviderOutageProbe(context.Context, ProviderOutageProbeClaim) (providercapacity.Outage, error)
	ExtendProviderOutageProbe(context.Context, string, int64, time.Time, time.Time) error
	RetireProviderOutageProbesByLease(context.Context, string, int64, time.Time) error
	ReleaseProviderOutageProbe(context.Context, providercapacity.OutageScope, ProviderOutageProbeOwner, time.Time) (providercapacity.Outage, error)
	DeferProviderOutageProbe(context.Context, ProviderOutageProbeDefer) (providercapacity.Outage, error)
	ReportProviderOutageProbeFailure(context.Context, providercapacity.Outage, ProviderOutageProbeOwner) (providercapacity.Outage, error)
	RecoverProviderOutage(context.Context, providercapacity.OutageScope, ProviderOutageProbeOwner, ProviderOutageObserved, bool, time.Time) (providercapacity.Outage, bool, error)
	DeleteProviderOutage(context.Context, providercapacity.OutageScope) (providercapacity.Outage, bool, error)
	ClearProviderOutages(context.Context, string) ([]providercapacity.Outage, error)
}
