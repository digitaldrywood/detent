package postgres

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/billingrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerevents"
	"github.com/digitaldrywood/detent/internal/storagecatalog"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type CreditHistoryImportSource = billingrecords.CreditHistoryImportSource
type CreditHistoryImportResult = billingrecords.CreditHistoryImportResult
type CostImportSource = billingrecords.CostImportSource
type CostImportProgress = billingrecords.CostImportProgress
type BudgetOverride = billingrecords.BudgetOverride
type BudgetOverridePolicy = billingrecords.BudgetOverridePolicy
type BudgetOverrideReader = billingrecords.BudgetOverrideReader
type BudgetOverrideWriter = billingrecords.BudgetOverrideWriter
type BudgetOverrideCommandWriter = billingrecords.BudgetOverrideCommandWriter

var ErrCostImport = billingrecords.ErrCostImport
var ErrBudgetOverride = billingrecords.ErrBudgetOverride

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func schemaFromCatalog(catalog storagecatalog.Catalog) storagecatalog.Schema {
	return billingrecords.SchemaFromCatalog(catalog)
}

type billingSessionHost struct{ s *session }

func (h billingSessionHost) LockAccessOrganization(ctx context.Context) error {
	return h.s.LockAccessOrganization(ctx)
}

func (h billingSessionHost) ProjectExists(ctx context.Context, id tracker.ProjectID) error {
	_, err := h.s.Project(ctx, id)
	return err
}

func (h billingSessionHost) RefreshReportUsage(ctx context.Context, records []billingstore.CostObservation) error {
	return h.s.RefreshReportUsage(ctx, records)
}

type billingImportHost struct{ r *Repository }

func (h billingImportHost) Transaction(ctx context.Context, organization tracker.OrganizationID, readOnly bool, fn func(pgcore.Transaction, billingrecords.CostImportSessionHost) error) error {
	return h.r.transaction(ctx, organization, corestore.Background, readOnly, func(s *session) error {
		return fn(s.transactionHandle(), billingSessionHost{s: s})
	})
}

func (h billingImportHost) PinVerifiedNeutralImport(ctx context.Context, source *neutralimport.Bundle, objects attachment.DetailStore) error {
	return h.r.PinVerifiedNeutralImport(ctx, source, objects)
}

func (r *Repository) ImportCreditHistory(ctx context.Context, source CreditHistoryImportSource) (CreditHistoryImportResult, error) {
	return billingrecords.ImportCreditHistory(ctx, billingImportHost{r: r}, source)
}

func (r *Repository) ImportCostCopy(ctx context.Context, source CostImportSource) (CostImportProgress, error) {
	return billingrecords.ImportCostCopy(ctx, billingImportHost{r: r}, source)
}

func (r *Repository) ReadBudgetOverrides(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, run func(BudgetOverrideReader) error) error {
	return r.transaction(ctx, org, workload, true, func(s *session) error { return run(s) })
}

func (r *Repository) WriteBudgetOverrides(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, run func(BudgetOverrideWriter) error) error {
	return r.transaction(ctx, org, workload, false, func(s *session) error { return run(s) })
}

func (s *session) projectSettingsRevision(ctx context.Context, id tracker.ProjectID) (int64, error) {
	version, err := s.ProjectVersion(ctx, id)
	return version.SettingsRevision, err
}

func (s *session) BillingAccount(ctx context.Context) (billingstore.Account, error) {
	return billingrecords.BillingAccount(ctx, s.transactionHandle())
}

func (s *session) SetBillingAccount(ctx context.Context, row billingstore.Account) error {
	return billingrecords.SetBillingAccount(ctx, s.transactionHandle(), row)
}

func (s *session) CreateBillingAccountIfAbsent(ctx context.Context, row billingstore.Account) (bool, error) {
	return billingrecords.CreateBillingAccountIfAbsent(ctx, s.transactionHandle(), row)
}

func (s *session) DeleteBillingAccount(ctx context.Context) error {
	return billingrecords.DeleteBillingAccount(ctx, s.transactionHandle())
}

func (s *session) DeleteBillingAccountIfMatches(ctx context.Context, accountID, customerID, mode string) error {
	return billingrecords.DeleteBillingAccountIfMatches(ctx, s.transactionHandle(), accountID, customerID, mode)
}

