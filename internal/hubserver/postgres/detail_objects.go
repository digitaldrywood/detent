package postgres

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	DetailReclaimPage  = 100
	DetailReclaimPages = 4
)

type DetailStore struct {
	repository   *Repository
	now          func() time.Time
	mu           sync.Mutex
	reclaimAfter string
}

func (r *Repository) DetailStore(now func() time.Time) *DetailStore {
	return &DetailStore{repository: r, now: now}
}

func (d *DetailStore) SharesRepository(repo any) bool {
	return d != nil && repo != nil && any(d.repository) == repo
}

func (s *session) PutDetailObjects(ctx context.Context, refs []attachment.ArchiveReference, compressed [][]byte, now time.Time) error {
	if len(refs) != len(compressed) {
		return attachment.ErrInvalid
	}
	if len(refs) == 0 {
		return nil
	}
	type staged struct {
		ref  attachment.ArchiveReference
		data []byte
	}
	unique := make(map[string]staged, len(refs))
	for i, ref := range refs {
		if ref.Validate(string(s.organization)) != nil || int64(len(compressed[i])) != ref.CompressedSize {
			return attachment.ErrInvalid
		}
		if prev, exists := unique[ref.Key]; exists {
			if prev.ref.SHA256 != ref.SHA256 || !bytes.Equal(prev.data, compressed[i]) {
				return artifact.ErrIntegrity
			}
			continue
		}
		unique[ref.Key] = staged{ref: ref, data: compressed[i]}
	}
	items := make([]staged, 0, len(unique))
	for _, item := range unique {
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b staged) int { return strings.Compare(a.ref.Key, b.ref.Key) })
	keys := make([]string, len(items))
	shas := make([]string, len(items))
	compSizes := make([]int64, len(items))
	rawSizes := make([]int64, len(items))
	blobs := make([][]byte, len(items))
	for i, item := range items {
		keys[i] = item.ref.Key
		shas[i] = item.ref.SHA256
		compSizes[i] = item.ref.CompressedSize
		rawSizes[i] = item.ref.UncompressedSize
		blobs[i] = item.data
	}
	tag, err := s.db.Exec(ctx, `INSERT INTO hub_detail_objects AS stored(organization_id,object_key,sha256,compressed_bytes,content_bytes,content,created_at)
SELECT $1,u.object_key,u.sha256,u.compressed_bytes,u.content_bytes,u.content,$7
FROM unnest($2::text[],$3::text[],$4::bigint[],$5::bigint[],$6::bytea[]) AS u(object_key,sha256,compressed_bytes,content_bytes,content)
ON CONFLICT(organization_id,object_key) DO UPDATE SET created_at=GREATEST(stored.created_at,excluded.created_at)
WHERE stored.sha256=excluded.sha256 AND stored.content=excluded.content`, s.organization, keys, shas, compSizes, rawSizes, blobs, now.UTC())
	if err != nil {
		return mapError(ctx, err)
	}
	if tag.RowsAffected() != int64(len(items)) {
		return artifact.ErrIntegrity
	}
	return nil
}

