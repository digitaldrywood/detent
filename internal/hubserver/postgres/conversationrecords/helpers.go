package conversationrecords

import (
	"context"
	"strings"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/storagecatalog"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ArchiveHost interface {
	RegisterArchiveObject(ctx context.Context, object artifactstore.ArchiveObject) (artifactstore.ArchiveObject, error)
	AddArchiveOwner(ctx context.Context, owner artifactstore.ArchiveOwner) error
}

type AttachmentHost interface {
	ArchiveHost
	AccessCredential(ctx context.Context, id string) (accessstore.Credential, error)
	ArchiveBytes(ctx context.Context) (int64, error)
	LockArchiveAccounting(ctx context.Context) error
	RemoveArchiveOwner(ctx context.Context, owner artifactstore.ArchiveOwner) error
	AdjustCollaborationBytes(ctx context.Context, delta, limit int64) (billingstore.UsageResult, error)
	ArchiveBillingPresent() bool
	ExternalAttachmentObjectReferenced(ctx context.Context, key string) (bool, error)
}

type ImportHost interface {
	Transaction(ctx context.Context, organization tracker.OrganizationID, fn func(pgcore.Transaction, ArchiveHost) error) error
	PinVerifiedNeutralImport(ctx context.Context, source *neutralimport.Bundle, objects attachment.DetailStore) error
}

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func schemaFromCatalog(catalog storagecatalog.Catalog) storagecatalog.Schema {
	schema := storagecatalog.Schema{}
	for name, table := range catalog.Tables {
		name, ok := strings.CutPrefix(name, "hub/")
		if !ok {
			continue
		}
		schema[name] = make(map[string]string, len(table.Columns))
		for column, definition := range table.Columns {
			schema[name][column] = definition.Source
		}
	}
	return schema
}