func (s *session) BillingMonthlyPolicy(ctx context.Context, project tracker.ProjectID) (billingstore.MonthlyPolicy, error) {
	return billingrecords.BillingMonthlyPolicy(ctx, s.transactionHandle(), project)
}

func (s *session) SetBillingMonthlyPolicy(ctx context.Context, row billingstore.MonthlyPolicy, expected tracker.Revision) error {
	return billingrecords.SetBillingMonthlyPolicy(ctx, s.transactionHandle(), billingSessionHost{s: s}, row, expected)
}

func (s *session) ImportBillingMonthlyPolicy(ctx context.Context, row billingstore.MonthlyPolicy) error {
	return billingrecords.ImportBillingMonthlyPolicy(ctx, s.transactionHandle(), billingSessionHost{s: s}, row)
}

func (s *session) BillingMonthlyAdmission(ctx context.Context, issueID tracker.WorkItemID) (billingstore.MonthlyAdmission, error) {
	return billingrecords.BillingMonthlyAdmission(ctx, s.transactionHandle(), issueID)
}

func (s *session) RecordBillingMonthlyAdmission(ctx context.Context, row billingstore.MonthlyAdmission) error {
	return billingrecords.RecordBillingMonthlyAdmission(ctx, s.transactionHandle(), row)
}

func (s *session) ImportBillingMonthlyAdmission(ctx context.Context, row billingstore.MonthlyAdmission) error {
	return billingrecords.ImportBillingMonthlyAdmission(ctx, s.transactionHandle(), row)
}

func (s *session) BillingMonthlyLease(ctx context.Context, leaseID tracker.LeaseID) (billingstore.MonthlyLease, error) {
	return billingrecords.BillingMonthlyLease(ctx, s.transactionHandle(), leaseID)
}

func (s *session) RecordBillingMonthlyLease(ctx context.Context, row billingstore.MonthlyLease) error {
	return billingrecords.RecordBillingMonthlyLease(ctx, s.transactionHandle(), row)
}

func (s *session) BillingMonthlyAdmittedCandidate(ctx context.Context, project tracker.ProjectID, now time.Time) (bool, error) {
	return billingrecords.BillingMonthlyAdmittedCandidate(ctx, s.transactionHandle(), project, now)
}

func (s *session) BillingMonthlyRetainsMachine(ctx context.Context, project tracker.ProjectID, machine tracker.MachineID) (bool, error) {
	return billingrecords.BillingMonthlyRetainsMachine(ctx, s.transactionHandle(), project, machine)
}

func (s *session) BillingCostRevision(ctx context.Context, source billingstore.CostSource) (billingstore.CostRevision, error) {
	return billingrecords.BillingCostRevision(ctx, s.transactionHandle(), source)
}

func (s *session) BillingMonthlySpend(ctx context.Context, project tracker.ProjectID, month time.Time) (budget.MonthlySpend, error) {
	return billingrecords.BillingMonthlySpend(ctx, s.transactionHandle(), project, month)
}

func (s *session) RecordBillingCost(ctx context.Context, record billingstore.CostObservation) (bool, error) {
	return billingrecords.RecordBillingCost(ctx, s.transactionHandle(), record)
}

func (s *session) RecordBillingCosts(ctx context.Context, records []billingstore.CostObservation) ([]bool, error) {
	return billingrecords.RecordBillingCosts(ctx, s.transactionHandle(), records)
}

func (s *session) recordBillingCosts(ctx context.Context, records []billingstore.CostObservation, states map[string]*runnerevents.CostState) ([]bool, error) {
	return billingrecords.RecordBillingCostsWithStates(ctx, s.transactionHandle(), records, states)
}

func (s *session) validateBillingCost(record billingstore.CostObservation) error {
	return billingrecords.ValidateBillingCost(s.transactionHandle(), record)
}

func (s *session) validateStoredBillingCost(record billingstore.CostObservation) error {
	return billingrecords.ValidateStoredBillingCost(s.transactionHandle(), record)
}

func (s *session) BillingCostConflict(ctx context.Context, records []billingstore.CostObservation) (bool, error) {
	return billingrecords.BillingCostConflict(ctx, s.transactionHandle(), records)
}

func (s *session) ImportBillingCostRevision(ctx context.Context, record billingstore.CostObservation) (bool, error) {
	return billingrecords.ImportBillingCostRevision(ctx, s.transactionHandle(), record)
}

