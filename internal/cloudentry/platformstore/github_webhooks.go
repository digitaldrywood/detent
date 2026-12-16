package platformstore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

const DefaultGitHubWebhookDeferredRetention = 24 * time.Hour

type GitHubWebhookUnresolvedOrg struct {
	OrganizationID string
	SinceSeq       int64
	EventSeq       int64
}

type GitHubWebhookUnresolvedEnsure struct {
	OrganizationID string
	HasSinceSeq    bool
	SinceSeq       int64
}

type GitHubWebhookDeferredDelivery struct {
	Seq              int64
	DeliveryID       string
	Repository       string
	Path             string
	PayloadObjectKey string
	PayloadSHA256    string
	PayloadBytes     int64
	ReceivedAt       time.Time
}

type GitHubWebhookPruneCursor struct {
	AfterDeliverySeq int64
	AfterOrgID       string
}

type GitHubWebhookPruneResult struct {
	DeletedObjectKeys []string
	NextCursor        GitHubWebhookPruneCursor
	HasMore           bool
}

func (r *Repository) ListGitHubWebhookUnresolvedOrgs(ctx context.Context) ([]GitHubWebhookUnresolvedOrg, error) {
	var items []GitHubWebhookUnresolvedOrg
	err := r.read(ctx, corestore.Background, func(tx pgquery.DBTX) error {
		rows, err := tx.Query(ctx, `
SELECT u.organization_id, u.since_seq, u.event_seq
FROM platform.github_webhook_unresolved_orgs u
JOIN platform.organizations o ON o.id = u.organization_id
WHERE o.state = 'ready'
ORDER BY u.since_seq, u.organization_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item GitHubWebhookUnresolvedOrg
			if err := rows.Scan(&item.OrganizationID, &item.SinceSeq, &item.EventSeq); err != nil {
				return err
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	return items, err
}

func (r *Repository) GetGitHubWebhookUnresolvedOrg(ctx context.Context, orgID string) (GitHubWebhookUnresolvedOrg, bool, error) {
	if strings.TrimSpace(orgID) == "" {
		return GitHubWebhookUnresolvedOrg{}, false, ErrInvalid
	}
	var item GitHubWebhookUnresolvedOrg
	var found bool
	err := r.read(ctx, corestore.Background, func(tx pgquery.DBTX) error {
		err := tx.QueryRow(ctx, `SELECT organization_id, since_seq, event_seq FROM platform.github_webhook_unresolved_orgs WHERE organization_id=$1`, orgID).Scan(&item.OrganizationID, &item.SinceSeq, &item.EventSeq)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return item, found, err
}

func (r *Repository) MarkGitHubWebhookOrgUnresolved(ctx context.Context, orgID string, sinceSeq int64) (GitHubWebhookUnresolvedOrg, error) {
	if strings.TrimSpace(orgID) == "" || sinceSeq < 0 {
		return GitHubWebhookUnresolvedOrg{}, ErrInvalid
	}
	var item GitHubWebhookUnresolvedOrg
	err := r.transaction(ctx, corestore.Background, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
INSERT INTO platform.github_webhook_unresolved_orgs(organization_id, since_seq, event_seq, updated_at)
VALUES(
	$1,
	$2,
	nextval('platform.github_webhook_event_seq'),
	$3
)
ON CONFLICT(organization_id) DO UPDATE
SET since_seq = LEAST(platform.github_webhook_unresolved_orgs.since_seq, excluded.since_seq),
	event_seq = nextval('platform.github_webhook_event_seq'),
	updated_at = excluded.updated_at
RETURNING organization_id, since_seq, event_seq`, orgID, sinceSeq, r.now().UTC()).Scan(&item.OrganizationID, &item.SinceSeq, &item.EventSeq)
	})
	return item, err
}