func (s *session) RecordUncertainContentObjects(ctx context.Context, refs []attachment.ArchiveReference, ownerToken string, now time.Time) error {
	if len(refs) == 0 {
		return nil
	}
	unique := make(map[string]attachment.ArchiveReference, len(refs))
	for _, ref := range refs {
		if ref.Validate(string(s.organization)) != nil {
			return attachment.ErrInvalid
		}
		unique[ref.Key] = ref
	}
	items := make([]attachment.ArchiveReference, 0, len(unique))
	for _, ref := range unique {
		items = append(items, ref)
	}
	slices.SortFunc(items, func(a, b attachment.ArchiveReference) int { return strings.Compare(a.Key, b.Key) })
	keys := make([]string, len(items))
	shas := make([]string, len(items))
	compSizes := make([]int64, len(items))
	rawSizes := make([]int64, len(items))
	codecs := make([]string, len(items))
	versions := make([]int32, len(items))
	kinds := make([]string, len(items))
	retentions := make([]string, len(items))
	bindings := make([]string, len(items))
	customerOwned := make([]bool, len(items))
	for i, ref := range items {
		keys[i] = ref.Key
		shas[i] = ref.SHA256
		compSizes[i] = ref.CompressedSize
		rawSizes[i] = ref.UncompressedSize
		codecs[i] = ref.Codec
		versions[i] = int32(ref.SchemaVersion)
		kinds[i] = ref.Kind
		retentions[i] = ref.Retention
		bindings[i] = ref.BindingID
		customerOwned[i] = ref.CustomerOwned
	}
	tag, err := s.db.Exec(ctx, `INSERT INTO hub_uncertain_content_objects AS stored(organization_id,object_key,sha256,compressed_bytes,uncompressed_bytes,codec,schema_version,kind,retention,binding_id,customer_owned,owner_token,reclaiming,recorded_at)
SELECT $1,u.object_key,u.sha256,u.compressed_bytes,u.uncompressed_bytes,u.codec,u.schema_version,u.kind,u.retention,u.binding_id,u.customer_owned,$12,false,$13
FROM unnest($2::text[],$3::text[],$4::bigint[],$5::bigint[],$6::text[],$7::integer[],$8::text[],$9::text[],$10::text[],$11::boolean[]) AS u(object_key,sha256,compressed_bytes,uncompressed_bytes,codec,schema_version,kind,retention,binding_id,customer_owned)
ON CONFLICT(organization_id,object_key) DO UPDATE SET owner_token=CASE WHEN stored.owner_token=excluded.owner_token THEN stored.owner_token ELSE '' END WHERE NOT stored.reclaiming`, s.organization, keys, shas, compSizes, rawSizes, codecs, versions, kinds, retentions, bindings, customerOwned, ownerToken, now.UTC())
	if err != nil {
		return mapError(ctx, err)
	}
	if tag.RowsAffected() != int64(len(items)) {
		return corestore.ErrSerializationFailure
	}
	return nil
}

func (s *session) ListUncertainContentObjects(ctx context.Context, after string, limit int) ([]attachment.ArchiveReference, error) {
	if limit <= 0 || limit > attachment.ReferenceBatchSize {
		return nil, attachment.ErrInvalid
	}
	rows, err := s.db.Query(ctx, `SELECT object_key,sha256,compressed_bytes,uncompressed_bytes,codec,schema_version,kind,retention,binding_id,customer_owned
FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key>$2 ORDER BY object_key LIMIT $3`, s.organization, after, limit)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	refs := make([]attachment.ArchiveReference, 0, limit)
	for rows.Next() {
		var ref attachment.ArchiveReference
		if err := rows.Scan(&ref.Key, &ref.SHA256, &ref.CompressedSize, &ref.UncompressedSize, &ref.Codec, &ref.SchemaVersion, &ref.Kind, &ref.Retention, &ref.BindingID, &ref.CustomerOwned); err != nil {
			return nil, mapError(ctx, err)
		}
		if ref.Validate(string(s.organization)) != nil {
			return nil, artifact.ErrIntegrity
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, mapError(ctx, err)
	}
	return refs, nil
}

func (s *session) LockUncertainContentObjects(ctx context.Context, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT object_key FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key = ANY($2::text[]) ORDER BY object_key FOR UPDATE`, s.organization, keys)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	locked := make([]string, 0, len(keys))
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, mapError(ctx, err)
		}
		locked = append(locked, key)
	}
	if err := rows.Err(); err != nil {
		return nil, mapError(ctx, err)
	}
	return locked, nil
}

func (s *session) MarkUncertainContentObjectsReclaiming(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	_, err := s.db.Exec(ctx, `UPDATE hub_uncertain_content_objects SET reclaiming=true WHERE organization_id=$1 AND object_key = ANY($2::text[])`, s.organization, keys)
	return mapError(ctx, err)
}

func (s *session) ConsumeUncertainContentObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	unique := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, key)
	}
	if len(unique) == 0 {
		return nil
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key = ANY($2::text[]) AND NOT reclaiming`, s.organization, unique)
	if err != nil {
		return mapError(ctx, err)
	}
	if tag.RowsAffected() != int64(len(unique)) {
		return corestore.ErrSerializationFailure
	}
	return nil
}

func (s *session) ConsumePreexistingUncertainContentObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	unique := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, key)
	}
	if len(unique) == 0 {
		return nil
	}
	var reclaiming bool
	err := s.db.QueryRow(ctx, `WITH locked AS (
 SELECT object_key, reclaiming FROM hub_uncertain_content_objects
 WHERE organization_id=$1 AND object_key = ANY($2::text[])
 ORDER BY object_key FOR UPDATE
), deleted AS (
 DELETE FROM hub_uncertain_content_objects
 WHERE organization_id=$1 AND object_key IN (SELECT object_key FROM locked WHERE NOT reclaiming)
)
SELECT EXISTS(SELECT 1 FROM locked WHERE reclaiming)`, s.organization, unique).Scan(&reclaiming)
	if err != nil {
		return mapError(ctx, err)
	}
	if reclaiming {
		return corestore.ErrSerializationFailure
	}
	return nil
}

