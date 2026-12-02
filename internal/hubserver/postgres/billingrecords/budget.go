package billingrecords

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func BillingMonthlyPolicy(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID) (billingstore.MonthlyPolicy, error) {
	var row billingstore.MonthlyPolicy
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,project_id,revision,enabled,mode,luna_micros,runner_micros,sprite_micros,total_micros,actor_id,updated_at FROM monthly_budget_policies WHERE organization_id=$1 AND project_id=$2 ORDER BY revision DESC LIMIT 1`, tx.Organization, project).Scan(&row.OrganizationID, &row.ProjectID, &row.Revision, &row.Policy.Enabled, &row.Policy.Mode, &row.Policy.LunaMicros, &row.Policy.RunnerMicros, &row.Policy.SpriteMicros, &row.Policy.TotalMicros, &row.Actor, &row.UpdatedAt)
	return row, pgcore.MapError(ctx, err)
}

func SetBillingMonthlyPolicy(ctx context.Context, tx pgcore.Transaction, host BudgetHost, row billingstore.MonthlyPolicy, expected tracker.Revision) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := row.Policy.Validate(); err != nil {
		return err
	}
	if err := host.LockAccessOrganization(ctx); err != nil {
		return err
	}
	previous, err := BillingMonthlyPolicy(ctx, tx, row.ProjectID)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return err
	}
	if previous.Revision != expected {
		return corestore.ErrRevisionConflict
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO monthly_budget_policies(organization_id,project_id,revision,enabled,mode,luna_micros,runner_micros,sprite_micros,total_micros,actor_id,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, tx.Organization, row.ProjectID, expected+1, row.Policy.Enabled, row.Policy.EffectiveMode(), row.Policy.LunaMicros, row.Policy.RunnerMicros, row.Policy.SpriteMicros, row.Policy.TotalMicros, row.Actor, row.UpdatedAt)
	return pgcore.MapError(ctx, err)
}

func ImportBillingMonthlyPolicy(ctx context.Context, tx pgcore.Transaction, host BudgetHost, row billingstore.MonthlyPolicy) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if row.Revision < 1 || row.UpdatedAt.IsZero() {
		return billingstore.ErrInvalidBudgetFact
	}
	if err := row.Policy.Validate(); err != nil {
		return err
	}
	if row.ProjectID != "" {
		if err := host.ProjectExists(ctx, row.ProjectID); err != nil {
			return err
		}
	}
	row.Policy.Mode = row.Policy.EffectiveMode()
	row.UpdatedAt = recordTime(row.UpdatedAt)
	_, err := tx.DB.Exec(ctx, `INSERT INTO monthly_budget_policies(organization_id,project_id,revision,enabled,mode,luna_micros,runner_micros,sprite_micros,total_micros,actor_id,updated_at)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT (organization_id,project_id,revision) DO NOTHING`, tx.Organization, row.ProjectID, row.Revision, row.Policy.Enabled, row.Policy.Mode, row.Policy.LunaMicros, row.Policy.RunnerMicros, row.Policy.SpriteMicros, row.Policy.TotalMicros, row.Actor, row.UpdatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	var current billingstore.MonthlyPolicy
	if err := tx.DB.QueryRow(ctx, `SELECT organization_id,project_id,revision,enabled,mode,luna_micros,runner_micros,sprite_micros,total_micros,actor_id,updated_at
FROM monthly_budget_policies WHERE organization_id=$1 AND project_id=$2 AND revision=$3`, tx.Organization, row.ProjectID, row.Revision).Scan(&current.OrganizationID, &current.ProjectID, &current.Revision, &current.Policy.Enabled, &current.Policy.Mode, &current.Policy.LunaMicros, &current.Policy.RunnerMicros, &current.Policy.SpriteMicros, &current.Policy.TotalMicros, &current.Actor, &current.UpdatedAt); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if !sameImportedMonthlyPolicy(current, row) {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func sameImportedMonthlyPolicy(left, right billingstore.MonthlyPolicy) bool {
	return left.OrganizationID == right.OrganizationID && left.ProjectID == right.ProjectID && left.Revision == right.Revision &&
		left.Policy.Enabled == right.Policy.Enabled && left.Policy.EffectiveMode() == right.Policy.EffectiveMode() &&
		sameOptionalMicros(left.Policy.LunaMicros, right.Policy.LunaMicros) && sameOptionalMicros(left.Policy.RunnerMicros, right.Policy.RunnerMicros) &&
		sameOptionalMicros(left.Policy.SpriteMicros, right.Policy.SpriteMicros) && sameOptionalMicros(left.Policy.TotalMicros, right.Policy.TotalMicros) &&
		left.Actor == right.Actor && left.UpdatedAt.Equal(right.UpdatedAt)
}

func sameOptionalMicros(left, right *int64) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func BillingMonthlyAdmission(ctx context.Context, tx pgcore.Transaction, issueID tracker.WorkItemID) (billingstore.MonthlyAdmission, error) {
	row, err := tx.Queries.BillingMonthlyAdmission(ctx, pgquery.BillingMonthlyAdmissionParams{OrganizationID: tx.Organization, IssueID: int64(issueID)})
	return billingstore.MonthlyAdmission{OrganizationID: row.OrganizationID, IssueID: tracker.WorkItemID(row.IssueID), AdmittedAt: row.AdmittedAt}, pgcore.MapError(ctx, err)
}

func RecordBillingMonthlyAdmission(ctx context.Context, tx pgcore.Transaction, row billingstore.MonthlyAdmission) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if row.IssueID <= 0 || row.AdmittedAt.IsZero() {
		return billingstore.ErrInvalidBudgetFact
	}
	_, err := tx.Queries.RecordBillingMonthlyAdmission(ctx, pgquery.RecordBillingMonthlyAdmissionParams{OrganizationID: tx.Organization, IssueID: int64(row.IssueID), AdmittedAt: row.AdmittedAt})
	return pgcore.MapError(ctx, err)
}

func ImportBillingMonthlyAdmission(ctx context.Context, tx pgcore.Transaction, row billingstore.MonthlyAdmission) error {
	if err := RecordBillingMonthlyAdmission(ctx, tx, row); err != nil {
		return err
	}
	current, err := BillingMonthlyAdmission(ctx, tx, row.IssueID)
	if err != nil {
		return err
	}
	if !current.AdmittedAt.Equal(recordTime(row.AdmittedAt)) {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func BillingMonthlyLease(ctx context.Context, tx pgcore.Transaction, leaseID tracker.LeaseID) (billingstore.MonthlyLease, error) {
	row, err := tx.Queries.BillingMonthlyLease(ctx, pgquery.BillingMonthlyLeaseParams{OrganizationID: tx.Organization, LeaseID: string(leaseID)})
	return billingstore.MonthlyLease{OrganizationID: row.OrganizationID, LeaseID: tracker.LeaseID(row.LeaseID), LunaAPI: row.LunaApi, RunnerAPI: row.RunnerApi, SpriteInfrastructure: row.SpriteInfrastructure}, pgcore.MapError(ctx, err)
}

func RecordBillingMonthlyLease(ctx context.Context, tx pgcore.Transaction, row billingstore.MonthlyLease) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if row.LeaseID == "" {
		return billingstore.ErrInvalidBudgetFact
	}
	n, err := tx.Queries.RecordBillingMonthlyLease(ctx, pgquery.RecordBillingMonthlyLeaseParams{OrganizationID: tx.Organization, LeaseID: string(row.LeaseID), LunaApi: row.LunaAPI, RunnerApi: row.RunnerAPI, SpriteInfrastructure: row.SpriteInfrastructure})
	if err != nil || n != 0 {
		return pgcore.MapError(ctx, err)
	}
	previous, err := BillingMonthlyLease(ctx, tx, row.LeaseID)
	if err != nil {
		return err
	}
	if previous.LunaAPI != row.LunaAPI || previous.RunnerAPI != row.RunnerAPI || previous.SpriteInfrastructure != row.SpriteInfrastructure {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func BillingMonthlyAdmittedCandidate(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, now time.Time) (bool, error) {
	if project == "" {
		allowed, err := tx.Queries.BillingMonthlyOrganizationAdmittedCandidate(ctx, pgquery.BillingMonthlyOrganizationAdmittedCandidateParams{OrganizationID: tx.Organization, AvailableAt: now})
		return allowed, pgcore.MapError(ctx, err)
	}
	allowed, err := tx.Queries.BillingMonthlyAdmittedCandidate(ctx, pgquery.BillingMonthlyAdmittedCandidateParams{OrganizationID: tx.Organization, ProjectID: project, AvailableAt: now})
	return allowed, pgcore.MapError(ctx, err)
}

func BillingMonthlyRetainsMachine(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, machine tracker.MachineID) (bool, error) {
	retained, err := tx.Queries.BillingMonthlyRetainsMachine(ctx, pgquery.BillingMonthlyRetainsMachineParams{OrganizationID: tx.Organization, ProjectID: project, MachineID: string(machine)})
	return retained, pgcore.MapError(ctx, err)
}
