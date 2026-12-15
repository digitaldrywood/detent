package cloudentry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/digitaldrywood/detent/internal/attachment"
)

type tenantDetailStore struct {
	service    *Service
	allocation Organization
}

func (d tenantDetailStore) current(ctx context.Context) (attachment.ArchiveStorage, error) {
	current, err := d.service.registry.OrganizationFresh(ctx, d.allocation.ID)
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
	if ref.ExecutionScoped(organization) {
		return attachment.StoreArchive(ctx, storage, organization, ref, compressed)
	}
	if err := storage.PutArchive(ctx, ref, compressed); err != nil {
		return err
	}
	return attachment.StoreArchive(ctx, storage, organization, ref, compressed)
}

func (d tenantDetailStore) referenced(ctx context.Context, key string) (bool, error) {
	status, raw, err := d.service.serviceCall(ctx, d.allocation, "/internal/v1/attachments/exists", attachment.ObjectLookup{Key: key}, nil)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, errors.New("attachment existence metadata unavailable")
	}
	var result struct {
		Exists *bool `json:"exists"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return false, err
	}
	if result.Exists == nil {
		return false, errors.New("attachment existence metadata missing")
	}
	return *result.Exists, nil
}

func (d tenantDetailStore) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	_, err := d.DeleteContentIfPresent(ctx, organization, ref)
	return err
}

func (d tenantDetailStore) DeleteContentIfPresent(ctx context.Context, organization string, ref attachment.ArchiveReference) (bool, error) {
	if organization != d.allocation.ID || ref.Validate(organization) != nil {
		return false, attachment.ErrInvalid
	}
	if err := attachment.CheckDeleteGuard(ctx); err != nil {
		return false, err
	}
	unlock := d.service.attachmentLocks.lockNamespace(organization, attachmentNamespaceBlobs, true)
	defer unlock()
	storage, err := d.current(ctx)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	exists, err := d.referenced(ctx, ref.Key)
	if err != nil {
		return false, err
	}
	if exists {
		return true, nil
	}
	_, found, err := storage.Stat(ctx, ref.Key)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if err := storage.Delete(ctx, ref.Key); err != nil {
		return false, err
	}
	return true, nil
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
