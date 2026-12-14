package cloudentry

import (
	"bytes"
	"context"

	"github.com/digitaldrywood/detent/internal/attachment"
)

type tenantDetailStore struct {
	service    *Service
	allocation Organization
}

func (d tenantDetailStore) current(ctx context.Context) (attachment.ArchiveStorage, error) {
	current, err := d.service.registry.Organization(ctx, d.allocation.ID)
	if err != nil || !servesGeneration(current, d.allocation.ProviderID, d.allocation.Generation) || current.Endpoint != d.allocation.Endpoint {
		return nil, attachment.ErrInvalid
	}
	storage, ok := d.service.attachments.(attachment.ArchiveStorage)
	if !ok {
		return nil, attachment.ErrInvalid
	}
	return storage, nil
}

func (d tenantDetailStore) StoreDetail(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	if organization != d.allocation.ID {
		return attachment.ArchiveReference{}, attachment.ErrInvalid
	}
	unlock := d.service.attachmentLocks.lockNamespace(organization, attachmentNamespaceBlobs, false)
	defer unlock()
	storage, err := d.current(ctx)
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	ref, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	if err := storage.PutArchive(ctx, ref, compressed); err != nil {
		return attachment.ArchiveReference{}, err
	}
	if err := attachment.StoreArchive(ctx, storage, organization, ref, compressed); err != nil {
		return attachment.ArchiveReference{}, err
	}
	return ref, nil
}

func (d tenantDetailStore) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if organization != d.allocation.ID || ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	prepared, compressed, err := attachment.PrepareArchive(organization, ref.SchemaVersion, bytes.NewReader(content))
	if err != nil {
		return err
	}
	if prepared.SHA256 != ref.SHA256 || prepared.CompressedSize != ref.CompressedSize || prepared.UncompressedSize != ref.UncompressedSize || prepared.Codec != ref.Codec || prepared.Kind != ref.Kind || prepared.Retention != ref.Retention {
		return attachment.ErrInvalid
	}
	unlock := d.service.attachmentLocks.lockNamespace(organization, attachmentNamespaceBlobs, false)
	defer unlock()
	storage, err := d.current(ctx)
	if err != nil {
		return err
	}
	if err := storage.PutArchive(ctx, ref, compressed); err != nil {
		return err
	}
	return attachment.StoreArchive(ctx, storage, organization, ref, compressed)
}

func (d tenantDetailStore) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if organization != d.allocation.ID {
		return nil, attachment.ErrInvalid
	}
	unlock := d.service.attachmentLocks.lockNamespace(organization, attachmentNamespaceBlobs, false)
	storage, err := d.current(ctx)
	unlock()
	if err != nil {
		return nil, err
	}
	return attachment.ReadArchive(ctx, storage, organization, ref)
}

func (d tenantDetailStore) ReadDetails(ctx context.Context, organization string, refs []attachment.ArchiveReference) ([]attachment.DetailReadResult, error) {
	if organization != d.allocation.ID || attachment.ValidateDetailBatch(organization, refs) != nil {
		return nil, attachment.ErrInvalid
	}
	unlock := d.service.attachmentLocks.lockNamespace(organization, attachmentNamespaceBlobs, false)
	storage, err := d.current(ctx)
	unlock()
	if err != nil {
		return nil, err
	}
	return attachment.ReadDetailBatch(ctx, organization, refs, func(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
		return attachment.ReadArchive(ctx, storage, organization, ref)
	})
}

func (d tenantDetailStore) ReadCanonicalDetail(ctx context.Context, organization, project, key string) ([]byte, error) {
	if organization != d.allocation.ID || attachment.ValidateCanonicalDetailKey(organization, project, key) != nil {
		return nil, attachment.ErrInvalid
	}
	unlock := d.service.attachmentLocks.lockNamespace(organization, attachmentNamespaceBlobs, false)
	defer unlock()
	storage, err := d.current(ctx)
	if err != nil {
		return nil, err
	}
	return attachment.ReadCanonicalArchive(ctx, storage, organization, project, key)
}
