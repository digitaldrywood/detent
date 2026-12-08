package healthrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func LegacyFindings(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, state string, since *time.Time, after int64, reporter string, limit int) (healthstore.Page, error) {
	return findings(ctx, tx, project, state, since, after, reporter, limit, false)
}
