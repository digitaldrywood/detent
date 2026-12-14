package runnerfleet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func RunnerProjectObservation(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, issueID string) (runnerstore.ProjectObservation, []runnerstore.ProjectDiagnosticAttempt, error) {
	var row runnerstore.ProjectObservation
	var diagnosticsAt, runtimeAt pgtype.Timestamptz
	var source, buildVersion, buildCommit, buildSource, buildSHA256, buildOS, buildArchitecture pgtype.Text
	var buildVerified pgtype.Bool
	var buildObserved pgtype.Timestamptz
	var truncated bool
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,runner_id,project_id,observed_at,diagnostics_at,runtime_observed_at,snapshot_digest,diagnostics_source,diagnostics_truncated,build_version,build_commit,build_source,build_sha256,build_os,build_architecture,build_verified_release,build_observed_at FROM runner_project_observations WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runnerID, project).Scan(&row.OrganizationID, &row.RunnerID, &row.ProjectID, &row.ObservedAt, &diagnosticsAt, &runtimeAt, &row.SnapshotDigest, &source, &truncated, &buildVersion, &buildCommit, &buildSource, &buildSHA256, &buildOS, &buildArchitecture, &buildVerified, &buildObserved)
	if err != nil {
		return runnerstore.ProjectObservation{}, nil, pgcore.MapError(ctx, err)
	}
	if diagnosticsAt.Valid && source.String == "runner_runtime_and_durable_attempt_owners" {
		row.DiagnosticsAt = &diagnosticsAt.Time
	}
	if runtimeAt.Valid {
		row.RuntimeObservedAt = &runtimeAt.Time
	}
	if !diagnosticsAt.Valid || source.String != "runner_runtime_and_durable_attempt_owners" {
		return row, nil, nil
	}
	diagnostics := &runnerauth.ProjectDiagnostics{Source: source.String, Truncated: truncated, Records: []runnerauth.DiagnosticAttempt{}, Admissions: []runnerauth.DiagnosticAdmission{}, Counts: map[string]int{}, Unavailable: map[string]string{}}
	diagnostics.ObservedAt = diagnosticsAt.Time
	if runtimeAt.Valid {
		diagnostics.RuntimeObservedAt = runtimeAt.Time
	}
	if buildObserved.Valid {
		diagnostics.RunningBuild = &runnerauth.BuildEvidence{Version: buildVersion.String, Commit: buildCommit.String, Source: buildSource.String, SHA256: buildSHA256.String, OS: buildOS.String, Architecture: buildArchitecture.String, VerifiedRelease: buildVerified.Bool, ObservedAt: buildObserved.Time}
	}
	countRows, err := tx.DB.Query(ctx, `SELECT count_key,count_value FROM runner_project_diagnostic_counts WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 ORDER BY count_key`, tx.Organization, runnerID, project)
	if err != nil {
		return runnerstore.ProjectObservation{}, nil, pgcore.MapError(ctx, err)
	}
	for countRows.Next() {
		var key string
		var value int
		if err := countRows.Scan(&key, &value); err != nil {
			countRows.Close()
			return runnerstore.ProjectObservation{}, nil, pgcore.MapError(ctx, err)
		}
		diagnostics.Counts[key] = value
	}
	if err := pgcore.MapError(ctx, countRows.Err()); err != nil {
		countRows.Close()
		return runnerstore.ProjectObservation{}, nil, err
	}
	countRows.Close()
	rows, err := tx.DB.Query(ctx, `SELECT position,record_key,issue_id,local_attempt_id,native_attempt_id,generation,fence,stage,running,native_claim,provider_completed_at,host_operation,operation_pending,lease_renewed_at,membership,operation_started_at,operation_observed_at,latest_error_code,latest_error,deferred_at,retry_at,retry_attempt,recovery_owner,lease_expires_at FROM runner_project_diagnostic_attempts WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 AND ($4='' OR issue_id=$4) ORDER BY position`, tx.Organization, runnerID, project, issueID)
	if err != nil {
		return runnerstore.ProjectObservation{}, nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	attempts := make([]runnerstore.ProjectDiagnosticAttempt, 0)
	for rows.Next() {
		var attempt runnerstore.ProjectDiagnosticAttempt
		var completedAt, renewedAt, startedAt, operationObservedAt, deferredAt, retryAt, leaseExpiresAt pgtype.Timestamptz
		var membership []string
		if err := rows.Scan(&attempt.Position, &attempt.RecordKey, &attempt.IssueID, &attempt.LocalAttemptID, &attempt.NativeAttemptID, &attempt.Generation, &attempt.Fence, &attempt.Stage, &attempt.Running, &attempt.NativeClaim, &completedAt, &attempt.HostOperation, &attempt.OperationPending, &renewedAt, &membership, &startedAt, &operationObservedAt, &attempt.LatestErrorCode, &attempt.LatestError, &deferredAt, &retryAt, &attempt.RetryAttempt, &attempt.RecoveryOwner, &leaseExpiresAt); err != nil {
			return runnerstore.ProjectObservation{}, nil, pgcore.MapError(ctx, err)
		}
		attempt.Membership = append([]string(nil), membership...)
		if len(attempt.Membership) == 0 {
			if attempt.Running {
				attempt.Membership = append(attempt.Membership, "running")
			}
			if attempt.NativeClaim {
				attempt.Membership = append(attempt.Membership, "native_claim")
			}
		}
		if completedAt.Valid {
			attempt.ProviderCompletedAt = &completedAt.Time
		}
		if renewedAt.Valid {
			attempt.LeaseRenewedAt = &renewedAt.Time
		}
		if startedAt.Valid {
			attempt.OperationStartedAt = &startedAt.Time
		}
		if operationObservedAt.Valid {
			attempt.OperationObservedAt = &operationObservedAt.Time
		}
		if deferredAt.Valid {
			attempt.DeferredAt = &deferredAt.Time
		}
		if retryAt.Valid {
			attempt.RetryAt = &retryAt.Time
		}
		if leaseExpiresAt.Valid {
			attempt.LeaseExpiresAt = &leaseExpiresAt.Time
		}
		attempts = append(attempts, attempt)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return runnerstore.ProjectObservation{}, nil, err
	}
	rows.Close()
	for i := range attempts {
		attempt := &attempts[i]
		record := runnerauth.DiagnosticAttempt{Key: attempt.RecordKey, IssueID: attempt.IssueID, LocalAttemptID: attempt.LocalAttemptID, NativeAttemptID: attempt.NativeAttemptID, Generation: uint64(attempt.Generation), Fence: attempt.Fence, Stage: attempt.Stage, Membership: attempt.Membership, HostOperation: attempt.HostOperation, OperationPending: attempt.OperationPending, LatestErrorCode: attempt.LatestErrorCode, LatestError: attempt.LatestError, RetryAttempt: attempt.RetryAttempt, RecoveryOwner: attempt.RecoveryOwner, Unavailable: attempt.Unavailable}
		if attempt.ProviderCompletedAt != nil {
			record.ProviderCompletedAt = *attempt.ProviderCompletedAt
		}
		if attempt.OperationStartedAt != nil {
			record.OperationStartedAt = *attempt.OperationStartedAt
		}
		if attempt.OperationObservedAt != nil {
			record.OperationObservedAt = *attempt.OperationObservedAt
		}
		if attempt.DeferredAt != nil {
			record.DeferredAt = *attempt.DeferredAt
		}
		if attempt.RetryAt != nil {
			record.RetryAt = *attempt.RetryAt
		}
		if attempt.LeaseRenewedAt != nil {
			record.LeaseRenewedAt = *attempt.LeaseRenewedAt
		}
		if attempt.LeaseExpiresAt != nil {
			record.LeaseExpiresAt = *attempt.LeaseExpiresAt
		}
		diagnostics.Records = append(diagnostics.Records, record)
	}
	if err := readProjectDiagnosticAdmissions(ctx, tx, runnerID, project, diagnostics); err != nil {
		return runnerstore.ProjectObservation{}, nil, err
	}
	if err := readProjectDiagnosticUnavailable(ctx, tx, runnerID, project, diagnostics, attempts); err != nil {
		return runnerstore.ProjectObservation{}, nil, err
	}
	row.Diagnostics = diagnostics
	return row, attempts, nil
}

