package attachment

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"

	"github.com/digitaldrywood/detent/internal/artifact"
)

type ArchiveContentStore interface {
	PublishContent(context.Context, string, []byte) (ArchiveReference, error)
	ReadContent(context.Context, string, ArchiveReference) ([]byte, error)
}

type ArchiveContentReferencePublisher interface {
	PublishContentReference(context.Context, string, ArchiveReference, []byte) error
}

var ErrDeleteFenced = errors.New("archive content delete fenced")

type deleteGuardKey struct{}

func WithDeleteGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, deleteGuardKey{}, guard)
}

func CheckDeleteGuard(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if guard, ok := ctx.Value(deleteGuardKey{}).(func(context.Context) error); ok && guard != nil {
		return guard(ctx)
	}
	return nil
}

type ArchiveContentDeleter interface {
	DeleteContent(context.Context, string, ArchiveReference) error
}

type ArchiveContentReclaimer interface {
	DeleteContentIfPresent(context.Context, string, ArchiveReference) (bool, error)
}

type ArchiveContents struct {
	Storage ArchiveStorage
}

func (s ArchiveContents) DeleteContent(ctx context.Context, organization string, ref ArchiveReference) error {
	if s.Storage == nil || ref.Validate(organization) != nil {
		return ErrInvalid
	}
	if err := CheckDeleteGuard(ctx); err != nil {
		return err
	}
	return s.Storage.Delete(ctx, ref.Key)
}

func (s ArchiveContents) DeleteContentIfPresent(ctx context.Context, organization string, ref ArchiveReference) (bool, error) {
	if s.Storage == nil || ref.Validate(organization) != nil {
		return false, ErrInvalid
	}
	if err := CheckDeleteGuard(ctx); err != nil {
		return false, err
	}
	_, found, err := s.Storage.Stat(ctx, ref.Key)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if err := s.Storage.Delete(ctx, ref.Key); err != nil {
		return false, err
	}
	return true, nil
}

func (s ArchiveContents) PublishContent(ctx context.Context, organization string, content []byte) (ArchiveReference, error) {
	if s.Storage == nil {
		return ArchiveReference{}, artifact.ErrStorage
	}
	ref, data, err := PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ArchiveReference{}, err
	}
	if err := StoreArchive(ctx, s.Storage, organization, ref, data); err != nil {
		return ArchiveReference{}, err
	}
	return ref, nil
}

func (s ArchiveContents) PublishContentReference(ctx context.Context, organization string, ref ArchiveReference, content []byte) error {
	if s.Storage == nil {
		return artifact.ErrStorage
	}
	if ref.Validate(organization) != nil {
		return ErrInvalid
	}
	prepared, data, err := PrepareArchive(organization, ref.SchemaVersion, bytes.NewReader(content))
	if err != nil {
		return err
	}
	if prepared.SHA256 != ref.SHA256 || prepared.CompressedSize != ref.CompressedSize || prepared.UncompressedSize != ref.UncompressedSize || prepared.Codec != ref.Codec || prepared.Kind != ref.Kind || prepared.Retention != ref.Retention {
		return ErrInvalid
	}
	return StoreArchive(ctx, s.Storage, organization, ref, data)
}

func (s ArchiveContents) ReadContent(ctx context.Context, organization string, ref ArchiveReference) ([]byte, error) {
	if s.Storage == nil || ref.Validate(organization) != nil {
		return nil, ErrInvalid
	}
	data, err := ReadArchiveObject(ctx, s.Storage, organization, ref)
	if err != nil {
		return nil, err
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, &ArchiveReadError{BytesRead: int64(len(data)), ExpectedSize: ref.CompressedSize, Err: errors.Join(artifact.ErrIntegrity, err)}
	}
	reader.Multistream(false)
	content, err := io.ReadAll(io.LimitReader(reader, ref.UncompressedSize+1))
	if err = errors.Join(err, reader.Close()); err != nil || int64(len(content)) != ref.UncompressedSize {
		return nil, &ArchiveReadError{BytesRead: int64(len(data)), ExpectedSize: ref.CompressedSize, Err: errors.Join(artifact.ErrIntegrity, err)}
	}
	return content, nil
}
