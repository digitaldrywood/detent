package projectops

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/detailbatch"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type PageMaintenanceDeps struct {
	Repository                tenantstore.Repository
	Clock                     func() time.Time
	Logger                    *slog.Logger
	ProjectWorkflowMarkdown   func(ctx context.Context, v projectstore.Settings) (string, error)
	ProjectRecordModel        func(ctx context.Context, settings projectstore.Settings, models ...policystore.OrganizationModels) (projectsettings.ModelSelection, error)
	DecodeTenantProjectPolicy func(ctx context.Context, org tracker.OrganizationID, project tracker.ProjectID, revision policystore.Revision) (policy.Approval, error)
	ApprovedReporterTemplates func(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, approval policy.Approval) (config.ReporterContracts, error)
}

type PageMaintenance struct {
	deps PageMaintenanceDeps
}

func NewPageMaintenance(deps PageMaintenanceDeps) *PageMaintenance {
	return &PageMaintenance{deps: deps}
}

func (m *PageMaintenance) Feature() hubmaintenance.Feature {
	type cursor struct {
		generation int64
		after      tracker.ProjectID
	}
	var mu sync.Mutex
	cursors := make(map[string]cursor)
	return hubmaintenance.Feature{Name: "project-pages", Bytes: hubmaintenance.ByteLimit, Step: func(ctx context.Context, tenant hubmaintenance.Tenant, _ hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
		if err := hubmaintenance.RequireTenant(ctx, tenant); err != nil {
			return hubmaintenance.Outcome{}, err
		}
		mu.Lock()
		current := cursors[tenant.Organization]
		mu.Unlock()
		if current.generation != tenant.Generation {
			current = cursor{generation: tenant.Generation}
		}
		next, worked, err := m.Maintain(ctx, tracker.OrganizationID(tenant.Organization), current.after)
		current.after = next
		mu.Lock()
		cursors[tenant.Organization] = current
		mu.Unlock()
		return hubmaintenance.Outcome{Progress: worked, Items: 1}, err
	}}
}

func (m *PageMaintenance) Maintain(ctx context.Context, org tracker.OrganizationID, after tracker.ProjectID) (tracker.ProjectID, bool, error) {
	if err := hubmaintenance.RequireAllowance(ctx, string(org), hubmaintenance.ByteLimit); err != nil {
		return after, false, err
	}
	var candidate projectstore.PageCandidate
	err := m.deps.Repository.ReadTenant(ctx, org, corestore.Background, func(r tenantstore.Reader) error {
		owner, ok := r.(projectstore.PageMaintainer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		candidate, err = owner.NextProjectPage(ctx, after)
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return after, false, err
	}
	next := candidate.ProjectID
	if candidate.Ready {
		return next, false, nil
	}
	ctx = detailbatch.Clear(ctx)
	ctx = context.WithValue(ctx, hubcontent.ChangeContentKey{}, nil)
	ctx = context.WithValue(ctx, hubcontent.RunDetailContextKey{}, nil)
	page := projectstore.Page{}
	page.Body, err = m.deps.ProjectWorkflowMarkdown(ctx, candidate.Record.Settings)
	if err != nil {
		return next, false, err
	}
	selection, err := m.deps.ProjectRecordModel(ctx, candidate.Record.Settings, candidate.Models)
	if err != nil {
		return next, false, err
	}
	page.Model = selection.Effective
	page.ReporterTemplates = config.DefaultReporterContracts()
	if candidate.Policy != nil {
		approval, err := m.deps.DecodeTenantProjectPolicy(ctx, org, candidate.ProjectID, *candidate.Policy)
		if err != nil {
			return next, false, err
		}
		page.ReporterTemplates, err = m.deps.ApprovedReporterTemplates(ctx, org, candidate.ProjectID, approval)
		if err != nil {
			return next, false, err
		}
	}
	published := false
	err = m.deps.Repository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
		owner, ok := w.(projectstore.PageMaintainer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		published, err = owner.PublishProjectPage(ctx, candidate, page)
		return err
	})
	if published && m.deps.Logger != nil {
		m.deps.Logger.LogAttrs(ctx, slog.LevelDebug, "project settings page", slog.String("organization_id", string(org)), slog.Int64("generation", candidate.Record.Settings.Revision), slog.Duration("projection_lag", m.deps.Clock().Sub(candidate.SourceAt)))
	}
	return next, published, err
}
