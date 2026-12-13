package conversations

import (
	"bytes"
	"context"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
)

type ArchiveStore struct {
	Call entryauthority.ContentHandler
}

func (s ArchiveStore) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	if err := s.PublishContentReference(ctx, organization, ref, content); err != nil {
		return ref, err
	}
	return ref, nil
}

func (s ArchiveStore) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	prepared, compressed, err := attachment.PrepareArchive(organization, ref.SchemaVersion, bytes.NewReader(content))
	if err != nil {
		return err
	}
	if prepared.SHA256 != ref.SHA256 || prepared.CompressedSize != ref.CompressedSize || prepared.UncompressedSize != ref.UncompressedSize || prepared.Codec != ref.Codec || prepared.Kind != ref.Kind || prepared.Retention != ref.Retention {
		return attachment.ErrInvalid
	}
	if stored, err := s.ReadContent(ctx, organization, ref); err == nil && bytes.Equal(stored, content) {
		return nil
	}
	if _, err := s.Call(ctx, entryauthority.ContentRequest{Organization: organization, Reference: ref, Data: compressed, Write: true}); err != nil {
		return err
	}
	stored, err := s.ReadContent(ctx, organization, ref)
	if err != nil {
		return err
	}
	if !bytes.Equal(stored, content) {
		return artifact.ErrIntegrity
	}
	return nil
}

func (s ArchiveStore) ReadContent(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	content := &hubcontent.ChangeContent{Call: s.Call, ReadOrganization: organization}
	if prior, ok := ctx.Value(hubcontent.ChangeContentKey{}).(*hubcontent.ChangeContent); ok && prior.ReadOrganization != "" {
		if prior.ReadOrganization != organization {
			return nil, artifact.ErrIntegrity
		}
		content.ReadOrganization, content.ReadReference = prior.ReadOrganization, prior.ReadReference
	}
	ctx = context.WithValue(ctx, hubcontent.ChangeContentKey{}, content)
	return hubcontent.ReadChangeContent(ctx, organization, ref)
}

func (s ArchiveStore) DeleteContent(ctx context.Context, organization string, ref attachment.ArchiveReference) error {
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	if err := attachment.CheckDeleteGuard(ctx); err != nil {
		return err
	}
	_, err := s.Call(ctx, entryauthority.ContentRequest{Organization: organization, Reference: ref, Delete: true})
	return err
}
