package attachment

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
)

const ReferenceBatchSize = 256

type ObjectLookup struct {
	ID   string   `json:"id,omitempty"`
	IDs  []string `json:"ids,omitempty"`
	Key  string   `json:"key,omitempty"`
	Keys []string `json:"keys,omitempty"`
}

func (q ObjectLookup) Valid(organization string) bool {
	if q.IDs != nil {
		if q.ID != "" || q.Key != "" || q.Keys != nil || len(q.IDs) == 0 || len(q.IDs) > ReferenceBatchSize {
			return false
		}
		for _, id := range q.IDs {
			if _, err := Key(organization, id); err != nil {
				return false
			}
		}
		return true
	}
	keys := q.Keys
	if keys == nil {
		if q.Key == "" {
			return true
		}
		keys = []string{q.Key}
	} else if q.ID != "" || q.Key != "" || len(keys) == 0 || len(keys) > ReferenceBatchSize {
		return false
	}
	for _, key := range keys {
		if !validArchiveBlobKey(organization, key, key[strings.LastIndex(key, "/")+1:]) {
			return false
		}
	}
	return true
}

const ArchiveRetention = "organization"
const ArchiveReadLifetime = 5 * time.Minute
const MaxArchiveBytes = 32 << 20

type ArchiveReference struct {
	BindingID        string `json:"binding_id,omitempty"`
	CustomerOwned    bool   `json:"customer_owned,omitempty"`
	Key              string `json:"key"`
	SHA256           string `json:"sha256"`
	CompressedSize   int64  `json:"compressed_size"`
	UncompressedSize int64  `json:"uncompressed_size"`
	Codec            string `json:"codec"`
	SchemaVersion    int    `json:"schema_version"`
	Kind             string `json:"kind"`
	Retention        string `json:"retention"`
}

type ArchiveRead struct {
	ArchiveReference
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (ArchiveRead) LogValue() slog.Value {
	return slog.StringValue("archive read")
}

type ArchiveStorage interface {
	Storage
	PutArchive(context.Context, ArchiveReference, []byte) error
	PresignArchive(context.Context, ArchiveReference) (ArchiveRead, error)
	ConfigureArchiveReads(context.Context, []string) error
	ArchiveVersioning(context.Context) (bool, error)
}

func ArchiveKey(organization, digest string) (string, error) {
	if !validOrganization(organization) || !artifact.ValidHash(digest, 64) {
		return "", ErrInvalid
	}
	return "orgs/" + organization + "/blobs/sha256/" + digest[:2] + "/" + digest, nil
}

func ScopedArchiveReference(organization string, base ArchiveReference, nonce string) (ArchiveReference, error) {
	if nonce == "" || base.Validate(organization) != nil {
		return ArchiveReference{}, ErrInvalid
	}
	plain, err := ArchiveKey(organization, base.SHA256)
	if err != nil {
		return ArchiveReference{}, err
	}
	binding := artifact.Digest([]byte(organization + "\n" + nonce + "\n" + base.SHA256))
	scoped := base
	scoped.Key = strings.TrimSuffix(plain, base.SHA256) + binding + "/" + base.SHA256
	if err := scoped.Validate(organization); err != nil {
		return ArchiveReference{}, err
	}
	return scoped, nil
}

func (r ArchiveReference) Validate(organization string) error {
	if (r.BindingID != "" && !validOrganization(r.BindingID)) || (r.CustomerOwned && r.BindingID == "") || (!validArchiveBlobKey(organization, r.Key, r.SHA256) && !validIssueArchiveKey(organization, r)) || r.CompressedSize <= 0 || r.CompressedSize > MaxArchiveBytes || r.UncompressedSize <= 0 || r.UncompressedSize > MaxArchiveBytes || r.Codec != "gzip" || r.SchemaVersion < 1 || r.Kind != "archive" || r.Retention != ArchiveRetention {
		return ErrInvalid
	}
	return nil
}

func ValidArchiveBlobKey(organization, key, digest string) bool {
	return validArchiveBlobKey(organization, key, digest)
}

func CanonicalArchiveBlobKey(organization, key string) string {
	prefix := "orgs/" + organization + "/blobs/sha256/"
	remainder, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return key
	}
	parts := strings.Split(remainder, "/")
	if len(parts) != 3 {
		return key
	}
	shard, binding, digest := parts[0], parts[1], parts[2]
	if !artifact.ValidHash(digest, 64) || shard != digest[:2] || !artifact.ValidHash(binding, 64) {
		return key
	}
	return prefix + shard + "/" + digest
}

