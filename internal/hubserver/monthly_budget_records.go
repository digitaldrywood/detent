package hubserver

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
)

func (s *Service) updateMonthlyBudgetRecord(c echo.Context, scope hubscope.NativeScope, request monthlyBudgetRequest) error {
	ctx := c.Request().Context()
	if strings.TrimSpace(request.IdempotencyKey) == "" || len(request.IdempotencyKey) > 128 {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required"))
	}
	if err := s.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return s.NativeAPIError(c, err)
	}
	hash, err := hubapi.CommandHash(request)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	operation := "PUT " + c.Request().URL.EscapedPath()
	content := eventstore.NewContent(s.RunDetailStore())
	readReceipt := func() (eventstore.Receipt, error) {
		var receipt eventstore.Receipt
		err := s.database.billingRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Writer) error {
			if err := r.LockAccessOrganization(ctx); err != nil {
				return err
			}
			if err := s.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
				return err
			}
			var err error
			receipt, err = r.Receipt(ctx, scope.Credential.ID, operation, request.IdempotencyKey)
			return err
		})
		return receipt, err
	}
	respond := func(receipt eventstore.Receipt) error {
		if receipt.ResponseExpired || receipt.ResponseReplayUntilNs <= s.config.Clock().UnixNano() {
			return s.NativeAPIError(c, receiptstore.ErrExpired)
		}
		if receipt.RequestHash != hash {
			return s.NativeAPIError(c, hubapi.NativeConflict(0))
		}
		raw, err := content.Receipt(ctx, receipt)
		if err != nil {
			return s.NativeAPIError(c, err)
		}
		return c.JSONBlob(http.StatusOK, raw)
	}
	if receipt, err := readReceipt(); err == nil {
		return respond(receipt)
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return s.NativeAPIError(c, err)
	}
	if err := request.Policy.Validate(); err != nil {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid(err.Error()))
	}
	if request.ExpectedRevision < 0 || request.ExpectedRevision == math.MaxInt64 {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Expected revision is invalid"))
	}
	policy := request.Policy
	policy.Mode = policy.EffectiveMode()
	raw, err := json.Marshal(monthlyBudgetSettings{Revision: request.ExpectedRevision + 1, Policy: policy})
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	now := s.config.Clock().UTC().Truncate(time.Microsecond)
	receipt, err := content.PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization, ActorID: scope.Credential.ID, Operation: operation, CommandKey: request.IdempotencyKey, RequestHash: hash, CreatedAt: now, ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano()}, raw)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	err = s.database.billingRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if previous, err := w.Receipt(ctx, scope.Credential.ID, operation, request.IdempotencyKey); err == nil {
			if previous.ResponseExpired || previous.ResponseReplayUntilNs <= s.config.Clock().UnixNano() {
				return receiptstore.ErrExpired
			}
			if previous.RequestHash != hash {
				return hubapi.NativeConflict(0)
			}
			receipt = previous
			return nil
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := hubapi.FromFeatureError(s.database.plansService().RequireFeatureRecord(ctx, w, "collaboration", now)); err != nil {
			return err
		}
		if scope.Project != "" {
			if _, err := w.Project(ctx, scope.Project); err != nil {
				return err
			}
		}
		current, err := w.BillingMonthlyPolicy(ctx, scope.Project)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if current.Revision != request.ExpectedRevision {
			return hubapi.NativeConflict(current.Revision)
		}
		if err := w.SetBillingMonthlyPolicy(ctx, billingstore.MonthlyPolicy{OrganizationID: scope.Organization, ProjectID: scope.Project, Revision: request.ExpectedRevision + 1, Policy: policy, Actor: scope.Credential.ID, UpdatedAt: now}, request.ExpectedRevision); err != nil {
			return err
		}
		if err := w.LockArchiveAccounting(ctx); err != nil {
			return err
		}
		before, err := w.ArchiveBytes(ctx)
		if err != nil {
			return err
		}
		if _, err := w.PutReceipt(ctx, receipt); err != nil {
			return err
		}
		after, err := w.ArchiveBytes(ctx)
		if err != nil {
			return err
		}
		limit, err := s.attachmentQuotaLimit(ctx, w)
		if err != nil {
			return err
		}
		usage, err := w.AdjustCollaborationBytes(ctx, after-before, limit)
		if err != nil {
			return err
		}
		if !usage.Allowed {
			return &hostedplans.LimitError{Resource: "collaboration_bytes", Allowance: limit, Consumption: usage.Used}
		}
		if s.database.plansService().Plans() == nil {
			return nil
		}
		entitlement, err := hubapi.FeatureResult(s.database.plansService().EntitlementRecord(ctx, w, now))
		if err != nil {
			return err
		}
		if limit, limited := entitlement.Allowances["api_mutations"]; limited {
			plans := s.database.plansService().Plans()
			window := time.Unix(now.Unix()/plans.WindowSeconds*plans.WindowSeconds, 0).UTC()
			usageID := artifact.Digest([]byte(scope.Credential.ID + "\x00" + operation + "\x00" + request.IdempotencyKey))
			usage, err := w.ApplyBillingUsage(ctx, billingstore.UsageReceipt{OrganizationID: scope.Organization, ID: "monthly-budget/" + usageID, WindowStart: window, Metric: "api_mutations", Amount: 1}, limit)
			if err != nil {
				return err
			}
			if !usage.Allowed {
				return &hostedplans.LimitError{Resource: "api_mutations", Allowance: limit, Consumption: usage.Used}
			}
		}
		return nil
	})
	if errors.Is(err, corestore.ErrRevisionConflict) || errors.Is(err, corestore.ErrUniqueViolation) {
		if committed, replayErr := readReceipt(); replayErr == nil {
			return respond(committed)
		} else if !errors.Is(replayErr, corestore.ErrNotFound) {
			return s.NativeAPIError(c, replayErr)
		}
		return s.NativeAPIError(c, hubapi.NativeConflict(0))
	}
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	s.notifications.notify(claimapi.DispatchNotificationKey(scope.Organization))
	s.stopMonthlyBudgetTurns(ctx, scope.Organization)
	s.stopMonthlyBudgetSpritePasses(ctx, scope.Organization)
	s.resumeMonthlyBudgetWork(ctx, scope)
	return respond(receipt)
}
