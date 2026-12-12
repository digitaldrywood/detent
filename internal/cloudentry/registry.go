package cloudentry

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
)

var (
	ErrOrganizationConflict = errors.New("organization conflicts with an existing registry record")
	ErrOrganizationNotFound = errors.New("organization is not registered")
)

type Organization = tenant.Organization

func ValidOrganizationID(id string) bool {
	if !strings.HasPrefix(id, "org_") || len(id) > 64 {
		return false
	}
	return safeID(id)
}

func safeID(value string) bool {
	return value != "" && len(value) <= 128 && strings.IndexFunc(value, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-'
	}) == -1
}

func ValidEndpoint(endpoint string) bool {
	path, ok := strings.CutPrefix(endpoint, "unix:")
	return ok && filepath.IsAbs(path) && filepath.Clean(path) == path
}

type Registry struct {
	store *store
	now   func() time.Time
}

func (r *Registry) Close() error {
	return r.store.Close()
}

func (r *Registry) Register(ctx context.Context, organization Organization) (bool, error) {
	return r.postgresRegister(ctx, organization)
}

const organizationSelect = "SELECT slug,id,provider_id,name,state,endpoint,generation,managed,creator_subject,creator_email,step,attempts,next_attempt_at,error_code,error_detail,checkout_price,updated_at FROM platform.organizations"

type rowScanner interface {
	Scan(...any) error
}

func scanOrganization(row rowScanner) (Organization, error) {
	var organization Organization
	var updated string
	if err := row.Scan(&organization.Slug, &organization.ID, &organization.ProviderID, &organization.Name, &organization.State, &organization.Endpoint, &organization.Generation, &organization.Managed,
		&organization.CreatorSubject, &organization.CreatorEmail, &organization.Step, &organization.Attempts, entryOptionalTime{&organization.NextAttemptAt}, &organization.ErrorCode, &organization.ErrorDetail, &organization.CheckoutPrice, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Organization{}, ErrOrganizationNotFound
		}
		return Organization{}, err
	}
	var err error
	organization.UpdatedAt, err = parseTime(updated)
	return organization, err
}

func (r *Registry) Organization(ctx context.Context, id string) (Organization, error) {
	if !ValidOrganizationID(id) {
		return Organization{}, ErrOrganizationNotFound
	}
	return scanOrganization(r.store.db.QueryRowContext(ctx, organizationSelect+" WHERE id = $1", id))
}

func (r *Registry) ByProvider(ctx context.Context, providerID string) (Organization, error) {
	if !safeID(providerID) {
		return Organization{}, ErrOrganizationNotFound
	}
	return scanOrganization(r.store.db.QueryRowContext(ctx, organizationSelect+" WHERE provider_id = $1", providerID))
}

func (r *Registry) List(ctx context.Context) (_ []Organization, resultErr error) {
	rows, err := r.store.db.QueryContext(ctx, organizationSelect+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	var result []Organization
	for rows.Next() {
		organization, err := scanOrganization(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, organization)
	}
	return result, rows.Err()
}

func (r *Registry) ReadyPage(ctx context.Context, after string, limit int) (_ []hubmaintenance.Tenant, resultErr error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.store.db.QueryContext(ctx, "SELECT id, generation FROM platform.organizations WHERE state = 'ready' AND id > $1 ORDER BY id LIMIT $2", after, limit)
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	result := make([]hubmaintenance.Tenant, 0, min(limit, hubmaintenance.TenantLimit))
	for rows.Next() {
		var tenant hubmaintenance.Tenant
		if err := rows.Scan(&tenant.Organization, &tenant.Generation); err != nil {
			return nil, err
		}
		result = append(result, tenant)
	}
	return result, rows.Err()
}

func (r *Registry) ReadyOrganizationsPage(ctx context.Context, after string, limit int) (_ []Organization, resultErr error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.store.db.QueryContext(ctx, organizationSelect+" WHERE state = 'ready' AND id > $1 ORDER BY id LIMIT $2", after, limit)
	if err != nil {
		return nil, err
	}
	defer closeEntryRows(rows, &resultErr)
	var result []Organization
	for rows.Next() {
		organization, err := scanOrganization(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, organization)
	}
	return result, rows.Err()
}

func (r *Registry) HealthAggregate(ctx context.Context) (readyCount, pendingCount int, err error) {
	err = r.store.db.QueryRowContext(ctx, `SELECT
  count(*) FILTER (WHERE state = 'ready'),
  count(*) FILTER (WHERE state NOT IN ('ready', 'failed', 'disabled', 'deleting', 'deleted'))
FROM platform.organizations`).Scan(&readyCount, &pendingCount)
	return readyCount, pendingCount, err
}
