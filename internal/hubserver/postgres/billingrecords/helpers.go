package billingrecords

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/storagecatalog"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const costPeriodLayout = "2006-01-02T15:04:05.000000000Z"

type BudgetHost interface {
	LockAccessOrganization(ctx context.Context) error
	ProjectExists(ctx context.Context, id tracker.ProjectID) error
}

type CostImportSessionHost interface {
	ProjectExists(ctx context.Context, id tracker.ProjectID) error
	RefreshReportUsage(ctx context.Context, records []billingstore.CostObservation) error
}

type ImportHost interface {
	Transaction(ctx context.Context, organization tracker.OrganizationID, readOnly bool, fn func(pgcore.Transaction, CostImportSessionHost) error) error
	PinVerifiedNeutralImport(ctx context.Context, source *neutralimport.Bundle, objects attachment.DetailStore) error
}

type CollaborationState struct {
	Locked bool
	Used   int64
}

func costIdentity(values ...string) string {
	var raw []byte
	for _, value := range values {
		raw = strconv.AppendInt(raw, int64(len(value)), 10)
		raw = append(raw, ':')
		raw = append(raw, value...)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func optionalTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func recordTime(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return value.UTC().Truncate(time.Microsecond)
}

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func SchemaFromCatalog(catalog storagecatalog.Catalog) storagecatalog.Schema {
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