func RunnerProjectObservationRunners(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, now time.Time, limit int) ([]string, bool, error) {
	if project == "" || now.IsZero() || limit < 1 || limit > 100 {
		return nil, false, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT o.runner_id FROM runner_project_observations o JOIN runner_identities r ON r.organization_id=o.organization_id AND r.runner_id=o.runner_id JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id JOIN projects p ON p.organization_id=o.organization_id AND p.id=o.project_id AND p.deleted_at IS NULL WHERE o.organization_id=$1 AND o.project_id=$2 AND r.removed_at IS NULL AND r.expires_at>$3 AND t.scope='worker' AND t.key_kind='service' AND t.revoked_at IS NULL AND t.created_at<=$3 AND (t.expires_at IS NULL OR t.expires_at>$3) AND (r.scope='organization' OR EXISTS (SELECT 1 FROM token_grants g WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=p.id)) ORDER BY o.runner_id LIMIT $4`, tx.Organization, project, now, limit+1)
	if err != nil {
		return nil, false, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	runners := make([]string, 0, limit)
	for rows.Next() {
		var runner string
		if err := rows.Scan(&runner); err != nil {
			return nil, false, pgcore.MapError(ctx, err)
		}
		runners = append(runners, runner)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, false, err
	}
	truncated := len(runners) > limit
	if truncated {
		runners = runners[:limit]
	}
	return runners, truncated, nil
}

func readProjectDiagnosticUnavailable(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, diagnostics *runnerauth.ProjectDiagnostics, attempts []runnerstore.ProjectDiagnosticAttempt) error {
	rows, err := tx.DB.Query(ctx, `SELECT source,position,unavailable_key,reason FROM runner_project_diagnostic_unavailable WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 ORDER BY source,position,unavailable_key`, tx.Organization, runnerID, project)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var source string
		var position int
		var key, reason string
		if err := rows.Scan(&source, &position, &key, &reason); err != nil {
			return pgcore.MapError(ctx, err)
		}
		switch source {
		case "snapshot":
			diagnostics.Unavailable[key] = reason
		case "attempt":
			for index := range attempts {
				if attempts[index].Position == position {
					if diagnostics.Records[index].Unavailable == nil {
						diagnostics.Records[index].Unavailable = map[string]string{}
					}
					diagnostics.Records[index].Unavailable[key] = reason
					if attempts[index].Unavailable == nil {
						attempts[index].Unavailable = map[string]string{}
					}
					attempts[index].Unavailable[key] = reason
					break
				}
			}
		case "admission":
			if position >= 0 && position < len(diagnostics.Admissions) {
				diagnostics.Admissions[position].Unavailable[key] = reason
			}
		}
	}
	return pgcore.MapError(ctx, rows.Err())
}

func readProjectDiagnosticAdmissions(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, diagnostics *runnerauth.ProjectDiagnostics) error {
	rows, err := tx.DB.Query(ctx, `SELECT issue_id,work_item_revision,observed_at,result,predicate,repository_reservations,host_landing_occupancy,provider_role,provider_backend,provider_model FROM runner_project_diagnostic_admissions WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 ORDER BY position`, tx.Organization, runnerID, project)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var admission runnerauth.DiagnosticAdmission
		var reservations []string
		var role, backend, model string
		if err := rows.Scan(&admission.IssueID, &admission.WorkItemRevision, &admission.ObservedAt, &admission.Result, &admission.Predicate, &reservations, &admission.HostLandingOccupancy, &role, &backend, &model); err != nil {
			return pgcore.MapError(ctx, err)
		}
		admission.RepositoryReservations = append([]string(nil), reservations...)
		if role != "" || backend != "" || model != "" {
			admission.ProviderRequirement = &providercapacity.Requirement{Role: role, Backend: backend, Model: model}
		}
		admission.Unavailable = map[string]string{}
		diagnostics.Admissions = append(diagnostics.Admissions, admission)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return err
	}
	rows.Close()
	return nil
}

func ReplaceRunnerProjectObservation(ctx context.Context, tx pgcore.Transaction, row runnerstore.ProjectObservation, attempts []runnerstore.ProjectDiagnosticAttempt) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := row.Validate(attempts); err != nil {
		return err
	}
	currentDigest, write, err := mergeRunnerProjectObservation(ctx, tx, row)
	if err != nil || !write {
		return err
	}
	attemptRows := make([][]any, 0, len(attempts))
	unavailableRows := make([][]any, 0)
	for _, attempt := range attempts {
		if attempt.Membership == nil {
			attempt.Membership = []string{}
		}
		attemptRows = append(attemptRows, []any{row.OrganizationID, row.RunnerID, row.ProjectID, attempt.Position, attempt.RecordKey, attempt.IssueID, attempt.LocalAttemptID, attempt.NativeAttemptID, attempt.Generation, attempt.Fence, attempt.Stage, attempt.Running, attempt.NativeClaim, attempt.ProviderCompletedAt, attempt.HostOperation, attempt.OperationPending, attempt.LeaseRenewedAt, attempt.Membership, attempt.OperationStartedAt, attempt.OperationObservedAt, attempt.LatestErrorCode, attempt.LatestError, attempt.DeferredAt, attempt.RetryAt, attempt.RetryAttempt, attempt.RecoveryOwner, attempt.LeaseExpiresAt})
		for key, reason := range attempt.Unavailable {
			unavailableRows = append(unavailableRows, []any{row.OrganizationID, row.RunnerID, row.ProjectID, "attempt", attempt.Position, key, reason})
		}
	}
	admissionRows := make([][]any, 0)
	countRows := make([][]any, 0)
	if row.Diagnostics != nil {
		for position, admission := range row.Diagnostics.Admissions {
			if admission.RepositoryReservations == nil {
				admission.RepositoryReservations = []string{}
			}
			requirement := providercapacity.Requirement{}
			if admission.ProviderRequirement != nil {
				requirement = *admission.ProviderRequirement
			}
			admissionRows = append(admissionRows, []any{row.OrganizationID, row.RunnerID, row.ProjectID, position, admission.IssueID, admission.WorkItemRevision, admission.ObservedAt, admission.Result, admission.Predicate, admission.RepositoryReservations, admission.HostLandingOccupancy, requirement.Role, requirement.Backend, requirement.Model})
			for key, reason := range admission.Unavailable {
				unavailableRows = append(unavailableRows, []any{row.OrganizationID, row.RunnerID, row.ProjectID, "admission", position, key, reason})
			}
		}
		for key, value := range row.Diagnostics.Counts {
			countRows = append(countRows, []any{row.OrganizationID, row.RunnerID, row.ProjectID, key, value})
		}
		for key, reason := range row.Diagnostics.Unavailable {
			unavailableRows = append(unavailableRows, []any{row.OrganizationID, row.RunnerID, row.ProjectID, "snapshot", -1, key, reason})
		}
	}
	tables := []ReportRows{
		{Name: "runner_project_diagnostic_attempts", Columns: "organization_id,runner_id,project_id,position,record_key,issue_id,local_attempt_id,native_attempt_id,generation,fence,stage,running,native_claim,provider_completed_at,host_operation,operation_pending,lease_renewed_at,membership,operation_started_at,operation_observed_at,latest_error_code,latest_error,deferred_at,retry_at,retry_attempt,recovery_owner,lease_expires_at", Types: "text,text,text,integer,text,text,bigint,text,bigint,bigint,text,boolean,boolean,timestamptz,text,boolean,timestamptz,text[],timestamptz,timestamptz,text,text,timestamptz,timestamptz,integer,text,timestamptz", Rows: attemptRows},
		{Name: "runner_project_diagnostic_admissions", Columns: "organization_id,runner_id,project_id,position,issue_id,work_item_revision,observed_at,result,predicate,repository_reservations,host_landing_occupancy,provider_role,provider_backend,provider_model", Types: "text,text,text,integer,text,bigint,timestamptz,text,text,text[],bigint,text,text,text", Rows: admissionRows},
		{Name: "runner_project_diagnostic_counts", Columns: "organization_id,runner_id,project_id,count_key,count_value", Types: "text,text,text,text,bigint", Rows: countRows},
		{Name: "runner_project_diagnostic_unavailable", Columns: "organization_id,runner_id,project_id,source,position,unavailable_key,reason", Types: "text,text,text,text,integer,text,text", Rows: unavailableRows},
	}
	if currentDigest != row.SnapshotDigest {
		if err := writeRunnerProjectDiagnosticDetails(ctx, tx, row); err != nil {
			return err
		}
	}
	for _, table := range tables {
		equal, err := ReportRowsMatch(ctx, tx, row.RunnerID, row.ProjectID, []ReportRows{table})
		if err != nil {
			return err
		}
		if equal {
			continue
		}
		if _, err := tx.DB.Exec(ctx, `DELETE FROM `+table.Name+` WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, row.OrganizationID, row.RunnerID, row.ProjectID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if err := InsertCurrentRows(ctx, tx, table); err != nil {
			return err
		}
	}
	return nil
}