func (s *session) ReadMonthlyCosts(ctx context.Context, q billingstore.MonthlyCostQuery) (billingstore.MonthlyCostSnapshot, error) {
	return billingrecords.ReadMonthlyCosts(ctx, s.transactionHandle(), q, s.leaseTime)
}

func (s *session) ReadSpriteCosts(ctx context.Context, q billingstore.MonthlyCostQuery) (billingstore.SpriteCostSnapshot, error) {
	return billingrecords.ReadSpriteCosts(ctx, s.transactionHandle(), q)
}

func (s *session) BillingCreditAccount(ctx context.Context, mode string) (billingstore.CreditAccount, error) {
	return billingrecords.BillingCreditAccount(ctx, s.transactionHandle(), s.readOnly, mode)
}

func (s *session) CreateBillingCreditAccount(ctx context.Context, row billingstore.CreditAccount) error {
	return billingrecords.CreateBillingCreditAccount(ctx, s.transactionHandle(), row)
}

func (s *session) NextBillingCreditPurchaseSeq(ctx context.Context, mode string) (billingstore.CreditAccount, error) {
	return billingrecords.NextBillingCreditPurchaseSeq(ctx, s.transactionHandle(), mode)
}

func (s *session) SetBillingCreditFunding(ctx context.Context, row billingstore.CreditAccount) error {
	return billingrecords.SetBillingCreditFunding(ctx, s.transactionHandle(), row)
}

func (s *session) PostBillingCredit(ctx context.Context, row billingstore.CreditTransaction) (bool, error) {
	return billingrecords.PostBillingCredit(ctx, s.transactionHandle(), row)
}

func (s *session) PostBillingUsageCredit(ctx context.Context, period billingstore.CreditPeriod, row billingstore.CreditTransaction, amount int64) (bool, error) {
	return billingrecords.PostBillingUsageCredit(ctx, s.transactionHandle(), period, row, amount)
}

func (s *session) BillingCreditTransactionBySource(ctx context.Context, mode, source string) (billingstore.CreditTransaction, error) {
	return billingrecords.BillingCreditTransactionBySource(ctx, s.transactionHandle(), mode, source)
}

func (s *session) BillingCreditUsage(ctx context.Context, mode string, start, end time.Time) (int64, error) {
	return billingrecords.BillingCreditUsage(ctx, s.transactionHandle(), mode, start, end)
}

func (s *session) BillingCreditTransactions(ctx context.Context, mode string, after int64, limit int) ([]billingstore.CreditTransaction, error) {
	return billingrecords.BillingCreditTransactions(ctx, s.transactionHandle(), mode, after, limit)
}

func (s *session) BillingRecentCreditTransactions(ctx context.Context, mode string, limit int) ([]billingstore.CreditTransaction, error) {
	return billingrecords.BillingRecentCreditTransactions(ctx, s.transactionHandle(), mode, limit)
}

func (s *session) BillingCreditHistory(ctx context.Context, mode string, snapshot, from, to, beforeAt, beforeID int64, limit int) (int64, int64, []billingstore.CreditHistoryEntry, error) {
	return billingrecords.BillingCreditHistory(ctx, s.transactionHandle(), mode, snapshot, from, to, beforeAt, beforeID, limit)
}

func (s *session) BillingCreditPeriod(ctx context.Context, mode string, start, end time.Time) (billingstore.CreditPeriod, error) {
	return billingrecords.BillingCreditPeriod(ctx, s.transactionHandle(), mode, start, end)
}

func (s *session) SpendBillingIncludedCredit(ctx context.Context, row billingstore.CreditPeriod, amount int64) (int64, error) {
	return billingrecords.SpendBillingIncludedCredit(ctx, s.transactionHandle(), row, amount)
}

func (s *session) BillingCreditExport(ctx context.Context, mode string, snapshot, from, to int64, beforeAt time.Time, beforeID int64, limit int) (int64, []billingstore.CreditExportEntry, error) {
	return billingrecords.BillingCreditExport(ctx, s.transactionHandle(), mode, snapshot, from, to, beforeAt, beforeID, limit)
}

func (s *session) BillingPlan(ctx context.Context, ref billingstore.PlanReference) (billingstore.Plan, error) {
	return billingrecords.BillingPlan(ctx, s.transactionHandle(), ref)
}

func (s *session) BillingPlans(ctx context.Context, after billingstore.PlanReference, limit int) ([]billingstore.Plan, error) {
	return billingrecords.BillingPlans(ctx, s.transactionHandle(), after, limit)
}

