package runnerstore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type ConnectivityReader interface {
	RunnerConnectivitySummary(context.Context, string) (runnerauth.ConnectivitySummary, bool, error)
}

type ConnectivityWriter interface {
	ConnectivityReader
	UpsertRunnerConnectivitySummary(context.Context, string, runnerauth.ConnectivitySummary, time.Time) error
}