func (s *session) DeleteUncertainContentObjects(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	_, err := s.db.Exec(ctx, `DELETE FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key = ANY($2::text[])`, s.organization, keys)
	return mapError(ctx, err)
}

func (s *session) DeleteReclaimingUncertainContentObjects(ctx context.Context, keys []string, ownerToken string) error {
	if len(keys) == 0 {
		return nil
	}
	if ownerToken == "" {
		_, err := s.db.Exec(ctx, `DELETE FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key = ANY($2::text[]) AND reclaiming`, s.organization, keys)
		return mapError(ctx, err)
	}
	_, err := s.db.Exec(ctx, `DELETE FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key = ANY($2::text[]) AND reclaiming AND owner_token<>'' AND owner_token=$3`, s.organization, keys, ownerToken)
	return mapError(ctx, err)
}

func (s *session) DeleteOwnedUncertainContentObjects(ctx context.Context, keys []string, ownerToken string) error {
	if len(keys) == 0 || ownerToken == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `DELETE FROM hub_uncertain_content_objects WHERE organization_id=$1 AND object_key = ANY($2::text[]) AND NOT reclaiming AND owner_token<>'' AND owner_token=$3`, s.organization, keys, ownerToken)
	return mapError(ctx, err)
}

func (s *session) putDetailObject(ctx context.Context, ref attachment.ArchiveReference, compressed []byte, now time.Time) error {
	tag, err := s.db.Exec(ctx, `INSERT INTO hub_detail_objects AS stored(organization_id,object_key,sha256,compressed_bytes,content_bytes,content,created_at)
VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(organization_id,object_key) DO UPDATE SET created_at=GREATEST(stored.created_at,excluded.created_at)
WHERE stored.sha256=excluded.sha256 AND stored.content=excluded.content`, s.organization, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, compressed, now)
	if err != nil {
		return mapError(ctx, err)
	}
	if tag.RowsAffected() != 1 {
		return artifact.ErrIntegrity
	}
	return nil
}