func (s *session) CreateBillingPlan(ctx context.Context, plan billingstore.Plan) error {
	return billingrecords.CreateBillingPlan(ctx, s.transactionHandle(), plan)
}

func (s *session) ReplaceBillingPlan(ctx context.Context, plan billingstore.Plan) error {
	return billingrecords.ReplaceBillingPlan(ctx, s.transactionHandle(), plan)
}

func (s *session) SetBillingPlanRuntime(ctx context.Context, ref billingstore.PlanReference, runtimeID string) error {
	return billingrecords.SetBillingPlanRuntime(ctx, s.transactionHandle(), ref, runtimeID)
}

func (s *session) BillingOrganization() tracker.OrganizationID {
	return s.organization
}

func (s *session) BillingAssignment(ctx context.Context) (billingstore.Assignment, error) {
	return billingrecords.BillingAssignment(ctx, s.transactionHandle())
}

func (s *session) SetBillingAssignment(ctx context.Context, row billingstore.Assignment, expected int64) error {
	return billingrecords.SetBillingAssignment(ctx, s.transactionHandle(), row, expected)
}

func (s *session) BillingGrants(ctx context.Context, after string, limit int) ([]billingstore.Grant, error) {
	return billingrecords.BillingGrants(ctx, s.transactionHandle(), after, limit)
}

func (s *session) BillingGrant(ctx context.Context, id string) (billingstore.Grant, error) {
	return billingrecords.BillingGrant(ctx, s.transactionHandle(), id)
}

func (s *session) BillingEffectiveGrants(ctx context.Context, now time.Time) ([]billingstore.Grant, error) {
	return billingrecords.BillingEffectiveGrants(ctx, s.transactionHandle(), now)
}

func (s *session) BillingFeatureEnabled(ctx context.Context, feature string, now time.Time, capacityPlanRefs []string) (bool, error) {
	return billingrecords.BillingFeatureEnabled(ctx, s.transactionHandle(), feature, now, capacityPlanRefs)
}

func (s *session) CreateBillingGrant(ctx context.Context, row billingstore.Grant) error {
	return billingrecords.CreateBillingGrant(ctx, s.transactionHandle(), row)
}

func (s *session) RevokeBillingGrant(ctx context.Context, id string, at time.Time) error {
	return billingrecords.RevokeBillingGrant(ctx, s.transactionHandle(), id, at)
}

func (s *session) MissingConfiguredBillingPlan(ctx context.Context, configured []billingstore.PlanReference, now time.Time) (billingstore.PlanReference, error) {
	return billingrecords.MissingConfiguredBillingPlan(ctx, s.transactionHandle(), configured, now)
}

func (s *session) BillingPopulation(ctx context.Context, metric string, now time.Time, connected time.Duration) (int64, bool, error) {
	return billingrecords.BillingPopulation(ctx, s.transactionHandle(), metric, now, connected)
}

func (s *session) BillingIssuePopulation(ctx context.Context) (int64, int64, bool, error) {
	return billingrecords.BillingIssuePopulation(ctx, s.transactionHandle())
}

func (s *session) BillingCreditPurchase(ctx context.Context, key string) (billingstore.CreditPurchase, error) {
	return billingrecords.BillingCreditPurchase(ctx, s.transactionHandle(), key)
}

func (s *session) BillingCreditEarlierReversedMicros(ctx context.Context, mode string, purchaseSeq int64) (int64, error) {
	return billingrecords.BillingCreditEarlierReversedMicros(ctx, s.transactionHandle(), mode, purchaseSeq)
}

func (s *session) BillingPendingCreditPurchase(ctx context.Context, mode string, automatic bool) (billingstore.CreditPurchase, error) {
	return billingrecords.BillingPendingCreditPurchase(ctx, s.transactionHandle(), mode, automatic)
}

func (s *session) CreateBillingCreditPurchase(ctx context.Context, row billingstore.CreditPurchase) error {
	return billingrecords.CreateBillingCreditPurchase(ctx, s.transactionHandle(), row)
}

func (s *session) SetBillingCreditPurchaseSession(ctx context.Context, key string, session billing.Session) (billing.Session, error) {
	return billingrecords.SetBillingCreditPurchaseSession(ctx, s.transactionHandle(), key, session)
}

