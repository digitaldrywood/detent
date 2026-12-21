package runnerevents

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/attemptworkersql"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const setAttemptClaimFactsSQL = `UPDATE native_attempts SET claim_disposition=$6
WHERE organization_id=$1 AND id=$2 AND sequence=$3 AND payload_object_key=$4
AND checkpoint_object_key IS NOT DISTINCT FROM $5 AND status=$7
AND (NOT $8 OR claim_disposition IS NULL)`

func attemptArchiveObjectID(org tracker.OrganizationID, ref attachment.ArchiveReference) string {
	if ref.ExecutionScoped(string(org)) {
		return "att_" + artifact.Digest([]byte(string(org) + "\n" + ref.Key))[:32]
	}
	return "archive_" + ref.SHA256
}

func attemptCheckpointBool(value *bool) pgtype.Bool {
	if value == nil {
		return pgtype.Bool{}
	}
	return pgtype.Bool{Bool: *value, Valid: true}
}

func sameClaimCheckpoint(left, right *string) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func (f *Session) RecordAttemptEvent(ctx context.Context, e leasestore.AttemptEvent) (leasestore.Attempt, bool, error) {
	org := f.host.Organization()
	if (e.CheckpointObjectKey == nil) != (e.CheckpointPreservesSource == nil) || e.Worker != nil && !e.Worker.Valid() {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_checkpoint_or_worker"}
	}
	if e.PayloadReference != (attachment.ArchiveReference{}) && (e.PayloadReference.Validate(string(org)) != nil || e.PayloadReference.Key != e.PayloadObjectKey || e.PayloadReference.SchemaVersion != 1 || e.PayloadReference.BindingID != "" || e.PayloadReference.CustomerOwned) {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_payload_reference"}
	}
	if e.LocalAttemptID < 0 || strings.TrimSpace(e.ID) == "" || strings.TrimSpace(e.RunID) == "" || strings.TrimSpace(e.PayloadObjectKey) == "" || e.Sequence < 1 || e.DispatchGeneration < 0 {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_required_fields"}
	}
	switch e.Status {
	case "running", "succeeded", "failed", "cancelled", "interrupted":
	default:
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_status"}
	}
	l := f.lease.value
	if f.lease.err != nil {
		return leasestore.Attempt{}, false, f.lease.err
	}
	if l.LeaseID != e.Fence.LeaseID || l.FencingToken != e.Fence.FencingToken {
		return leasestore.Attempt{}, false, &leasestore.FenceError{Check: "attempt_locked_identity"}
	}
	digest, exactDigest, err := leasestore.AttemptEventReceiptDigests(org, e)
	if err != nil {
		return leasestore.Attempt{}, false, err
	}
	previous, receiptFound := f.attemptReceipts[e.Sequence]
	if receiptFound && (previous == digest || previous == exactDigest) {
		if e.LocalAttemptID != 0 && f.attempt.value.LocalAttemptID.Valid && f.attempt.value.LocalAttemptID.Int64 != e.LocalAttemptID {
			return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_replay_local_attempt"}
		}
		if (e.CheckpointObjectKey == nil) != (e.CheckpointPreservesSource == nil) {
			return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_replay_checkpoint"}
		}
		if e.PayloadReference != (attachment.ArchiveReference{}) && f.attempt.value.PayloadObjectKey == e.PayloadObjectKey {
			if _, err := f.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: org, ID: attemptArchiveObjectID(org, e.PayloadReference), Reference: e.PayloadReference, CreatedAt: f.now}); err != nil {
				return leasestore.Attempt{}, false, err
			}
		}
		return f.host.AttemptFromPG(f.attempt.value), true, f.attempt.err
	}
	if !e.Termination && (l.ReleasedAt != nil || !l.ExpiresAt.After(f.now)) {
		return leasestore.Attempt{}, false, &leasestore.FenceError{Check: "attempt_locked_identity"}
	}
	if e.Termination && (l.ReleasedAt == nil && l.ExpiresAt.After(f.now) || e.Sequence <= 1 || e.Status != "cancelled" || e.UsageCorrection) {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_termination"}
	}
	if receiptFound {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_duplicate_receipt"}
	}
	f.queueRunFence(e.Termination)
	old := f.attempt.value
	if e.Sequence == 1 {
		if f.attempt.err == nil || e.UsageCorrection {
			return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_seq1_exists"}
		}
		started := e.StartedAt
		if started.IsZero() {
			started = f.now
		}
		old = pgquery.NativeAttempt{OrganizationID: org, ProjectID: f.item.value.ProjectID, ID: e.ID, IssueID: l.IssueID, LeaseID: l.LeaseID, FencingToken: l.FencingToken, RunID: e.RunID, WorkItemRevision: l.WorkItemRevision, DispatchGeneration: e.DispatchGeneration, StartedAt: pgtransport.Timestamp(started), StartedAtSubmicroNs: int16(started.Nanosecond() % 1000)}
	} else if f.attempt.err != nil || old.ID != e.ID || old.LeaseID != l.LeaseID || old.FencingToken != l.FencingToken || old.RunID != e.RunID || old.DispatchGeneration != e.DispatchGeneration || old.Sequence != e.Sequence-1 || (old.Status != "running" && (old.Status != "interrupted" || e.Status != "running") && (!e.UsageCorrection || old.Status != e.Status) && (!e.Termination || old.Status != "cancelled" && old.Status != "interrupted")) {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_attempt_mismatch"}
	}
	status := e.Status
	if e.UsageCorrection {
		status = old.Status
	}
	if e.RuntimeOrdered && old.RuntimeHeartbeatAt != nil && (status == "running" || status == "interrupted") && (e.RuntimeHeartbeatAt == nil || e.RuntimeHeartbeatAt.Truncate(time.Microsecond).Before(old.RuntimeHeartbeatAt.Truncate(time.Microsecond))) {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_runtime_heartbeat"}
	}
	if old.LocalAttemptID.Valid && e.LocalAttemptID != 0 && old.LocalAttemptID.Int64 != e.LocalAttemptID {
		return leasestore.Attempt{}, false, &leasestore.AttemptConflictError{Check: "publication_local_attempt"}
	}
	failure, err := f.host.AttemptFailureParams(e.Failure)
	if err != nil {
		return leasestore.Attempt{}, false, err
	}
	q := pgquery.New(Queue{f.pending})
	if e.Sequence == 1 {
		if err := q.BindAttemptRun(ctx, pgquery.BindAttemptRunParams{OrganizationID: org, RunID: e.RunID, IssueID: l.IssueID}); err != nil {
			return leasestore.Attempt{}, false, err
		}
		params := pgquery.InsertLeaseAttemptParams{OrganizationID: org, ID: e.ID, IssueID: l.IssueID, LeaseID: l.LeaseID, FencingToken: l.FencingToken, RunID: e.RunID, Status: e.Status, WorkItemRevision: l.WorkItemRevision, DispatchGeneration: e.DispatchGeneration, PayloadObjectKey: e.PayloadObjectKey, CheckpointObjectKey: e.CheckpointObjectKey, CheckpointPreservesSource: attemptCheckpointBool(e.CheckpointPreservesSource), ArtifactsObjectKey: e.ArtifactsObjectKey, RuntimeHeartbeatAt: e.RuntimeHeartbeatAt, WorkerCleanupRequired: attemptCheckpointBool(e.WorkerCleanupRequired), LocalAttemptID: e.LocalAttemptID, StartedAt: old.StartedAt, StartedAtSubmicroNs: old.StartedAtSubmicroNs, Now: f.now, FailureRecorded: failure.Recorded, FailureExample: failure.Example, FailureClass: failure.Class, FailureLandingObservedAt: failure.LandingObservedAt}
		params.WorkerPid, params.WorkerPgid, params.WorkerStartedAt, params.WorkerStartKey = attemptworkersql.Columns(e.Worker)
		f.host.PopulateInsertAttemptIdentity(e.Identity, &params)
		if _, err := q.InsertLeaseAttempt(ctx, params); err != nil {
			return leasestore.Attempt{}, false, err
		}
	} else {
		params := pgquery.AdvanceLeaseAttemptParams{OrganizationID: org, ID: e.ID, LeaseID: l.LeaseID, FencingToken: l.FencingToken, RunID: e.RunID, NextSequence: e.Sequence, Status: e.Status, DispatchGeneration: e.DispatchGeneration, PayloadObjectKey: e.PayloadObjectKey, CheckpointObjectKey: e.CheckpointObjectKey, CheckpointPreservesSource: attemptCheckpointBool(e.CheckpointPreservesSource), ArtifactsObjectKey: e.ArtifactsObjectKey, RuntimeHeartbeatAt: e.RuntimeHeartbeatAt, WorkerCleanupRequired: attemptCheckpointBool(e.WorkerCleanupRequired), LocalAttemptID: e.LocalAttemptID, UsageCorrection: e.UsageCorrection, Termination: e.Termination, WorkspaceRetired: e.WorkspaceRetired, RuntimeOrdered: e.RuntimeOrdered, Now: &f.now, FailureRecorded: failure.Recorded, FailureExample: failure.Example, FailureClass: failure.Class, FailureLandingObservedAt: failure.LandingObservedAt}
		params.WorkerPid, params.WorkerPgid, params.WorkerStartedAt, params.WorkerStartKey = attemptworkersql.Columns(e.Worker)
		f.host.PopulateAdvanceAttemptIdentity(e.Identity, &params)
		if err := q.QueueDisplacedAttemptObjects(ctx, pgquery.QueueDisplacedAttemptObjectsParams{OrganizationID: org, ID: e.ID, NextSequence: e.Sequence, PayloadObjectKey: e.PayloadObjectKey, CheckpointObjectKey: e.CheckpointObjectKey, ArtifactsObjectKey: e.ArtifactsObjectKey, Now: f.now}); err != nil {
			return leasestore.Attempt{}, false, err
		}
		if _, err := pgquery.New(advanceQueue{Queue{f.pending}}).AdvanceLeaseAttempt(ctx, params); err != nil {
			return leasestore.Attempt{}, false, err
		}
	}
	f.host.MergeAttemptIdentityRow(&old, e.Sequence, e.Identity)
	if e.LocalAttemptID > 0 && (old.LocalAttemptIDRecorded || e.Sequence == 1) {
		old.LocalAttemptID = pgtype.Int8{Int64: e.LocalAttemptID, Valid: true}
	}
	old.LocalAttemptIDRecorded = old.LocalAttemptIDRecorded || e.Sequence == 1
	old.RuntimeHeartbeatAt = e.RuntimeHeartbeatAt
	old.RuntimeSummarySequence = pgtype.Int8{Int64: e.Sequence, Valid: true}
	old.WorkerCleanupRequired = attemptCheckpointBool(e.WorkerCleanupRequired)
	if (e.Termination || e.WorkspaceRetired) && old.CleanupAcknowledgedAt == nil {
		old.CleanupAcknowledgedAt = &f.now
	}
	switch {
	case e.UsageCorrection && old.FailureSequence.Valid && old.FailureSequence.Int64 == old.Sequence:
		old.FailureSequence = pgtype.Int8{Int64: e.Sequence, Valid: true}
	case e.UsageCorrection:
		old.FailureSequence, old.FailureExample, old.FailureClass, old.FailureLandingObservedAt = pgtype.Int8{}, nil, nil, nil
	case failure.Recorded:
		old.FailureSequence, old.FailureExample, old.FailureClass, old.FailureLandingObservedAt = pgtype.Int8{Int64: e.Sequence, Valid: true}, failure.Example, failure.Class, failure.LandingObservedAt
	default:
		old.FailureSequence, old.FailureExample, old.FailureClass, old.FailureLandingObservedAt = pgtype.Int8{}, nil, nil, nil
	}
	old.Sequence = e.Sequence
	old.PayloadObjectKey = e.PayloadObjectKey
	if !e.UsageCorrection {
		old.Status = e.Status
		old.UpdatedAt = f.now
	}
	if e.CheckpointObjectKey != nil {
		old.CheckpointObjectKey = e.CheckpointObjectKey
		old.CheckpointPreservesSource = attemptCheckpointBool(e.CheckpointPreservesSource)
	}
	if e.ArtifactsObjectKey != nil {
		old.ArtifactsObjectKey = e.ArtifactsObjectKey
	}
	f.attempt = runFact[pgquery.NativeAttempt]{value: old}
	f.latest = f.attempt
	for _, ref := range []attachment.ArchiveReference{e.PayloadReference, e.CheckpointReference} {
		if ref == (attachment.ArchiveReference{}) {
			continue
		}
		if _, err := f.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: org, ID: attemptArchiveObjectID(org, ref), Reference: ref, CreatedAt: f.now}); err != nil {
			return leasestore.Attempt{}, false, err
		}
	}
	if len(e.Usage) > 0 {
		if err := f.queueRunnerTokenUsage(f.host.AttemptFromPG(old), e.Usage); err != nil {
			return leasestore.Attempt{}, false, err
		}
	} else {
		f.pending.Queue(`UPDATE native_attempts SET runner_tokens_recorded=true WHERE organization_id=$1 AND id=$2`, org, e.ID)
	}
	q = pgquery.New(Queue{f.pending})
	if err := q.InsertAttemptReceipt(ctx, pgquery.InsertAttemptReceiptParams{OrganizationID: org, AttemptID: e.ID, Sequence: e.Sequence, RequestHash: digest}); err != nil {
		return leasestore.Attempt{}, false, err
	}
	if err := f.host.RecordAttemptHumanAction(f.command.Project, f.item.value.NativeID, e); err != nil {
		return leasestore.Attempt{}, false, err
	}
	f.attemptReceipts[e.Sequence] = digest
	return f.host.AttemptFromPG(old), false, nil
}

func (f *Session) SetAttemptClaimFacts(_ context.Context, facts leasestore.AttemptClaimFacts) error {
	if !facts.Valid() || f.attempt.err != nil {
		return corestore.ErrInvalidPage
	}
	current := f.attempt.value
	if current.ID != facts.AttemptID || current.Sequence != facts.Sequence || current.Status != facts.Status || current.PayloadObjectKey != facts.PayloadObjectKey || !sameClaimCheckpoint(current.CheckpointObjectKey, facts.CheckpointObjectKey) || facts.UnresolvedOnly && current.ClaimDisposition != nil {
		return corestore.ErrRevisionConflict
	}
	f.pending.Queue(setAttemptClaimFactsSQL, f.host.Organization(), facts.AttemptID, facts.Sequence, facts.PayloadObjectKey, facts.CheckpointObjectKey, facts.Disposition, facts.Status, facts.UnresolvedOnly).Exec(func(result pgconn.CommandTag) error {
		if result.RowsAffected() != 1 {
			return corestore.ErrRevisionConflict
		}
		return nil
	})
	f.attempt.value.ClaimDisposition = new(facts.Disposition)
	if f.latest.err == nil && f.latest.value.ID == facts.AttemptID {
		f.latest.value.ClaimDisposition = new(facts.Disposition)
	}
	return nil
}

func (f *Session) PreProviderRetry(ctx context.Context, project tracker.ProjectID, issueID int64, runnerID string) (leasestore.PreProviderRetryRecord, bool, error) {
	reader, ok := f.Writer.(leasestore.PreProviderRetryReader)
	if !ok {
		return leasestore.PreProviderRetryRecord{}, false, nil
	}
	return reader.PreProviderRetry(ctx, project, issueID, runnerID)
}

func (f *Session) RecordPreProviderRetry(_ context.Context, record leasestore.PreProviderRetryRecord) error {
	org := f.host.Organization()
	eligible := record.RetryEligibleAt.UTC()
	updated := record.UpdatedAt.UTC()
	f.pending.Queue(`INSERT INTO native_pre_provider_retries (
    organization_id,project_id,issue_id,runner_id,failure_signature,streak,retry_eligible_at,attempt_id,fencing_token,updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (organization_id,project_id,issue_id,runner_id) DO UPDATE SET
    failure_signature=EXCLUDED.failure_signature,
    streak=EXCLUDED.streak,
    retry_eligible_at=EXCLUDED.retry_eligible_at,
    attempt_id=EXCLUDED.attempt_id,
    fencing_token=EXCLUDED.fencing_token,
    updated_at=EXCLUDED.updated_at
WHERE native_pre_provider_retries.fencing_token < EXCLUDED.fencing_token
   OR native_pre_provider_retries.attempt_id = EXCLUDED.attempt_id`,
		org, record.ProjectID, record.IssueID, record.RunnerID,
		record.FailureSignature, record.Streak, pgtransport.Timestamp(eligible),
		record.AttemptID, record.FencingToken, pgtransport.Timestamp(updated),
	)
	f.pending.Queue(`UPDATE native_attempts SET retry_attempt=$3,retry_eligible_at=$4,retry_signature=$5 WHERE organization_id=$1 AND id=$2`,
		org, record.AttemptID, record.Streak, pgtransport.Timestamp(eligible), record.FailureSignature,
	)
	if f.attempt.err == nil && f.attempt.value.ID == record.AttemptID {
		sig := record.FailureSignature
		f.attempt.value.RetryAttempt = pgtype.Int4{Int32: int32(record.Streak), Valid: true}
		f.attempt.value.RetryEligibleAt = &eligible
		f.attempt.value.RetrySignature = &sig
	}
	return nil
}

func (f *Session) ClearPreProviderRetries(_ context.Context, project tracker.ProjectID, issueID int64) error {
	f.pending.Queue(`DELETE FROM native_pre_provider_retries WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3`,
		f.host.Organization(), project, issueID,
	)
	return nil
}

func (f *Session) ArchiveObjectByKey(ctx context.Context, key string) (artifactstore.ArchiveObject, error) {
	return f.host.ArchiveObjectByKey(ctx, key)
}

func (f *Session) RecordExecutionCheckChanges(ctx context.Context, project tracker.ProjectID, attempt, revision, round string, checkedAt time.Time, changes []tracker.ExecutionCheckUpdate) error {
	if project != f.command.Project || attempt != f.command.AttemptID {
		return corestore.ErrTenantMismatch
	}
	return f.host.QueueExecutionCheckChanges(ctx, f.pending, project, attempt, revision, round, checkedAt, changes)
}

func (f *Session) LockArchiveAccounting(_ context.Context) error {
	if f.host.ReadOnly() {
		return corestore.ErrInvalidPage
	}
	if f.host.ArchiveAccountingLocked() || f.archiveAccountingQueued {
		return nil
	}
	if f.host.ArchiveCounterLocked() {
		return corestore.ErrInvalidPage
	}
	org := f.host.Organization()
	f.archiveAccountingQueued = true
	f.host.SetArchiveCounterLocked(true)
	f.pending.Queue(`SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes' FOR UPDATE`, org).QueryRow(func(row pgx.Row) error {
		var used int64
		err := row.Scan(&used)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if used < 0 {
			return billingstore.ErrInvalidCollaborationBytes
		}
		f.host.SetArchiveBillingPresent(true)
		return nil
	})
	f.pending.Queue(`INSERT INTO archive_usage_counters(organization_id,compressed_bytes) VALUES($1,0) ON CONFLICT (organization_id) DO NOTHING`, org)
	f.pending.Queue(`SELECT compressed_bytes FROM archive_usage_counters WHERE organization_id=$1 FOR UPDATE`, org).QueryRow(func(row pgx.Row) error {
		var used int64
		if err := row.Scan(&used); err != nil {
			return err
		}
		if used < 0 {
			return billingstore.ErrInvalidCollaborationBytes
		}
		f.host.SetArchiveAccountingLocked(true)
		return nil
	})
	return nil
}

