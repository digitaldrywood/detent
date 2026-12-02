package boardrecords

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func PutDisplay(ctx context.Context, tx pgcore.Transaction, b viewstore.BoardRecord) error {
	d := b.Display
	var provenance tracker.Provenance
	var provider *string
	if d.Provenance != nil {
		provenance = *d.Provenance
		provider = &provenance.Provider
	}
	var a tracker.NativeBoardAttempt
	var e tracker.NativeBoardExecution
	var c tracker.NativeBoardChange
	var x tracker.ChangeExternalReference
	var ai, ei tracker.NativeExecutionIdentity
	if d.Attempt != nil {
		a = *d.Attempt
		if a.Identity != nil {
			ai = *a.Identity
		}
	}
	if d.Execution != nil {
		e = *d.Execution
		if e.Identity != nil {
			ei = *e.Identity
		}
	}
	if d.Change != nil {
		c = *d.Change
		if c.External != nil {
			x = *c.External
		}
	}
	var changeVersion, changePolicy, changeReviewPolicy, changeBase *string
	if p := d.ChangeProvenance; p != nil {
		changeVersion, changePolicy, changeReviewPolicy, changeBase = &p.VersionID, &p.PolicyID, &p.ReviewPolicyID, &p.BaseStatus
	}
	_, err := tx.DB.Exec(ctx, `UPDATE native_board_items SET card_display_ready=$39,card_display_exact=$40,card_provenance_provider=$41,card_provenance_external_id=$42,card_provenance_author_id=$43,card_provenance_author_display_name=$44,card_provenance_created_at=$45,card_provenance_updated_at=$46,card_provenance_observed_at=$47,card_change_principal_id=$38,card_title=$4,card_actor_kind=$5,card_actor_via_key=$6,card_actor_display_name=$7,card_actor_agent=$8,card_reason=$9,card_status_line=$10,card_attempt_id=$11,card_attempt_count=$12,card_attempt_status=$13,card_attempt_runner_id=$14,card_attempt_machine_id=$15,card_attempt_started_at=$16,card_attempt_expires_at=$17,card_execution_id=$18,card_execution_running=$19,card_execution_stage=$20,card_execution_runner_id=$21,card_execution_started_at=$22,card_execution_expires_at=$23,card_change_id=$24,card_change_title=$25,card_change_status=$26,card_change_external_provider=$27,card_change_external_id=$28,card_change_external_url=$29,card_attempt_identity_role=$30,card_attempt_identity_backend=$31,card_attempt_identity_model=$32,card_attempt_identity_effort=$33,card_execution_identity_role=$34,card_execution_identity_backend=$35,card_execution_identity_model=$36,card_execution_identity_effort=$37,card_change_version_id=$48,card_change_policy_id=$49,card_change_review_policy_id=$50,card_change_base_status=$51 WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3`, tx.Organization, b.ProjectID, b.WorkItemID, d.Title, d.Actor.Kind, d.Actor.ViaKey, d.Actor.DisplayName, d.Actor.Agent, d.Reason, d.StatusLine, a.ID, a.Count, a.Status, a.RunnerID, a.MachineID, a.StartedAt, a.ExpiresAt, e.ID, e.Running, e.Stage, e.RunnerID, e.StartedAt, e.ExpiresAt, c.ID, c.Title, c.Status, x.Provider, x.ID, x.URL, ai.Role, ai.Backend, ai.Model, ai.ReasoningEffort, ei.Role, ei.Backend, ei.Model, ei.ReasoningEffort, d.ChangePrincipalID, d.Ready, d.Exact, provider, provenance.ExternalID, provenance.AuthorID, provenance.AuthorDisplayName, provenance.CreatedAt, provenance.UpdatedAt, provenance.ObservedAt, changeVersion, changePolicy, changeReviewPolicy, changeBase)
	return pgcore.MapError(ctx, err)
}
