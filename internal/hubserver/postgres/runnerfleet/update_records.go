package runnerfleet

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func runnerUpdateRequest(ctx context.Context, tx pgcore.Transaction, requestID string) (runnerstore.UpdateRequestRecord, error) {
	var record runnerstore.UpdateRequestRecord
	var runnerID pgtype.Text
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,runner_id,request_id,requested_at,service,expected_build_revision,version,release,from_release,urgent,follow_hub FROM runner_update_requests WHERE organization_id=$1 AND request_id=$2`, tx.Organization, requestID).Scan(&record.OrganizationID, &runnerID, &record.Request.ID, &record.Request.RequestedAt, &record.Request.Service, &record.Request.ExpectedBuildRevision, &record.Request.Version, &record.Request.Release, &record.Request.FromRelease, &record.Request.Urgent, &record.Request.FollowHub)
	if err != nil {
		return runnerstore.UpdateRequestRecord{}, pgcore.MapError(ctx, err)
	}
	if runnerID.Valid {
		record.RunnerID = runnerID.String
	}
	if err := record.Request.Validate(); err != nil {
		return runnerstore.UpdateRequestRecord{}, corestore.ErrInvalidPage
	}
	return record, nil
}

func runnerReceiptRequestOwned(request runnerstore.UpdateRequestRecord, runnerID string) bool {
	return request.RunnerID == "" || request.RunnerID == runnerID
}

func ReplaceRunnerUpdateObservation(ctx context.Context, tx pgcore.Transaction, identity runnerstore.Identity, runnerID string, observation *runnerauth.UpdateObservation) error {
	if observation == nil {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_update_observations WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_update_receipts WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		_, err := tx.DB.Exec(ctx, `DELETE FROM runner_update_build_evidence WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID)
		return pgcore.MapError(ctx, err)
	}
	if observation.Validate() != nil || observation.ReceivedAt.IsZero() {
		return runnerstore.ErrInvalidRecord
	}
	if err := tx.CheckOrganization(identity.OrganizationID); err != nil {
		return err
	}
	var availableAt any
	if !observation.AvailableObservedAt.IsZero() {
		availableAt = observation.AvailableObservedAt
	}
	running := observation.Running
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_update_observations(organization_id,runner_id,discovery,protocol,service,revision,supported,pending,available_observed_at,available_version,observed_at,received_at,running_version,running_commit,running_source,running_sha256,running_os,running_architecture,running_verified_release,running_observed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20) ON CONFLICT(organization_id,runner_id) DO UPDATE SET discovery=EXCLUDED.discovery,protocol=EXCLUDED.protocol,service=EXCLUDED.service,revision=EXCLUDED.revision,supported=EXCLUDED.supported,pending=EXCLUDED.pending,available_observed_at=EXCLUDED.available_observed_at,available_version=EXCLUDED.available_version,observed_at=EXCLUDED.observed_at,received_at=EXCLUDED.received_at,running_version=EXCLUDED.running_version,running_commit=EXCLUDED.running_commit,running_source=EXCLUDED.running_source,running_sha256=EXCLUDED.running_sha256,running_os=EXCLUDED.running_os,running_architecture=EXCLUDED.running_architecture,running_verified_release=EXCLUDED.running_verified_release,running_observed_at=EXCLUDED.running_observed_at`, tx.Organization, runnerID, observation.Discovery, observation.Protocol, observation.Service, observation.Revision, observation.Supported, observation.Pending, availableAt, observation.AvailableVersion, observation.ObservedAt, observation.ReceivedAt, running.Version, running.Commit, running.Source, running.SHA256, running.OS, running.Architecture, running.VerifiedRelease, running.ObservedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if observation.Receipt == nil {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_update_receipts WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		_, err := tx.DB.Exec(ctx, `DELETE FROM runner_update_build_evidence WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID)
		return pgcore.MapError(ctx, err)
	}
	receipt := observation.Receipt
	if receipt.PreviousFailure != nil {
		previous, err := runnerUpdateRequest(ctx, tx, receipt.PreviousFailure.Request.ID)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if errors.Is(err, corestore.ErrNotFound) || !runnerReceiptRequestOwned(previous, runnerID) || !previous.Request.Matches(receipt.PreviousFailure.Request) {
			value := *receipt
			value.PreviousFailure = nil
			receipt = &value
		}
	}
	var previousRequestID, previousReason, previousObservedAt any
	if receipt.PreviousFailure != nil {
		previousRequestID, previousReason, previousObservedAt = receipt.PreviousFailure.Request.ID, receipt.PreviousFailure.FailureReason, receipt.PreviousFailure.ObservedAt
	}
	if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_update_receipts(organization_id,runner_id,request_id,execution_artifact,drain_reason,failure_reason,status,observed_at,previous_failure_request_id,previous_failure_reason,previous_failure_observed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(organization_id,runner_id) DO UPDATE SET request_id=EXCLUDED.request_id,execution_artifact=EXCLUDED.execution_artifact,drain_reason=EXCLUDED.drain_reason,failure_reason=EXCLUDED.failure_reason,status=EXCLUDED.status,observed_at=EXCLUDED.observed_at,previous_failure_request_id=EXCLUDED.previous_failure_request_id,previous_failure_reason=EXCLUDED.previous_failure_reason,previous_failure_observed_at=EXCLUDED.previous_failure_observed_at`, tx.Organization, runnerID, receipt.Request.ID, receipt.ExecutionArtifact, receipt.DrainReason, receipt.FailureReason, receipt.Status, receipt.ObservedAt, previousRequestID, previousReason, previousObservedAt); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_update_build_evidence WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for role, build := range map[string]*runnerauth.BuildEvidence{"receipt_running": receipt.Running, "receipt_applied": receipt.Applied, "receipt_verified_target": receipt.VerifiedTarget} {
		if build == nil {
			continue
		}
		if err := insertRunnerUpdateBuildEvidence(ctx, tx, runnerID, role, *build); err != nil {
			return err
		}
	}
	return nil
}

func insertRunnerUpdateBuildEvidence(ctx context.Context, tx pgcore.Transaction, runnerID, role string, build runnerauth.BuildEvidence) error {
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_update_build_evidence(organization_id,runner_id,evidence_role,version,commit_id,source,sha256,os,architecture,verified_release,observed_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, tx.Organization, runnerID, role, build.Version, build.Commit, build.Source, build.SHA256, build.OS, build.Architecture, build.VerifiedRelease, build.ObservedAt)
	return pgcore.MapError(ctx, err)
}

func updateOwned(ctx context.Context, result pgconn.CommandTag, err error) error {
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if result.RowsAffected() != 1 {
		return corestore.ErrNotFound
	}
	return nil
}