func (f *Session) RegisterArchiveObject(_ context.Context, object artifactstore.ArchiveObject) (artifactstore.ArchiveObject, error) {
	if object.OrganizationID != f.host.Organization() {
		return artifactstore.ArchiveObject{}, corestore.ErrTenantMismatch
	}
	ref := object.Reference
	if f.host.ReadOnly() || object.CollaborationBytes != 0 || object.ID == "" || object.CreatedAt.IsZero() || ref.Validate(string(object.OrganizationID)) != nil {
		return artifactstore.ArchiveObject{}, corestore.ErrInvalidPage
	}
	if !f.host.ArchiveCounterLocked() {
		f.pending.Queue(`INSERT INTO archive_usage_counters(organization_id,compressed_bytes)VALUES($1,0) ON CONFLICT DO NOTHING`, object.OrganizationID)
		f.pending.Queue(`SELECT compressed_bytes FROM archive_usage_counters WHERE organization_id=$1 FOR UPDATE`, object.OrganizationID)
		f.host.SetArchiveCounterLocked(true)
	}
	f.pending.Queue(`INSERT INTO archive_objects(organization_id,id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT(organization_id,object_key,sha256) DO NOTHING`, object.OrganizationID, object.ID, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, ref.Codec, ref.SchemaVersion, ref.Kind, ref.Retention, ref.BindingID, ref.CustomerOwned, object.CreatedAt)
	f.pending.Queue(`SELECT object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=archive_objects.organization_id AND archive_id=archive_objects.id AND owner_kind='conversation-attachment-reclaim') FROM archive_objects WHERE organization_id=$1 AND object_key=$2 AND sha256=$3 FOR UPDATE OF archive_objects`, object.OrganizationID, ref.Key, ref.SHA256).QueryRow(func(row pgx.Row) error {
		var actual attachment.ArchiveReference
		var reclaiming bool
		if err := row.Scan(&actual.Key, &actual.SHA256, &actual.CompressedSize, &actual.UncompressedSize, &actual.Codec, &actual.SchemaVersion, &actual.Kind, &actual.Retention, &actual.BindingID, &actual.CustomerOwned, &reclaiming); err != nil {
			return err
		}
		if actual != ref {
			return corestore.ErrUniqueViolation
		}
		if reclaiming {
			return corestore.ErrRevisionConflict
		}
		return nil
	})
	return object, nil
}

