package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerevents"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (r *Repository) ReadRunnerEventCommand(ctx context.Context, org tracker.OrganizationID, credentialID, runnerID string, command eventstore.RunCommand, read func(context.Context, tenantstore.Reader) error) error {
	return r.runnerEventCommand(ctx, org, credentialID, runnerID, command, true, read)
}

func (r *Repository) WriteRunnerEventCommand(ctx context.Context, org tracker.OrganizationID, credentialID, runnerID string, command eventstore.RunCommand, write func(context.Context, tenantstore.Writer) error) error {
	return r.runnerEventCommand(ctx, org, credentialID, runnerID, command, false, func(ctx context.Context, reader tenantstore.Reader) error {
		f, ok := reader.(*runnerevents.Session)
		if !ok {
			return corestore.ErrInvalidPage
		}
		return write(ctx, f)
	})
}

func (r *Repository) runnerEventCommand(ctx context.Context, org tracker.OrganizationID, credentialID, runnerID string, command eventstore.RunCommand, readOnly bool, use func(context.Context, tenantstore.Reader) error) (resultErr error) {
	if _, ok := ctx.Value(readRequestKey{}).(*readRequest); ok {
		return corestore.ErrTenantMismatch
	}
	release, err := r.acquire(ctx, org, corestore.Serving)
	if err != nil {
		return err
	}
	defer release()
	s := &session{organization: org, readOnly: readOnly, flushesBoardDeltas: !readOnly, leaseClock: r.leaseClock, credentials: map[string]accessstore.Credential{}, tokenGrants: map[projectAccessKey]accessstore.TokenGrant{}}
	f, facts := runnerevents.NewSession(runnerEventHost{session: s}, command)
	f.SetOwnsBoardDeltas(!readOnly)
	b := new(pgx.Batch)
	lock := ""
	if !readOnly {
		lock = " FOR UPDATE"
	}
	var identity runnerstore.Identity
	b.Queue(runnerfleet.IdentitySelect+`token_id=$2`+lock, org, credentialID).QueryRow(func(row pgx.Row) error { var err error; identity, err = runnerfleet.ScanIdentity(ctx, row); return err })
	lock = s.accessLock()
	var credential accessstore.Credential
	b.Queue(`SELECT organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at,rotated_at,revoked_at,expires_at,last_used_at,hosted_user_id,hosted_membership_id,operator_key_scope,operator_project_access,key_kind FROM api_tokens WHERE organization_id=$1 AND id=$2`+lock, org, credentialID).QueryRow(func(row pgx.Row) error {
		err := row.Scan(&credential.OrganizationID, &credential.ID, &credential.Name, &credential.Hash, &credential.Fingerprint, &credential.Scope, &credential.NativeOnly, &credential.CreatedAt, &credential.UpdatedAt, &credential.RotatedAt, &credential.RevokedAt, &credential.ExpiresAt, &credential.LastUsedAt, &credential.UserID, &credential.MembershipID, &credential.KeyScope, &credential.ProjectAccess, &credential.Kind)
		if err == nil {
			s.credentials[credentialID] = credential
		}
		return err
	})
	b.Queue(`SELECT organization_id,token_id,project_id FROM token_grants WHERE organization_id=$1 AND token_id=$2 AND project_id=$3`+lock, org, credentialID, command.Project).QueryRow(func(row pgx.Row) error {
		var grant accessstore.TokenGrant
		err := row.Scan(&grant.OrganizationID, &grant.TokenID, &grant.ProjectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err == nil {
			s.tokenGrants[projectAccessKey{principal: credentialID, project: command.Project}] = grant
		}
		return err
	})
	b.QueuedQueries = append(b.QueuedQueries, facts.QueuedQueries...)
	started := time.Now()
	tx, results, err := r.runtime.pools.BeginBatch(ctx, pgtransport.Scope{Organization: org}, runnerevents.Options(readOnly), b)
	if err != nil {
		return mapError(ctx, err)
	}
	defer func() { resultErr = errors.Join(resultErr, mapError(ctx, tx.Rollback(ctx))) }()
	batchErr := results.Close()
	for _, q := range b.QueuedQueries {
		observeStatement(ctx, started, q.SQL)
	}
	if err := batchErr; err != nil {
		return mapError(ctx, err)
	}
	if identity.RunnerID != runnerID {
		return accessstore.ErrDenied
	}
	s.db = timedQueries{DBTX: tx}
	s.queries = pgquery.New(s.db)
	ctx = context.WithValue(ctx, runnerHeartbeatIdentityKey{}, runnerHeartbeatIdentity{session: s, identity: &identity})
	f.BindWorkItemAndAttempt()
	if err := use(ctx, f); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runnerWrote := false
	if !readOnly {
		if err := f.Flush(ctx); err != nil {
			return err
		}
		var flushErr error
		runnerWrote, flushErr = s.flushRunnerDeltas(ctx)
		if flushErr != nil {
			return flushErr
		}
	}
	err = tx.Commit(ctx)
	if err == nil && (f.BoardDelivery() || runnerWrote) {
		r.notifyBoardCommit()
	}
	return mapError(ctx, err)
}

func (r *Repository) ReadRunnerAuthority(ctx context.Context, input tenantauth.RequestIdentity, now func() time.Time) (tenantauth.Scope, int, error) {
	return runnerevents.ReadRunnerAuthority(ctx, r.runtime.pools, input, now)
}

func (s *session) WithRunnerEventFacts(ctx context.Context, command eventstore.RunCommand, use func(tenantstore.Writer) error) error {
	return runnerevents.WithFacts(ctx, runnerEventHost{session: s}, command, use)
}
