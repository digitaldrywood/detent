package accessrecords

import (
	"context"
	"database/sql"
	"strings"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/storagecatalog"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type AccessCopyImportSource struct {
	BundlePath     string
	CopyPath       string
	OrganizationID tracker.OrganizationID
	Catalog        storagecatalog.Catalog
	Objects        attachment.DetailStore
}

func ImportAccessCopy(ctx context.Context, host ImportHost, source AccessCopyImportSource) (int64, error) {
	return importAccessCopy(ctx, host, source, false)
}

func InitializeAccessCopyOrganization(ctx context.Context, host ImportHost, source AccessCopyImportSource) error {
	_, err := importAccessCopy(ctx, host, source, true)
	return err
}

func importAccessCopy(ctx context.Context, host ImportHost, source AccessCopyImportSource, organizationOnly bool) (int64, error) {
	if source.CopyPath != "" {
		return 0, neutralimport.ErrInvalid
	}
	if source.BundlePath == "" || source.OrganizationID == "" || source.Objects == nil {
		return 0, ErrAccessImport
	}
	if err := source.Catalog.Validate(); err != nil {
		return 0, err
	}
	schema := storagecatalog.Schema{}
	for name, table := range source.Catalog.Tables {
		name, ok := strings.CutPrefix(name, "hub/")
		if !ok {
			continue
		}
		schema[name] = make(map[string]string, len(table.Columns))
		for column, definition := range table.Columns {
			schema[name][column] = definition.Source
		}
	}
	var processed int64
	run := func(input AccessImportSource) error {
		input.Catalog = source.Catalog
		input.Source = storagecatalog.Source{Schema: "hub_copy", Store: "hub", CatalogVersion: source.Catalog.Version, OrganizationID: string(source.OrganizationID)}
		input.Schema, input.Objects = schema, source.Objects
		importer, err := NewAccessImporter(ctx, host, input)
		if err != nil {
			return err
		}

		if err := importer.pinNeutralAccessSource(ctx); err != nil {
			return err
		}

		if organizationOnly {
			checkpoint, err := importer.start(ctx)
			if err != nil {
				return err
			}
			if checkpoint.stage > 0 {
				return nil
			}
		}
		for {
			progress, err := importer.Step(ctx, AccessImportLimit)
			if err != nil {
				return err
			}
			processed = progress.Processed
			if progress.Done || organizationOnly {
				return nil
			}
		}
	}

	err := neutralimport.Read(ctx, source.BundlePath, source.OrganizationID, func(bundle *neutralimport.Bundle) error {
		return run(AccessImportSource{neutral: bundle, SnapshotID: bundle.Identity().SourceSHA256})
	})
	return processed, err
}

func (i *AccessImporter) sourceCollation() string {
	return `"C"`
}

func (i *AccessImporter) querySource(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return i.source.DB.QueryContext(ctx, query, args...)
}