func (s *session) MarkBillingCreditPurchasePaid(ctx context.Context, key, paymentID string, purchaseSeq, balanceAfterMicros, debitedAtCreditMicros, reversedAtCreditMicros int64) error {
	return billingrecords.MarkBillingCreditPurchasePaid(ctx, s.transactionHandle(), key, paymentID, purchaseSeq, balanceAfterMicros, debitedAtCreditMicros, reversedAtCreditMicros)
}

func (s *session) AddBillingCreditPurchaseReversed(ctx context.Context, key string, reversedMicros int64) error {
	return billingrecords.AddBillingCreditPurchaseReversed(ctx, s.transactionHandle(), key, reversedMicros)
}

func (s *session) MarkBillingCreditPurchaseFailed(ctx context.Context, key string) (bool, error) {
	return billingrecords.MarkBillingCreditPurchaseFailed(ctx, s.transactionHandle(), key)
}

func (s *session) BillingUsage(ctx context.Context, start time.Time, metric string) (int64, error) {
	return billingrecords.BillingUsage(ctx, s.transactionHandle(), start, metric)
}

func (s *session) BillingUsages(ctx context.Context, start time.Time, limit int) ([]billingstore.Usage, error) {
	return billingrecords.BillingUsages(ctx, s.transactionHandle(), start, limit)
}

func (s *session) AddBillingUsage(ctx context.Context, row billingstore.Usage) error {
	return billingrecords.AddBillingUsage(ctx, s.transactionHandle(), row)
}

func (s *session) BillingPrice(ctx context.Context, priceID string) (billingstore.Price, error) {
	return billingrecords.BillingPrice(ctx, s.transactionHandle(), priceID)
}

func (s *session) CreateBillingPrice(ctx context.Context, row billingstore.Price) error {
	return billingrecords.CreateBillingPrice(ctx, s.transactionHandle(), row)
}

func (s *session) CreditPack(ctx context.Context, priceID, mode string) (billingstore.CreditPack, error) {
	return billingrecords.CreditPack(ctx, s.transactionHandle(), priceID, mode)
}

func (s *session) CreateCreditPack(ctx context.Context, row billingstore.CreditPack) error {
	return billingrecords.CreateCreditPack(ctx, s.transactionHandle(), row)
}

func (s *session) BillingCustomerIntent(ctx context.Context) (billingstore.CustomerIntent, error) {
	return billingrecords.BillingCustomerIntent(ctx, s.transactionHandle())
}

func (s *session) CreateBillingCustomerIntent(ctx context.Context, row billingstore.CustomerIntent) error {
	return billingrecords.CreateBillingCustomerIntent(ctx, s.transactionHandle(), row)
}

func (s *session) SetBillingCustomerIntent(ctx context.Context, row billingstore.CustomerIntent) error {
	return billingrecords.SetBillingCustomerIntent(ctx, s.transactionHandle(), row)
}

func (s *session) DeleteBillingCustomerIntent(ctx context.Context, mode string) error {
	return billingrecords.DeleteBillingCustomerIntent(ctx, s.transactionHandle(), mode)
}

func (s *session) BillingEvents(ctx context.Context, after, through int64, limit int) ([]billingstore.Event, error) {
	return billingrecords.BillingEvents(ctx, s.transactionHandle(), after, through, limit)
}

func (s *session) PendingBillingEvents(ctx context.Context, limit int) ([]billingstore.Event, error) {
	return billingrecords.PendingBillingEvents(ctx, s.transactionHandle(), limit)
}

func (s *session) UnprocessedBillingEvents(ctx context.Context, limit int) ([]billingstore.Event, error) {
	return billingrecords.UnprocessedBillingEvents(ctx, s.transactionHandle(), limit)
}

func (s *session) BillingEvent(ctx context.Context, eventID string) (billingstore.Event, error) {
	return billingrecords.BillingEvent(ctx, s.transactionHandle(), eventID)
}

func (s *session) CreateBillingEvent(ctx context.Context, row billingstore.Event) (bool, error) {
	return billingrecords.CreateBillingEvent(ctx, s.transactionHandle(), row)
}

func (s *session) SetBillingEventProcessed(ctx context.Context, eventID string, at time.Time) error {
	return billingrecords.SetBillingEventProcessed(ctx, s.transactionHandle(), eventID, at)
}

func (s *session) SetBillingEventCreditProcessed(ctx context.Context, eventID string) error {
	return billingrecords.SetBillingEventCreditProcessed(ctx, s.transactionHandle(), eventID)
}

