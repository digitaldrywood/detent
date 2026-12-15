package cloudentry

import (
	"context"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/entryauthority"
)

func (s *Service) tenantContent(ctx context.Context, organization Organization, request entryauthority.ContentRequest) ([]byte, error) {
	if request.Organization != organization.ID || (request.Write && (request.Delete || request.DeleteIfPresent)) || (request.DeleteIfPresent && !request.Delete) || request.Reference.Validate(organization.ID) != nil {
		return nil, attachment.ErrInvalid
	}
	unlock := s.attachmentLocks.lockNamespace(organization.ID, attachmentNamespaceBlobs, request.Delete)
	current, err := s.readyOrganizationFresh(ctx, organization.ID)
	if err != nil || current.Generation != organization.Generation {
		unlock()
		return nil, attachment.ErrInvalid
	}
	storage, err := s.archiveStorageForReference(ctx, organization.ID, request.Reference)
	if err != nil {
		unlock()
		return nil, err
	}
	if request.Delete {
		defer unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if request.DeleteIfPresent {
			_, found, err := storage.Stat(ctx, request.Reference.Key)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, nil
			}
			if err := storage.Delete(ctx, request.Reference.Key); err != nil {
				return nil, err
			}
			return []byte{1}, nil
		}
		return nil, storage.Delete(ctx, request.Reference.Key)
	}
	if request.Write {
		defer unlock()
		return nil, attachment.StoreArchive(ctx, storage, organization.ID, request.Reference, request.Data)
	}
	unlock()
	return attachment.ReadArchiveObject(ctx, storage, organization.ID, request.Reference)
}
