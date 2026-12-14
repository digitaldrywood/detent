package hubfixture

import (
	"bytes"
	"context"
	"sync"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
)

type MemoryDetails struct {
	mu         sync.Mutex
	data       map[string][]byte
	beforeRead func(context.Context) error
}

func NewMemoryDetails() *MemoryDetails {
	return &MemoryDetails{data: map[string][]byte{}}
}

func (m *MemoryDetails) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	m.Set(ref.Key, data)
	return ref, nil
}

func (m *MemoryDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	m.mu.Lock()
	hook := m.beforeRead
	data, ok := m.data[ref.Key]
	m.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(data), nil
}

func (m *MemoryDetails) Get(key string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return bytes.Clone(m.data[key])
}

func (m *MemoryDetails) Set(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[key] = bytes.Clone(data)
}

func (m *MemoryDetails) Delete(keys ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		delete(m.data, key)
	}
}

func (m *MemoryDetails) Take(key string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw := bytes.Clone(m.data[key])
	delete(m.data, key)
	return raw
}

func (m *MemoryDetails) SetBeforeRead(fn func(context.Context) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beforeRead = fn
}

var _ attachment.DetailStore = (*MemoryDetails)(nil)
