package runnerfleet

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
)

const setAttemptClaimFactsSQL = `UPDATE native_attempts SET claim_disposition=$6
WHERE organization_id=$1 AND id=$2 AND sequence=$3 AND payload_object_key=$4
AND checkpoint_object_key IS NOT DISTINCT FROM $5 AND status=$7
AND (NOT $8 OR claim_disposition IS NULL)`

func SetAttemptClaimFacts(ctx context.Context, tx pgcore.Transaction, readOnly bool, facts leasestore.AttemptClaimFacts) error {
	if readOnly || !facts.Valid() {
		return corestore.ErrInvalidPage
	}
	result, err := tx.DB.Exec(ctx, setAttemptClaimFactsSQL, tx.Organization, facts.AttemptID, facts.Sequence, facts.PayloadObjectKey, facts.CheckpointObjectKey, facts.Disposition, facts.Status, facts.UnresolvedOnly)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if result.RowsAffected() != 1 {
		return corestore.ErrRevisionConflict
	}
	return nil
}
