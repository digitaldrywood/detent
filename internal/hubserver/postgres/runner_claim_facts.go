package postgres

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
)

const setAttemptClaimFactsSQL = `UPDATE native_attempts SET claim_disposition=$6
WHERE organization_id=$1 AND id=$2 AND sequence=$3 AND payload_object_key=$4
AND checkpoint_object_key IS NOT DISTINCT FROM $5 AND status=$7
AND (NOT $8 OR claim_disposition IS NULL)`

func (s *session) SetAttemptClaimFacts(ctx context.Context, facts leasestore.AttemptClaimFacts) error {
	if s.readOnly || !facts.Valid() {
		return corestore.ErrInvalidPage
	}
	result, err := s.db.Exec(ctx, setAttemptClaimFactsSQL, s.organization, facts.AttemptID, facts.Sequence, facts.PayloadObjectKey, facts.CheckpointObjectKey, facts.Disposition, facts.Status, facts.UnresolvedOnly)
	if err != nil {
		return mapError(ctx, err)
	}
	if result.RowsAffected() != 1 {
		return corestore.ErrRevisionConflict
	}
	return nil
}

var _ leasestore.ClaimFactsWriter = (*session)(nil)
