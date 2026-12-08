package scenariotest

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
)

type ArchivedRunDetails struct {
	Mu       sync.Mutex
	Archives map[string][]byte
	Stored   atomic.Pointer[func([]byte)]
}

func (s *ArchivedRunDetails) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	s.Mu.Lock()
	compressed := bytes.Clone(s.Archives[ref.Key])
	s.Mu.Unlock()
	if int64(len(compressed)) != ref.CompressedSize || artifact.Digest(compressed) != ref.SHA256 {
		return nil, artifact.ErrIntegrity
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(reader)
	if err := errors.Join(err, reader.Close()); err != nil {
		return nil, err
	}
	if int64(len(data)) != ref.UncompressedSize {
		return nil, artifact.ErrIntegrity
	}
	return data, nil
}

func (s *ArchivedRunDetails) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	if stored := s.Stored.Load(); stored != nil {
		(*stored)(data)
	}
	ref, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.Archives == nil {
		s.Archives = make(map[string][]byte)
	}
	s.Archives[ref.Key] = bytes.Clone(compressed)
	return ref, nil
}

type nativeArchiveStorage struct {
	attachment.Storage
	data []byte
}

func (s nativeArchiveStorage) Open(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}
func (s *ArchivedRunDetails) ReadCanonicalDetail(ctx context.Context, organization, project, key string) ([]byte, error) {
	if err := attachment.ValidateCanonicalDetailKey(organization, project, key); err != nil {
		return nil, err
	}
	s.Mu.Lock()
	compressed, ok := s.Archives[key]
	compressed = bytes.Clone(compressed)
	s.Mu.Unlock()
	if !ok {
		return nil, artifact.ErrMissing
	}
	return attachment.ReadCanonicalArchive(ctx, nativeArchiveStorage{data: compressed}, organization, project, key)
}