func (r *Repository) DeleteGitHubWebhookUnresolvedOrg(ctx context.Context, orgID string) error {
	if strings.TrimSpace(orgID) == "" {
		return ErrInvalid
	}
	return r.transaction(ctx, corestore.Background, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM platform.github_webhook_unresolved_orgs WHERE organization_id = $1`, orgID)
		return err
	})
}

func (r *Repository) MaxGitHubWebhookDeferredSeq(ctx context.Context) (int64, error) {
	var maxSeq int64
	err := r.read(ctx, corestore.Background, func(tx pgquery.DBTX) error {
		return tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM platform.github_webhook_deferred_deliveries`).Scan(&maxSeq)
	})
	return maxSeq, err
}

func (r *Repository) RecordGitHubWebhookDeferredDelivery(ctx context.Context, delivery GitHubWebhookDeferredDelivery, deliveredOrgIDs []string, ensureUnresolved []GitHubWebhookUnresolvedEnsure) (int64, error) {
	if strings.TrimSpace(delivery.DeliveryID) == "" ||
		strings.TrimSpace(delivery.Path) == "" ||
		strings.TrimSpace(delivery.PayloadObjectKey) == "" ||
		strings.TrimSpace(delivery.PayloadSHA256) == "" ||
		delivery.PayloadBytes < 0 {
		return 0, ErrInvalid
	}
	receivedAt := delivery.ReceivedAt
	if receivedAt.IsZero() {
		receivedAt = r.now()
	}
	ensured := make([]GitHubWebhookUnresolvedEnsure, 0, len(ensureUnresolved))
	for _, item := range ensureUnresolved {
		item.OrganizationID = strings.TrimSpace(item.OrganizationID)
		if item.OrganizationID == "" {
			continue
		}
		if item.HasSinceSeq && item.SinceSeq < 0 {
			return 0, ErrInvalid
		}
		ensured = append(ensured, item)
	}
	slices.SortFunc(ensured, func(a, b GitHubWebhookUnresolvedEnsure) int {
		if a.OrganizationID != b.OrganizationID {
			return strings.Compare(a.OrganizationID, b.OrganizationID)
		}
		if a.HasSinceSeq != b.HasSinceSeq {
			if a.HasSinceSeq {
				return -1
			}
			return 1
		}
		if a.SinceSeq < b.SinceSeq {
			return -1
		}
		if a.SinceSeq > b.SinceSeq {
			return 1
		}
		return 0
	})
	var seq int64
	err := r.transaction(ctx, corestore.Serving, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
INSERT INTO platform.github_webhook_deferred_deliveries(delivery_id, repository, path, payload_object_key, payload_sha256, payload_bytes, received_at)
VALUES($1, $2, $3, $4, $5, $6, $7)
RETURNING seq`,
			delivery.DeliveryID,
			strings.ToLower(strings.TrimSpace(delivery.Repository)),
			delivery.Path,
			delivery.PayloadObjectKey,
			delivery.PayloadSHA256,
			delivery.PayloadBytes,
			receivedAt.UTC(),
		).Scan(&seq); err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(deliveredOrgIDs))
		for _, orgID := range deliveredOrgIDs {
			orgID = strings.TrimSpace(orgID)
			if orgID == "" {
				continue
			}
			if _, ok := seen[orgID]; ok {
				continue
			}
			seen[orgID] = struct{}{}
			if _, err := tx.Exec(ctx, `INSERT INTO platform.github_webhook_deferred_delivered(delivery_seq, organization_id) VALUES($1, $2) ON CONFLICT DO NOTHING`, seq, orgID); err != nil {
				return err
			}
		}
		seenEnsured := make(map[string]struct{}, len(ensured))
		updatedAt := r.now().UTC()
		for _, item := range ensured {
			if _, ok := seenEnsured[item.OrganizationID]; ok {
				continue
			}
			seenEnsured[item.OrganizationID] = struct{}{}
			sinceSeq := seq - 1
			if item.HasSinceSeq && item.SinceSeq < sinceSeq {
				sinceSeq = item.SinceSeq
			}
			if _, err := tx.Exec(ctx, `
INSERT INTO platform.github_webhook_unresolved_orgs(organization_id, since_seq, event_seq, updated_at)
VALUES(
	$1,
	$2,
	nextval('platform.github_webhook_event_seq'),
	$3
)
ON CONFLICT(organization_id) DO UPDATE
SET since_seq = LEAST(platform.github_webhook_unresolved_orgs.since_seq, excluded.since_seq),
	event_seq = nextval('platform.github_webhook_event_seq'),
	updated_at = excluded.updated_at`, item.OrganizationID, sinceSeq, updatedAt); err != nil {
				return err
			}
		}
		return nil
	})
	return seq, err
}

func (r *Repository) GetGitHubWebhookDeferredDeliverySeqByObjectKey(ctx context.Context, objectKey string) (int64, bool, error) {
	if strings.TrimSpace(objectKey) == "" {
		return 0, false, ErrInvalid
	}
	var seq int64
	var found bool
	err := r.read(ctx, corestore.Background, func(tx pgquery.DBTX) error {
		err := tx.QueryRow(ctx, `SELECT seq FROM platform.github_webhook_deferred_deliveries WHERE payload_object_key = $1`, objectKey).Scan(&seq)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return seq, found, err
}

func (r *Repository) ListGitHubWebhookDeferredDeliveriesForOrg(ctx context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]GitHubWebhookDeferredDelivery, error) {
	if strings.TrimSpace(orgID) == "" || limit <= 0 {
		return nil, ErrInvalid
	}
	normalized := make([]string, 0, len(repositories))
	for _, repo := range repositories {
		if value := strings.ToLower(strings.TrimSpace(repo)); value != "" {
			normalized = append(normalized, value)
		}
	}
	if len(normalized) == 0 || throughSeq <= afterSeq {
		return nil, nil
	}
	slices.Sort(normalized)
	normalized = slices.Compact(normalized)
	var items []GitHubWebhookDeferredDelivery
	err := r.read(ctx, corestore.Background, func(tx pgquery.DBTX) error {
		rows, err := tx.Query(ctx, `
SELECT d.seq, d.delivery_id, d.repository, d.path, d.payload_object_key, d.payload_sha256, d.payload_bytes, d.received_at
FROM platform.github_webhook_deferred_deliveries d
WHERE d.seq > $1
  AND d.seq <= $2
  AND d.repository = ANY($3::text[])
  AND NOT EXISTS (
      SELECT 1
      FROM platform.github_webhook_deferred_delivered dd
      WHERE dd.delivery_seq = d.seq
        AND dd.organization_id = $4
  )
ORDER BY d.seq
LIMIT $5`, afterSeq, throughSeq, normalized, orgID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item GitHubWebhookDeferredDelivery
			if err := rows.Scan(&item.Seq, &item.DeliveryID, &item.Repository, &item.Path, &item.PayloadObjectKey, &item.PayloadSHA256, &item.PayloadBytes, &item.ReceivedAt); err != nil {
				return err
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	return items, err
}

func (r *Repository) MarkGitHubWebhookDeferredDelivered(ctx context.Context, deliverySeq int64, orgID string) error {
	if deliverySeq <= 0 || strings.TrimSpace(orgID) == "" {
		return ErrInvalid
	}
	return r.transaction(ctx, corestore.Background, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
INSERT INTO platform.github_webhook_deferred_delivered(delivery_seq, organization_id)
SELECT d.seq, $2
FROM platform.github_webhook_deferred_deliveries d
WHERE d.seq = $1
ON CONFLICT DO NOTHING`, deliverySeq, orgID)
		return err
	})
}

