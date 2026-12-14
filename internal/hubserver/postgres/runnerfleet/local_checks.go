package runnerfleet

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func RunnerLocalChecks(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID) (runnerauth.LocalChecks, error) {
	var checks runnerauth.LocalChecks
	var signIn backendSignInColumns
	var setupDeclared pgtype.Bool
	var checkoutAt, configurationAt, doctorAt, providerAt pgtype.Timestamptz
	err := tx.DB.QueryRow(ctx, `SELECT commit_name,commit_email,commit_signing,checkout_message,checkout_fix,runner_setup_declared,setup,checkout,configuration_message,configuration_fix,configuration,checkout_at,configuration_at,doctor_at,provider_at,doctor,provider,observed_at,backend_ids,backend_kinds,backend_sign_in_statuses
		FROM runner_local_checks WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runnerID, project).
		Scan(&checks.CommitName, &checks.CommitEmail, &checks.CommitSigning, &checks.CheckoutMessage, &checks.CheckoutFix, &setupDeclared, &checks.Setup, &checks.Checkout, &checks.ConfigurationMessage, &checks.ConfigurationFix, &checks.Configuration, &checkoutAt, &configurationAt, &doctorAt, &providerAt, &checks.Doctor, &checks.Provider, &checks.ObservedAt, &signIn.ids, &signIn.kinds, &signIn.statuses)
	if err != nil {
		return runnerauth.LocalChecks{}, pgcore.MapError(ctx, err)
	}
	if err := signIn.decode(&checks); err != nil {
		return runnerauth.LocalChecks{}, err
	}
	if setupDeclared.Valid {
		value := setupDeclared.Bool
		checks.RunnerSetupDeclared = &value
	}
	checks.CheckoutAt = localCheckTime(checkoutAt)
	checks.ConfigurationAt = localCheckTime(configurationAt)
	checks.DoctorAt = localCheckTime(doctorAt)
	checks.ProviderAt = localCheckTime(providerAt)
	rows, err := tx.DB.Query(ctx, `SELECT position,kind FROM runner_local_check_providers WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 ORDER BY position`, tx.Organization, runnerID, project)
	if err != nil {
		return runnerauth.LocalChecks{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var position int
		var kind string
		if err := rows.Scan(&position, &kind); err != nil {
			return runnerauth.LocalChecks{}, pgcore.MapError(ctx, err)
		}
		if position != len(checks.ProviderKinds) {
			return runnerauth.LocalChecks{}, corestore.ErrInvalidPage
		}
		checks.ProviderKinds = append(checks.ProviderKinds, kind)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return runnerauth.LocalChecks{}, err
	}
	if checks.Validate() != nil || checks.ObservedAt.IsZero() {
		return runnerauth.LocalChecks{}, corestore.ErrInvalidPage
	}
	return checks, nil
}

func ReplaceRunnerLocalChecks(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, checks runnerauth.LocalChecks, ensureRunner, ensureProject func() error) error {
	if runnerID == "" || project == "" || checks.Validate() != nil || checks.ObservedAt.IsZero() {
		return runnerstore.ErrInvalidRecord
	}
	if err := ensureRunner(); err != nil {
		return err
	}
	if err := ensureProject(); err != nil {
		return err
	}
	backendIDs, backendKinds, backendStatuses := encodeBackendSignIn(checks.BackendSignIn)
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_local_checks
		(organization_id,runner_id,project_id,commit_name,commit_email,commit_signing,checkout_message,checkout_fix,runner_setup_declared,setup,checkout,configuration_message,configuration_fix,configuration,checkout_at,configuration_at,doctor_at,provider_at,doctor,provider,observed_at,backend_ids,backend_kinds,backend_sign_in_statuses)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)
		ON CONFLICT(organization_id,runner_id,project_id) DO UPDATE SET commit_name=EXCLUDED.commit_name,commit_email=EXCLUDED.commit_email,commit_signing=EXCLUDED.commit_signing,checkout_message=EXCLUDED.checkout_message,checkout_fix=EXCLUDED.checkout_fix,runner_setup_declared=EXCLUDED.runner_setup_declared,setup=EXCLUDED.setup,checkout=EXCLUDED.checkout,configuration_message=EXCLUDED.configuration_message,configuration_fix=EXCLUDED.configuration_fix,configuration=EXCLUDED.configuration,checkout_at=EXCLUDED.checkout_at,configuration_at=EXCLUDED.configuration_at,doctor_at=EXCLUDED.doctor_at,provider_at=EXCLUDED.provider_at,doctor=EXCLUDED.doctor,provider=EXCLUDED.provider,observed_at=EXCLUDED.observed_at,backend_ids=EXCLUDED.backend_ids,backend_kinds=EXCLUDED.backend_kinds,backend_sign_in_statuses=EXCLUDED.backend_sign_in_statuses`, tx.Organization, runnerID, project, checks.CommitName, checks.CommitEmail, checks.CommitSigning, checks.CheckoutMessage, checks.CheckoutFix, boolValue(checks.RunnerSetupDeclared), checks.Setup, checks.Checkout, checks.ConfigurationMessage, checks.ConfigurationFix, checks.Configuration, localCheckTimeArg(checks.CheckoutAt), localCheckTimeArg(checks.ConfigurationAt), localCheckTimeArg(checks.DoctorAt), localCheckTimeArg(checks.ProviderAt), checks.Doctor, checks.Provider, checks.ObservedAt, backendIDs, backendKinds, backendStatuses)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_local_check_providers WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runnerID, project); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for position, kind := range checks.ProviderKinds {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_local_check_providers(organization_id,runner_id,project_id,position,kind) VALUES($1,$2,$3,$4,$5)`, tx.Organization, runnerID, project, position, kind); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func PlacementBackendSignIn(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, runners []string) (map[string]runnerauth.LocalChecks, error) {
	if project == "" || len(runners) == 0 || len(runners) > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT runner_id,backend_ids,backend_kinds,backend_sign_in_statuses FROM runner_local_checks
		WHERE organization_id=$1 AND project_id=$2 AND runner_id=ANY($3)`, tx.Organization, project, runners)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make(map[string]runnerauth.LocalChecks, len(runners))
	for rows.Next() {
		var runner string
		var columns backendSignInColumns
		if err := rows.Scan(&runner, &columns.ids, &columns.kinds, &columns.statuses); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		var checks runnerauth.LocalChecks
		if err := columns.decode(&checks); err != nil {
			return nil, err
		}
		result[runner] = checks
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func localCheckTime(value pgtype.Timestamptz) time.Time {
	if value.Valid {
		return value.Time
	}
	return time.Time{}
}

func localCheckTimeArg(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

func boolValue(value *bool) any {
	if value == nil {
		return nil
	}
	return *value
}

type backendSignInColumns struct {
	ids, kinds, statuses []string
}

func (c backendSignInColumns) decode(checks *runnerauth.LocalChecks) error {
	if len(c.ids) != len(c.kinds) || len(c.ids) != len(c.statuses) {
		return corestore.ErrInvalidPage
	}
	for i, id := range c.ids {
		checks.BackendSignIn = append(checks.BackendSignIn, runnerauth.BackendSignIn{ID: id, Kind: c.kinds[i], Status: c.statuses[i]})
	}
	return nil
}

func encodeBackendSignIn(results []runnerauth.BackendSignIn) (ids, kinds, statuses []string) {
	ids = make([]string, len(results))
	kinds = make([]string, len(results))
	statuses = make([]string, len(results))
	for i, result := range results {
		ids[i], kinds[i], statuses[i] = result.ID, result.Kind, result.Status
	}
	return ids, kinds, statuses
}