func (s *session) reclaimDetailObjects(ctx context.Context, cutoff time.Time, after string, limit int) (string, int, error) {
	var keys []string
	err := s.db.QueryRow(ctx, `SELECT ARRAY(SELECT object_key FROM hub_detail_objects WHERE organization_id=$1 AND object_key>$2 AND created_at<$3 ORDER BY object_key LIMIT $4 FOR UPDATE)`, s.organization, after, cutoff, limit).Scan(&keys)
	if err != nil || len(keys) == 0 {
		return "", 0, mapError(ctx, err)
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM hub_detail_objects WHERE organization_id=$1 AND created_at<$3 AND object_key IN (
 SELECT c.key FROM unnest($2::text[]) AS c(key) WHERE NOT (`+attachmentReferenced+`))`, s.organization, keys, cutoff)
	if err != nil {
		return "", 0, mapError(ctx, err)
	}
	reclaimed := int(tag.RowsAffected())
	if len(keys) < limit {
		return "", reclaimed, nil
	}
	return keys[len(keys)-1], reclaimed, nil
}

func (d *DetailStore) Reclaim(ctx context.Context, organization tracker.OrganizationID, cutoff time.Time) (int, error) {
	return d.ReclaimBudget(ctx, organization, cutoff, 0)
}

func (d *DetailStore) ReclaimBudget(ctx context.Context, organization tracker.OrganizationID, cutoff time.Time, limit int) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	reclaimed := 0
	pages := DetailReclaimPages
	remaining := limit
	if limit > 0 && limit <= DetailReclaimPage {
		pages = 1
	}
	for range pages {
		pageLimit := DetailReclaimPage
		if limit > 0 {
			if remaining <= 0 {
				break
			}
			pageLimit = min(pageLimit, remaining)
		}
		var next string
		var count int
		err := d.repository.transaction(ctx, organization, corestore.Background, false, func(s *session) error {
			var err error
			next, count, err = s.reclaimDetailObjects(ctx, cutoff, d.reclaimAfter, pageLimit)
			return err
		})
		if err != nil {
			return reclaimed, err
		}
		reclaimed, d.reclaimAfter = reclaimed+count, next
		if limit > 0 {
			remaining -= count
		}
		if next == "" {
			break
		}
	}
	return reclaimed, nil
}

const detailObjectQuery = `SELECT content FROM public.hub_detail_objects WHERE organization_id=$1 AND object_key=$2`

func scanDetailObject(ctx context.Context, row pgx.Row) ([]byte, error) {
	var content []byte
	err := row.Scan(&content)
	if err != nil {
		err = mapError(ctx, err)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil, artifact.ErrMissing
		}
		return nil, err
	}
	return content, nil
}

func (d *DetailStore) StoreDetail(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	ref, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	err = d.repository.leafTransaction(ctx, tracker.OrganizationID(organization), false, func(s *session) error {
		return s.putDetailObject(ctx, ref, compressed, d.now().UTC())
	})
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	return ref, nil
}

func (d *DetailStore) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, data []byte) error {
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	prepared, compressed, err := attachment.PrepareArchive(organization, ref.SchemaVersion, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if prepared.SHA256 != ref.SHA256 || prepared.CompressedSize != ref.CompressedSize || prepared.UncompressedSize != ref.UncompressedSize || prepared.Codec != ref.Codec || prepared.Kind != ref.Kind || prepared.Retention != ref.Retention {
		return attachment.ErrInvalid
	}
	return d.repository.leafTransaction(ctx, tracker.OrganizationID(organization), false, func(s *session) error {
		return s.putDetailObject(ctx, ref, compressed, d.now().UTC())
	})
}

func (d *DetailStore) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	_, err := d.DeleteContentIfPresent(ctx, organization, ref)
	return err
}

func (d *DetailStore) DeleteContentIfPresent(ctx context.Context, organization string, ref attachment.ArchiveReference) (bool, error) {
	if ref.Validate(organization) != nil {
		return false, attachment.ErrInvalid
	}
	if err := attachment.CheckDeleteGuard(ctx); err != nil {
		return false, err
	}
	var resolved bool
	err := d.repository.leafTransaction(ctx, tracker.OrganizationID(organization), false, func(s *session) error {
		return mapError(ctx, s.db.QueryRow(ctx, `WITH deleted AS (
 DELETE FROM hub_detail_objects
 WHERE organization_id=$1 AND object_key=$2
   AND NOT EXISTS (SELECT 1 FROM (VALUES ($2::text)) AS c(key) WHERE `+attachmentReferenced+`)
 RETURNING 1
)
SELECT EXISTS(SELECT 1 FROM deleted) OR EXISTS(SELECT 1 FROM (VALUES ($2::text)) AS c(key) WHERE `+attachmentReferenced+`)`, s.organization, ref.Key).Scan(&resolved))
	})
	return resolved, err
}

func (d *DetailStore) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	compressed, err := d.read(ctx, organization, ref.Key)
	if err != nil {
		return nil, err
	}
	return attachment.DecodeArchive(organization, ref, compressed)
}

func (d *DetailStore) ReadCanonicalDetail(ctx context.Context, organization, project, key string) ([]byte, error) {
	if err := attachment.ValidateCanonicalDetailKey(organization, project, key); err != nil {
		return nil, err
	}
	compressed, err := d.read(ctx, organization, key)
	if err != nil {
		return nil, errors.Join(artifact.ErrIntegrity, err)
	}
	return attachment.DecodeCanonicalArchive(organization, project, key, compressed)
}

func (d *DetailStore) read(ctx context.Context, organization, key string) ([]byte, error) {
	var compressed []byte
	if _, nested := ctx.Value(readRequestKey{}).(*readRequest); nested {
		err := d.repository.leafTransaction(ctx, tracker.OrganizationID(organization), true, func(s *session) error {
			var err error
			compressed, err = scanDetailObject(ctx, s.db.QueryRow(ctx, detailObjectQuery, s.organization, key))
			return err
		})
		return compressed, err
	}

	batch := &pgx.Batch{}
	batch.Queue(`SELECT pg_catalog.set_config('detent.organization_id', $1, true)`, organization)
	batch.Queue(detailObjectQuery, organization, key).QueryRow(func(row pgx.Row) error {
		var err error
		compressed, err = scanDetailObject(ctx, row)
		return err
	})
	started := time.Now()
	err := d.repository.runtime.reader.SendBatch(ctx, batch).Close()
	observeStatement(ctx, started, detailObjectQuery)
	return compressed, mapError(ctx, err)
}
