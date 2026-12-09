package claimstore

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/providercapacity"
)

var ErrProviderProbeUnavailable = errors.New("provider outage probe is not eligible to claim")

type ProviderOutageProbeClaim struct {
	Scope        providercapacity.OutageScope
	IssueID      string
	RunnerID     string
	LeaseID      string
	FencingToken int64
	ClaimedAt    time.Time
	ExpiresAt    time.Time
}

type ProviderOutageReader interface {
	ListProviderOutages(context.Context) ([]providercapacity.Outage, error)
	MatchingProviderOutage(context.Context, providercapacity.OutageScope) (providercapacity.Outage, bool, error)
}

type ProviderOutageWriter interface {
	ProviderOutageReader
	UpsertProviderOutage(context.Context, providercapacity.Outage) (providercapacity.Outage, error)
	ClaimProviderOutageProbe(context.Context, ProviderOutageProbeClaim) (providercapacity.Outage, error)
	ExtendProviderOutageProbe(context.Context, string, int64, time.Time, time.Time) error
	ReleaseProviderOutageProbe(context.Context, providercapacity.OutageScope, time.Time) (providercapacity.Outage, bool, error)
	DeleteProviderOutage(context.Context, providercapacity.OutageScope) (providercapacity.Outage, bool, error)
	ClearProviderOutages(context.Context, string) ([]providercapacity.Outage, error)
}
