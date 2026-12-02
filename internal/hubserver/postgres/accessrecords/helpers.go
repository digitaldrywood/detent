package accessrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type AuthorizeHost interface {
	AccessCredential(ctx context.Context, id string) (accessstore.Credential, error)
	AccessMember(ctx context.Context, userID string) (accessstore.Member, error)
	AccessSession(ctx context.Context, tokenHash string) (accessstore.Session, error)
	AccessProjectGrant(ctx context.Context, userID string, projectID tracker.ProjectID, role string) (accessstore.ProjectGrant, error)
	AccessTokenGrant(ctx context.Context, tokenID string, projectID tracker.ProjectID, role string) (accessstore.TokenGrant, error)
	RunnerCredentialProjectAuthorized(ctx context.Context, credentialID string, projectID tracker.ProjectID, now time.Time) (bool, error)
}

type ImportSessionHost interface {
	AccessMember(ctx context.Context, userID string) (accessstore.Member, error)
	ProjectExists(ctx context.Context, id tracker.ProjectID) error
	BindNeutralImportSource(ctx context.Context, arg pgquery.BindNeutralImportSourceParams) error
	PutReceipt(ctx context.Context, receipt eventstore.Receipt) error
}

type ImportHost interface {
	Transaction(ctx context.Context, organization tracker.OrganizationID, readOnly bool, fn func(pgcore.Transaction, ImportSessionHost) error) error
	PinCoreImportSource(ctx context.Context, organization tracker.OrganizationID, checksum string, objects attachment.DetailStore) error
}

type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func recordTime(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return value.UTC().Truncate(time.Microsecond)
}

func accessLock(readOnly bool) string {
	if readOnly {
		return ""
	}
	return " FOR SHARE"
}

func accessLockOf(readOnly bool, table string) string {
	if readOnly {
		return ""
	}
	return " FOR SHARE OF " + table
}

func accessLookupError(ctx context.Context, step string, err error) error {
	if err == nil {
		return nil
	}
	return &accessstore.LookupError{Step: step, Cause: pgcore.MapError(ctx, err)}
}

func accessAuthorizationError(err error) error {
	if errors.Is(err, tenantauth.ErrUnavailable) {
		return err
	}
	if errors.Is(err, corestore.ErrNotFound) {
		return accessstore.ErrDenied
	}
	return errors.Join(tenantauth.ErrUnavailable, err)
}

func LockHostedOrganization(ctx context.Context, tx pgcore.Transaction) error {
	var organization string
	err := tx.DB.QueryRow(ctx, `SELECT organization_id FROM organizations WHERE organization_id=$1 FOR NO KEY UPDATE`, tx.Organization).Scan(&organization)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return pgcore.MapError(ctx, err)
}
