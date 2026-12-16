package platformstore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
)

func (r *Repository) CreateLogin(ctx context.Context, item LoginTransaction) error {
	support := item.SupportActor != "" && item.SupportSession != "" && auth.ValidSupportReason(item.SupportReason) && item.State == "" && item.Verifier == ""
	if item.Hash == "" || item.ID == "" || (!support && (item.State == "" || item.Verifier == "")) || !item.ExpiresAt.After(r.now()) {
		return ErrInvalid
	}
	verifier, err := r.secrets.seal("login-verifier", item.Hash, item.Verifier)
	if err != nil {
		return err
	}
	invitation, err := r.secrets.seal("login-invitation", item.Hash, item.InvitationToken)
	if err != nil {
		return err
	}
	return r.transaction(ctx, corestore.Serving, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO platform.transactions(token_hash,transaction_id,state,verifier,organization_id,return_path,invitation_token,invitation_organization,support_actor,support_session,support_reason,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, item.Hash, item.ID, item.State, verifier, item.OrganizationID, item.ReturnPath, invitation, item.InvitationOrganization, item.SupportActor, item.SupportSession, item.SupportReason, item.ExpiresAt)
		return err
	})
}

func (r *Repository) ConsumeLogin(ctx context.Context, hash, id string) (LoginTransaction, error) {
	var item LoginTransaction
	err := r.transaction(ctx, corestore.Serving, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `WITH candidate AS (
 SELECT * FROM platform.transactions WHERE token_hash=$1 AND transaction_id=$2 AND consumed_at IS NULL AND expires_at>$3 FOR UPDATE
 ) UPDATE platform.transactions t SET consumed_at=$3,verifier='',invitation_token='' FROM candidate c WHERE t.token_hash=c.token_hash
 RETURNING c.token_hash,c.transaction_id,c.state,c.verifier,c.organization_id,c.return_path,c.invitation_token,c.invitation_organization,c.support_actor,c.support_session,c.support_reason,c.expires_at`, hash, id, r.now()).Scan(&item.Hash, &item.ID, &item.State, &item.Verifier, &item.OrganizationID, &item.ReturnPath, &item.InvitationToken, &item.InvitationOrganization, &item.SupportActor, &item.SupportSession, &item.SupportReason, &item.ExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoSession
		}
		if err != nil {
			return err
		}
		item.Verifier, err = r.secrets.open("login-verifier", hash, item.Verifier)
		if err != nil {
			return err
		}
		item.InvitationToken, err = r.secrets.open("login-invitation", hash, item.InvitationToken)
		return err
	})
	if err != nil {
		return LoginTransaction{}, err
	}
	return item, nil
}

func (r *Repository) DeleteExpiredLogins(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, ErrInvalid
	}
	now := r.now()
	if cutoff.IsZero() || cutoff.After(now) {
		cutoff = now
	}
	var deleted int64
	err := r.transaction(ctx, corestore.Background, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `WITH expired AS (
			SELECT token_hash, expires_at AS eligible_at
			FROM platform.transactions
			WHERE expires_at <= $1
			ORDER BY expires_at, token_hash
			LIMIT $2
		), consumed AS (
			SELECT token_hash, consumed_at AS eligible_at
			FROM platform.transactions
			WHERE consumed_at IS NOT NULL AND consumed_at <= $1
			ORDER BY consumed_at, token_hash
			LIMIT $2
		), candidates AS MATERIALIZED (
			SELECT token_hash FROM (
				SELECT token_hash, MIN(eligible_at) AS eligible_at
				FROM (
					SELECT token_hash, eligible_at FROM expired
					UNION ALL
					SELECT token_hash, eligible_at FROM consumed
				) AS combined
				GROUP BY token_hash
			) AS deduped
			ORDER BY eligible_at, token_hash
			LIMIT $2
		), locked AS (
			SELECT txn.token_hash
			FROM candidates
			JOIN platform.transactions AS txn USING (token_hash)
			WHERE txn.expires_at <= $1 OR txn.consumed_at <= $1
			FOR UPDATE OF txn SKIP LOCKED
		)
		DELETE FROM platform.transactions
		USING locked
		WHERE platform.transactions.token_hash = locked.token_hash`, cutoff, limit)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected()
		return nil
	})
	return deleted, err
}