func (s *session) BillingPlanAudit(ctx context.Context, commandID string) (billingstore.PlanAudit, error) {
	return billingrecords.BillingPlanAudit(ctx, s.transactionHandle(), commandID)
}

func (s *session) BillingPlanAudits(ctx context.Context, after int64, limit int) ([]billingstore.PlanAudit, error) {
	return billingrecords.BillingPlanAudits(ctx, s.transactionHandle(), after, limit)
}

func (s *session) BillingPlanGrantAudits(ctx context.Context, after int64, limit int) ([]billingstore.PlanAudit, error) {
	return billingrecords.BillingPlanGrantAudits(ctx, s.transactionHandle(), after, limit)
}

func (s *session) CreateBillingPlanAudit(ctx context.Context, row billingstore.PlanAudit) (bool, error) {
	return billingrecords.CreateBillingPlanAudit(ctx, s.transactionHandle(), row)
}

func (s *session) CreateBillingAudit(ctx context.Context, row billingstore.Audit) error {
	return billingrecords.CreateBillingAudit(ctx, s.transactionHandle(), row)
}

func (s *session) BillingAudits(ctx context.Context, after int64, limit int) ([]billingstore.Audit, error) {
	return billingrecords.BillingAudits(ctx, s.transactionHandle(), after, limit)
}

func (s *session) CreateRetiredBillingAccount(ctx context.Context, row billingstore.RetiredAccount) error {
	return billingrecords.CreateRetiredBillingAccount(ctx, s.transactionHandle(), row)
}

func (s *session) ApplyBillingUsage(ctx context.Context, receipt billingstore.UsageReceipt, limit int64) (billingstore.UsageResult, error) {
	return billingrecords.ApplyBillingUsage(ctx, s.transactionHandle(), receipt, limit)
}

func (s *session) ChargeBillingUsageWindow(ctx context.Context, usage billingstore.Usage, limit int64) (billingstore.UsageResult, error) {
	return billingrecords.ChargeBillingUsageWindow(ctx, s.transactionHandle(), usage, limit)
}

func (s *session) CollaborationBytes(ctx context.Context) (int64, error) {
	return billingrecords.CollaborationBytes(ctx, s.transactionHandle())
}

func (s *session) AdjustCollaborationBytes(ctx context.Context, delta, limit int64) (billingstore.UsageResult, error) {
	state := billingrecords.CollaborationState{Locked: s.collaborationLocked, Used: s.collaborationUsed}
	result, err := billingrecords.AdjustCollaborationBytes(ctx, s.transactionHandle(), &state, delta, limit)
	s.collaborationLocked, s.collaborationUsed = state.Locked, state.Used
	return result, err
}

func (s *session) PruneRequestBillingUsage(ctx context.Context, cutoff time.Time, limit int) error {
	return billingrecords.PruneRequestBillingUsage(ctx, s.transactionHandle(), cutoff, limit)
}

func (s *session) PruneRequestBillingUsageBudget(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	return billingrecords.PruneRequestBillingUsageBudget(ctx, s.transactionHandle(), cutoff, limit)
}

func (s *session) ActiveBudgetOverride(ctx context.Context, project tracker.ProjectID, at time.Time) (BudgetOverride, error) {
	return billingrecords.ActiveBudgetOverride(ctx, s.transactionHandle(), project, at)
}

func (s *session) ListActiveBudgetOverrides(ctx context.Context, at time.Time, after tracker.ProjectID, limit int) ([]BudgetOverride, error) {
	return billingrecords.ListActiveBudgetOverrides(ctx, s.transactionHandle(), at, after, limit)
}

func (s *session) SetBudgetOverride(ctx context.Context, override BudgetOverride, policy BudgetOverridePolicy) (BudgetOverride, error) {
	return billingrecords.SetBudgetOverride(ctx, s.transactionHandle(), override, policy, s.projectSettingsRevision)
}

func (s *session) ClearBudgetOverride(ctx context.Context, project tracker.ProjectID) error {
	return billingrecords.ClearBudgetOverride(ctx, s.transactionHandle(), project)
}

func (s *session) CompareAndSetBudgetOverride(ctx context.Context, value BudgetOverride, policy BudgetOverridePolicy, expected int64) (BudgetOverride, error) {
	return billingrecords.CompareAndSetBudgetOverride(ctx, s.transactionHandle(), value, policy, expected, s.projectSettingsRevision)
}