var _ leasestore.Writer = (*Session)(nil)
var _ leasestore.ClaimFactsWriter = (*Session)(nil)
var _ leasestore.ChecklistChangesWriter = (*Session)(nil)

func (f *Session) ArchiveObjectByReference(ctx context.Context, reference attachment.ArchiveReference) (artifactstore.ArchiveObject, error) {
	if err := f.Flush(ctx); err != nil {
		return artifactstore.ArchiveObject{}, err
	}
	return f.host.ArchiveObjectByReference(ctx, reference)
}

func (f *Session) ChargeArchiveObject(ctx context.Context, id string, limit int64) (billingstore.UsageResult, error) {
	if err := f.Flush(ctx); err != nil {
		return billingstore.UsageResult{}, err
	}
	return f.host.ChargeArchiveObject(ctx, id, limit)
}

func (f *Session) RequireConversationStagingOwner(ctx context.Context, owner artifactstore.ArchiveOwner) error {
	if err := f.Flush(ctx); err != nil {
		return err
	}
	return f.Writer.RequireConversationStagingOwner(ctx, owner)
}

func (f *Session) ReleaseConversationPublicationOwner(ctx context.Context, owner artifactstore.ArchiveOwner) error {
	if err := f.Flush(ctx); err != nil {
		return err
	}
	return f.Writer.ReleaseConversationPublicationOwner(ctx, owner)
}

