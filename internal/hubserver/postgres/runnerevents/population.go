package runnerevents

import (
	"context"
	"time"
)

func (f *Session) BillingPopulation(ctx context.Context, metric string, now time.Time, connected time.Duration) (int64, bool, error) {
	return f.host.BillingPopulation(ctx, metric, now, connected)
}