func (r *Repository) CompleteGitHubWebhookUnresolvedOrg(ctx context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error) {
	if strings.TrimSpace(orgID) == "" {
		return false, ErrInvalid
	}
	var resolved bool
	err := r.transaction(ctx, corestore.Background, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
DELETE FROM platform.github_webhook_unresolved_orgs
WHERE organization_id = $1 AND event_seq <= $2`, orgID, expectedEventSeq)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			resolved = true
			return nil
		}
		if advanceSinceSeq > 0 {
			if _, err := tx.Exec(ctx, `
UPDATE platform.github_webhook_unresolved_orgs
SET since_seq = GREATEST(since_seq, $2),
    updated_at = $3
WHERE organization_id = $1`, orgID, advanceSinceSeq, r.now().UTC()); err != nil {
				return err
			}
		}
		return nil
	})
	return resolved, err
}

func (r *Repository) PruneGitHubWebhookDeferredDeliveries(ctx context.Context, cursor GitHubWebhookPruneCursor, limit int) (GitHubWebhookPruneResult, error) {
	if limit <= 0 || cursor.AfterDeliverySeq < 0 {
		return GitHubWebhookPruneResult{}, ErrInvalid
	}
	var result GitHubWebhookPruneResult
	err := r.transaction(ctx, corestore.Background, func(tx pgx.Tx) error {
		var orgExamined int
		var lastOrgID string
		if err := tx.QueryRow(ctx, `
WITH candidates AS (
	SELECT u.organization_id
	FROM platform.github_webhook_unresolved_orgs u
	WHERE u.organization_id > $1
	ORDER BY u.organization_id
	LIMIT $2
),
deleted AS (
	DELETE FROM platform.github_webhook_unresolved_orgs u
	WHERE u.organization_id IN (
		SELECT c.organization_id
		FROM candidates c
		WHERE NOT EXISTS (
			SELECT 1
			FROM platform.organizations o
			WHERE o.id = c.organization_id
			  AND o.state = 'ready'
		)
	)
	RETURNING u.organization_id
)
SELECT
	(SELECT COUNT(*) FROM candidates),
	COALESCE((SELECT MAX(organization_id) FROM candidates), ''),
	(SELECT COUNT(*) FROM deleted)`, cursor.AfterOrgID, limit).Scan(&orgExamined, &lastOrgID, new(int)); err != nil {
			return err
		}
		orgHasMore := orgExamined == limit
		if orgHasMore {
			result.NextCursor.AfterOrgID = lastOrgID
		}

		candidateRows, err := tx.Query(ctx, `
SELECT d.seq
FROM platform.github_webhook_deferred_deliveries d
WHERE d.seq > $1
ORDER BY d.seq
LIMIT $2`, cursor.AfterDeliverySeq, limit)
		if err != nil {
			return err
		}
		candidateSeqs := make([]int64, 0, limit)
		for candidateRows.Next() {
			var seq int64
			if err := candidateRows.Scan(&seq); err != nil {
				candidateRows.Close()
				return err
			}
			candidateSeqs = append(candidateSeqs, seq)
		}
		if err := candidateRows.Err(); err != nil {
			candidateRows.Close()
			return err
		}
		candidateRows.Close()

		deliveryHasMore := len(candidateSeqs) == limit
		if deliveryHasMore {
			result.NextCursor.AfterDeliverySeq = candidateSeqs[len(candidateSeqs)-1]
		}
		result.HasMore = orgHasMore || deliveryHasMore
		if len(candidateSeqs) == 0 {
			return nil
		}

		expiredBefore := r.now().UTC().Add(-DefaultGitHubWebhookDeferredRetention)
		rows, err := tx.Query(ctx, `
DELETE FROM platform.github_webhook_deferred_deliveries d
WHERE d.seq = ANY($1::bigint[])
  AND (
    d.received_at < $2
    OR NOT EXISTS (
      SELECT 1
      FROM platform.github_webhook_unresolved_orgs u
      WHERE u.since_seq < d.seq
        AND NOT EXISTS (
          SELECT 1
          FROM platform.github_webhook_deferred_delivered dd
          WHERE dd.delivery_seq = d.seq
            AND dd.organization_id = u.organization_id
        )
    )
  )
RETURNING d.payload_object_key`, candidateSeqs, expiredBefore)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			result.DeletedObjectKeys = append(result.DeletedObjectKeys, key)
		}
		return rows.Err()
	})
	return result, err
}