type runnerObservationHead struct {
	observed    time.Time
	diagnostics pgtype.Timestamptz
	runtime     pgtype.Timestamptz
	digest      string
}

func mergeRunnerProjectObservation(ctx context.Context, tx pgcore.Transaction, row runnerstore.ProjectObservation) (string, bool, error) {
	for attempt := range 2 {
		var current runnerObservationHead
		err := tx.DB.QueryRow(ctx, `SELECT observed_at,diagnostics_at,runtime_observed_at,snapshot_digest FROM runner_project_observations WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 FOR UPDATE`, row.OrganizationID, row.RunnerID, row.ProjectID).Scan(&current.observed, &current.diagnostics, &current.runtime, &current.digest)
		if errors.Is(err, pgx.ErrNoRows) {
			result, err := tx.DB.Exec(ctx, `INSERT INTO runner_project_observations (organization_id,runner_id,project_id,observed_at,diagnostics_at,runtime_observed_at,snapshot_digest) VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (organization_id,runner_id,project_id) DO NOTHING`, row.OrganizationID, row.RunnerID, row.ProjectID, row.ObservedAt, row.DiagnosticsAt, row.RuntimeObservedAt, row.SnapshotDigest)
			if err != nil {
				return "", false, pgcore.MapError(ctx, err)
			}
			if result.RowsAffected() == 1 {
				return "", true, nil
			}
			continue
		}
		if err != nil {
			return "", false, pgcore.MapError(ctx, err)
		}
		if attempt > 0 && row.ObservedAt.Before(current.observed) {
			return "", false, nil
		}
		diagnostics, runtime, err := mergeRunnerObservationComponents(current, row)
		if err != nil {
			return "", false, err
		}
		runtimeChanged := runtime.Valid != current.runtime.Valid || runtime.Valid && !runtime.Time.Equal(current.runtime.Time)
		if !diagnostics && !runtimeChanged {
			return "", false, nil
		}
		if !diagnostics {
			_, err := tx.DB.Exec(ctx, `UPDATE runner_project_observations SET observed_at=$4,runtime_observed_at=$5 WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, row.OrganizationID, row.RunnerID, row.ProjectID, row.ObservedAt, runtime)
			return "", false, pgcore.MapError(ctx, err)
		}
		if _, err := tx.DB.Exec(ctx, `UPDATE runner_project_observations SET observed_at=$4,diagnostics_at=$5,runtime_observed_at=$6,snapshot_digest=$7 WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, row.OrganizationID, row.RunnerID, row.ProjectID, row.ObservedAt, row.DiagnosticsAt, runtime, row.SnapshotDigest); err != nil {
			return "", false, pgcore.MapError(ctx, err)
		}
		return current.digest, true, nil
	}
	return "", false, runnerstore.ErrStaleObservation
}

func mergeRunnerObservationComponents(current runnerObservationHead, row runnerstore.ProjectObservation) (bool, pgtype.Timestamptz, error) {
	row.ObservedAt = row.ObservedAt.Truncate(time.Microsecond)
	for _, at := range []**time.Time{&row.DiagnosticsAt, &row.RuntimeObservedAt} {
		if *at != nil {
			truncated := (*at).Truncate(time.Microsecond)
			*at = &truncated
		}
	}
	if row.ObservedAt.Before(current.observed) || row.ObservedAt.Equal(current.observed) && row.SnapshotDigest != current.digest {
		return false, pgtype.Timestamptz{}, runnerstore.ErrStaleObservation
	}
	diagnostics := false
	switch {
	case row.DiagnosticsAt == nil:
		diagnostics = !current.diagnostics.Valid
	case !current.diagnostics.Valid || row.DiagnosticsAt.After(current.diagnostics.Time):
		diagnostics = true
	case row.DiagnosticsAt.Equal(current.diagnostics.Time):
		if row.SnapshotDigest != current.digest {
			return false, pgtype.Timestamptz{}, runnerstore.ErrStaleObservation
		}
		diagnostics = true
	}
	runtime := current.runtime
	switch {
	case row.RuntimeObservedAt != nil:
		if !current.runtime.Valid || row.RuntimeObservedAt.After(current.runtime.Time) {
			runtime = pgtype.Timestamptz{Time: *row.RuntimeObservedAt, Valid: true}
		}
	case diagnostics && row.DiagnosticsAt != nil && (!current.runtime.Valid || row.DiagnosticsAt.After(current.runtime.Time)):
		runtime = pgtype.Timestamptz{}
	}
	return diagnostics, runtime, nil
}

func writeRunnerProjectDiagnosticDetails(ctx context.Context, tx pgcore.Transaction, row runnerstore.ProjectObservation) error {
	source := ""
	truncated := false
	var version, commit, buildSource, sha256, os, architecture any
	var verified, buildObserved any
	if row.Diagnostics != nil {
		source = row.Diagnostics.Source
		truncated = row.Diagnostics.Truncated
		if build := row.Diagnostics.RunningBuild; build != nil {
			version, commit, buildSource, sha256, os, architecture = build.Version, build.Commit, build.Source, build.SHA256, build.OS, build.Architecture
			verified, buildObserved = build.VerifiedRelease, build.ObservedAt
		}
	}
	_, err := tx.DB.Exec(ctx, `UPDATE runner_project_observations SET diagnostics_source=$4,diagnostics_truncated=$5,build_version=$6,build_commit=$7,build_source=$8,build_sha256=$9,build_os=$10,build_architecture=$11,build_verified_release=$12,build_observed_at=$13 WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, row.OrganizationID, row.RunnerID, row.ProjectID, source, truncated, version, commit, buildSource, sha256, os, architecture, verified, buildObserved)
	return pgcore.MapError(ctx, err)
}