func validArchiveBlobKey(organization, key, digest string) bool {
	plain, err := ArchiveKey(organization, digest)
	if err != nil {
		return false
	}
	if key == plain {
		return true
	}
	remainder, ok := strings.CutPrefix(key, strings.TrimSuffix(plain, digest))
	binding, storedDigest, separated := strings.Cut(remainder, "/")
	return ok && separated && storedDigest == digest && artifact.ValidHash(binding, 64)
}

func IssueArchiveKey(organization, project, issue string, revision int64, digest string) (string, error) {
	for _, id := range []string{organization, project, issue} {
		if !validOrganization(id) {
			return "", ErrInvalid
		}
	}
	if revision <= 0 || !artifact.ValidHash(digest, 64) {
		return "", ErrInvalid
	}
	return "orgs/" + organization + "/projects/" + project + "/issues/" + issue + "/archives/" + strconv.FormatInt(revision, 10) + "/shared/" + digest + "/issue.json.gz", nil
}

func validIssueArchiveKey(organization string, ref ArchiveReference) bool {
	parts := strings.Split(ref.Key, "/")
	if len(parts) != 11 || parts[1] != organization {
		return false
	}
	revision, err := strconv.ParseInt(parts[7], 10, 64)
	if err != nil {
		return false
	}
	key, err := IssueArchiveKey(organization, parts[3], parts[5], revision, ref.SHA256)
	return err == nil && key == ref.Key && ref.UncompressedSize <= MaxSectionBytes
}

type ArchiveEncoder struct {
	writers sync.Pool
}

func (e *ArchiveEncoder) Prepare(organization string, schema int, reader io.Reader) (ArchiveReference, []byte, error) {
	return prepareArchive(organization, schema, reader, &e.writers)
}

func PrepareArchive(organization string, schema int, reader io.Reader) (ArchiveReference, []byte, error) {
	return prepareArchive(organization, schema, reader, nil)
}

func prepareArchive(organization string, schema int, reader io.Reader, writers *sync.Pool) (ArchiveReference, []byte, error) {
	if !validOrganization(organization) || schema < 1 {
		return ArchiveReference{}, nil, ErrInvalid
	}
	var compressed bytes.Buffer
	var writer *gzip.Writer
	if writers != nil {
		if cached, ok := writers.Get().(*gzip.Writer); ok {
			writer = cached
		}
	}
	if writer == nil {
		var err error
		writer, err = gzip.NewWriterLevel(&compressed, 6)
		if err != nil {
			return ArchiveReference{}, nil, ErrInvalid
		}
	} else {
		writer.Reset(&compressed)
	}
	if writers != nil {
		defer func() {
			writer.Reset(io.Discard)
			writers.Put(writer)
		}()
	}
	size, err := io.Copy(writer, io.LimitReader(reader, MaxArchiveBytes+1))
	if err = errors.Join(err, writer.Close()); err != nil {
		return ArchiveReference{}, nil, artifact.ErrStorage
	}
	if size > MaxArchiveBytes {
		return ArchiveReference{}, nil, ErrTooLarge
	}
	if size == 0 {
		return ArchiveReference{}, nil, ErrInvalid
	}
	data := compressed.Bytes()
	digest := artifact.Digest(data)
	key, err := ArchiveKey(organization, digest)
	if err != nil {
		return ArchiveReference{}, nil, err
	}
	ref := ArchiveReference{Key: key, SHA256: digest, CompressedSize: int64(len(data)), UncompressedSize: size, Codec: "gzip", SchemaVersion: schema, Kind: "archive", Retention: ArchiveRetention}
	return ref, data, ref.Validate(organization)
}

func StoreArchive(ctx context.Context, storage ArchiveStorage, organization string, ref ArchiveReference, data []byte) error {
	if ref.Validate(organization) != nil || int64(len(data)) != ref.CompressedSize || artifact.Digest(data) != ref.SHA256 {
		return ErrInvalid
	}
	if archiveStored(ctx, storage, ref) {
		return nil
	}
	if err := storage.PutArchive(ctx, ref, data); err != nil {
		if ref.ExecutionScoped(organization) && archiveStored(ctx, storage, ref) {
			return nil
		}
		if errors.Is(err, artifact.ErrWriteRejected) {
			return errors.Join(artifact.ErrStorage, artifact.ErrWriteRejected)
		}
		return artifact.ErrStorage
	}
	if !archiveStored(ctx, storage, ref) {
		return artifact.ErrIntegrity
	}
	return nil
}

func archiveStored(ctx context.Context, storage Storage, ref ArchiveReference) bool {
	body, err := storage.Open(ctx, ref.Key)
	if err != nil {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(body, ref.CompressedSize+1))
	err = errors.Join(err, body.Close())
	return err == nil && int64(len(data)) == ref.CompressedSize && artifact.Digest(data) == ref.SHA256
}
