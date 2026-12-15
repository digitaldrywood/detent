package runnerrecords

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
)

const automaticOfferSlots = 8

const automaticOfferSQL = `(d.automatic_offer_slot IS NOT NULL OR d.follow_hub)`

const currentAutomaticOfferSQL = `(d.automatic_offer_slot IS NULL
 OR (d.automatic_organization_revision=COALESCE(o.revision,0)
 AND d.automatic_runner_revision=CASE WHEN COALESCE(o.version,'')='' THEN COALESCE(t.revision,0) ELSE 0 END
 AND (d.expected_build_revision=b.revision
  OR (d.follow_hub AND b.running_version=d.version AND b.running_verified_release)
  OR (rec.request_id=d.request_id AND (rec.status IN ('draining','applying','restart_requested')
   OR (rec.status='applied'
    AND NOT (rec.execution_artifact AND rec.failure_reason='' AND EXISTS (SELECT 1 FROM runner_update_build_evidence ea WHERE ea.organization_id=rec.organization_id AND ea.runner_id=rec.runner_id AND ea.evidence_role='receipt_applied' AND ea.verified_release))
    AND NOT EXISTS (SELECT 1 FROM runner_update_build_evidence er JOIN runner_update_build_evidence ea ON ea.organization_id=er.organization_id AND ea.runner_id=er.runner_id AND ea.evidence_role='receipt_applied' WHERE er.organization_id=rec.organization_id AND er.runner_id=rec.runner_id AND er.evidence_role='receipt_running' AND er.source<>'private_patched_source' AND ltrim(er.version,'v')=ltrim(ea.version,'v') AND er.commit_id=ea.commit_id AND er.sha256<>'' AND er.sha256=ea.sha256 AND er.os=ea.os AND er.architecture=ea.architecture))))
  OR (rec.request_id IS DISTINCT FROM d.request_id AND l.state IN ('draining','updating') AND l.rollout_request_id=d.request_id AND l.target_version=d.version AND l.version=ltrim(b.running_version,'v') AND l.build_revision=b.running_commit
   AND NOT (SELECT ` + releasePausedSQL + ` FROM (VALUES (d.organization_id,d.version,COALESCE(o.revision,0))) candidate(organization_id,version,revision))))
 AND NOT d.automatic_offer_withdrawn))`

func (s *Store) EnsureAutomaticRunnerOffer(ctx context.Context, record runnerstore.UpdateRequestRecord, policy runnerstore.AutomaticOfferPolicy) (string, error) {
	if err := s.checkOrganization(record.OrganizationID); err != nil {
		return "", err
	}
	request := record.Request
	var requestID string
	var nextSlot int16
	err := s.db.QueryRow(ctx, `SELECT COALESCE(max(request_id) FILTER (WHERE expected_build_revision=$6 AND follow_hub=$7 AND NOT automatic_offer_withdrawn),''), COALESCE(max(automatic_offer_slot)+1,0)
 FROM runner_update_requests WHERE organization_id=$1 AND runner_id=$2 AND version=$3
 AND automatic_organization_revision=$4 AND automatic_runner_revision=$5 AND automatic_offer_slot IS NOT NULL`,
		s.organization, record.RunnerID, request.Version, policy.OrganizationRevision, policy.RunnerRevision, request.ExpectedBuildRevision, request.FollowHub).Scan(&requestID, &nextSlot)
	if err != nil {
		return "", s.mapError(ctx, err)
	}
	if requestID != "" || nextSlot >= automaticOfferSlots {
		return requestID, nil
	}
	if err := s.createRunnerUpdateRequest(ctx, record, policy, &nextSlot); err != nil {
		return "", err
	}
	return request.ID, nil
}

func (s *Store) InvalidateAutomaticRunnerOffer(ctx context.Context, id, requestID string) error {
	_, err := s.db.Exec(ctx, `WITH withdrawn AS (
 DELETE FROM runner_update_desired desired USING runner_update_requests d
 WHERE desired.organization_id=$1 AND desired.runner_id=$2 AND desired.request_id=$3
	AND d.organization_id=desired.organization_id AND d.request_id=desired.request_id AND `+automaticOfferSQL+`
 RETURNING desired.organization_id,desired.request_id
 )
 UPDATE runner_update_requests d SET automatic_offer_withdrawn=true FROM withdrawn w
 WHERE (d.organization_id,d.request_id)=(w.organization_id,w.request_id)
 AND d.follow_hub AND d.automatic_offer_slot IS NOT NULL`,
		s.organization, id, requestID)
	return s.mapError(ctx, err)
}