func (f *Session) PutDetailObjects(ctx context.Context, refs []attachment.ArchiveReference, compressed [][]byte, now time.Time) error {
	if err := f.Flush(ctx); err != nil {
		return err
	}
	writer, ok := f.Writer.(interface {
		PutDetailObjects(context.Context, []attachment.ArchiveReference, [][]byte, time.Time) error
	})
	if !ok {
		return corestore.ErrInvalidPage
	}
	return writer.PutDetailObjects(ctx, refs, compressed, now)
}

func (f *Session) DeleteUncertainContentObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := f.Flush(ctx); err != nil {
		return err
	}
	writer, ok := f.Writer.(interface {
		DeleteUncertainContentObjects(context.Context, []string) error
	})
	if !ok {
		return nil
	}
	return writer.DeleteUncertainContentObjects(ctx, keys)
}

func (f *Session) ReferencedAttachmentObjects(ctx context.Context, keys []string) ([]bool, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if err := f.Flush(ctx); err != nil {
		return nil, err
	}
	return f.Writer.ReferencedAttachmentObjects(ctx, keys)
}

func (f *Session) ConsumeUncertainContentObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := f.Flush(ctx); err != nil {
		return err
	}
	writer, ok := f.Writer.(interface {
		ConsumeUncertainContentObjects(context.Context, []string) error
	})
	if !ok {
		return nil
	}
	return writer.ConsumeUncertainContentObjects(ctx, keys)
}

func (f *Session) ConsumePreexistingUncertainContentObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	if err := f.Flush(ctx); err != nil {
		return err
	}
	writer, ok := f.Writer.(interface {
		ConsumePreexistingUncertainContentObjects(context.Context, []string) error
	})
	if !ok {
		return nil
	}
	return writer.ConsumePreexistingUncertainContentObjects(ctx, keys)
}

func (f *Session) ChargeRunEventArchives(ctx context.Context, references []attachment.ArchiveReference, limit int64) (billingstore.UsageResult, error) {
	org := f.host.Organization()
	if f.host.ReadOnly() || limit < 0 || len(references) == 0 || len(references) > 33 {
		return billingstore.UsageResult{}, corestore.ErrInvalidPage
	}
	seen := make(map[string]struct{}, len(references))
	for _, ref := range references {
		if ref.Validate(string(org)) != nil {
			return billingstore.UsageResult{}, corestore.ErrInvalidPage
		}
		if _, found := seen[ref.Key]; found {
			return billingstore.UsageResult{}, corestore.ErrInvalidPage
		}
		seen[ref.Key] = struct{}{}
	}
	if err := f.LockArchiveAccounting(ctx); err != nil {
		return billingstore.UsageResult{}, err
	}
	f.host.ClearCollaborationLocked()
	result := billingstore.UsageResult{Allowed: true}
	denied := errors.New("run event archive allowance refused")
	for _, ref := range references {
		f.pending.Queue(`WITH object AS MATERIALIZED (
 SELECT a.* FROM archive_objects a WHERE a.organization_id=$1 AND a.object_key=$2 AND a.sha256=$3 FOR UPDATE
), facts AS MATERIALIZED (
 SELECT a.id,a.compressed_size,a.collaboration_bytes,a.customer_owned,c.value AS used,
 (a.compressed_size,a.uncompressed_size,a.codec,a.schema_version,a.kind,a.retention,a.binding_id,a.customer_owned)=($4::bigint,$5::bigint,$6::text,$7::bigint,$8::text,$9::text,$10::text,$11::boolean) AS valid_metadata,
 a.collaboration_bytes>=0 AND a.collaboration_bytes IN (0,a.compressed_size) AND (NOT a.customer_owned OR a.collaboration_bytes=0) AS valid_debit,
 a.collaboration_bytes=0 AND NOT a.customer_owned AND a.id ~ '^archive_[0-9a-fA-F]{12}4[0-9a-fA-F]{3}[89ab][0-9a-fA-F]{15}$' AND EXISTS(SELECT 1 FROM archive_object_owners o WHERE o.organization_id=$1 AND o.archive_id=a.id AND o.owner_kind='attempt-diff') AS legacy_debit
 FROM object a LEFT JOIN hosted_usage_counters c ON c.organization_id=$1 AND c.name='collaboration_bytes'
), debit AS MATERIALIZED (
 SELECT *,CASE WHEN customer_owned OR collaboration_bytes<>0 OR legacy_debit THEN 0::bigint ELSE compressed_size END AS delta,
 NOT legacy_debit OR used>=compressed_size AS valid_legacy FROM facts
), admission AS MATERIALIZED (
 SELECT *,delta=0 OR used::numeric+delta<=$12::numeric AND used::numeric+delta<=9223372036854775807::numeric AS allowed FROM debit
), adjusted AS (
 UPDATE hosted_usage_counters c SET value=c.value+d.delta FROM admission d
 WHERE c.organization_id=$1 AND c.name='collaboration_bytes' AND d.valid_metadata AND d.valid_debit AND d.valid_legacy AND d.used IS NOT NULL AND d.allowed AND d.delta>0
 RETURNING c.value
), charged AS (
 UPDATE archive_objects a SET collaboration_bytes=a.compressed_size FROM admission d
 WHERE a.organization_id=$1 AND a.id=d.id AND d.valid_metadata AND d.valid_debit AND d.valid_legacy AND d.used IS NOT NULL AND d.allowed AND NOT d.customer_owned AND d.collaboration_bytes=0
 AND (d.delta=0 OR EXISTS(SELECT 1 FROM adjusted)) RETURNING a.id
)
SELECT d.valid_metadata,d.valid_debit,d.customer_owned,d.used IS NOT NULL,coalesce(d.valid_legacy,false),coalesce(d.allowed,false),
 CASE WHEN d.customer_owned THEN 0::bigint ELSE coalesce((SELECT value FROM adjusted),d.used,0) END,
 CASE WHEN NOT d.customer_owned AND d.collaboration_bytes=0 AND d.allowed THEN 1::bigint ELSE 0::bigint END,(SELECT count(*) FROM charged)
FROM admission d`, org, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, ref.Codec, ref.SchemaVersion, ref.Kind, ref.Retention, ref.BindingID, ref.CustomerOwned, limit).QueryRow(func(row pgx.Row) error {
			var metadata, debit, customer, billing, legacy, allowed bool
			var used, expected, charged int64
			if err := row.Scan(&metadata, &debit, &customer, &billing, &legacy, &allowed, &used, &expected, &charged); err != nil {
				return err
			}
			if !metadata || !debit {
				return corestore.ErrInvalidPage
			}
			if !customer && !billing {
				return corestore.ErrNotFound
			}
			if !legacy {
				return billingstore.ErrInvalidCollaborationBytes
			}
			result = billingstore.UsageResult{Allowed: allowed, Used: used}
			if !allowed {
				return denied
			}
			if expected != charged {
				return corestore.ErrRevisionConflict
			}
			return nil
		})
	}
	err := f.Flush(ctx)
	if errors.Is(err, denied) {
		return result, nil
	}
	return result, err
}
