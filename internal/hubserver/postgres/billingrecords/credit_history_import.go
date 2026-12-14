package billingrecords

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/conversationrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/storagecatalog"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const creditHistoryImportPageSize = 100

var errUnsupportedCreditHistory = errors.New("credit history contains unsupported period or purchase rows")

type CreditHistoryImportSource struct {
	BundlePath string
	neutral    *neutralimport.Bundle
	CopyPath   string
	Catalog    storagecatalog.Catalog
	Source     storagecatalog.Source
	Schema     storagecatalog.Schema
	Objects    attachment.DetailStore
}

type CreditHistoryImportResult struct {
	Accounts     int64
	Packs        int64
	Transactions int64
}

type creditHistoryImportTable struct {
	name string
	keys []string
}

type creditHistorySourceRow struct {
	position int64
	id       int64
	cells    map[string]storagecatalog.Cell
	value    map[string]storagecatalog.Value
}

var creditHistoryImportTables = []creditHistoryImportTable{
	{name: "ai_credit_accounts", keys: []string{"organization_id", "mode"}},
	{name: "ai_credit_packs", keys: []string{"price_id", "mode"}},
	{name: "ai_credit_transactions", keys: []string{"id"}},
}

func ImportCreditHistory(ctx context.Context, host ImportHost, source CreditHistoryImportSource) (CreditHistoryImportResult, error) {
	if source.CopyPath != "" {
		return CreditHistoryImportResult{}, neutralimport.ErrInvalid
	}

	var result CreditHistoryImportResult
	if source.BundlePath == "" || source.Objects == nil || source.Source.Store != "hub" || strings.TrimSpace(source.Source.OrganizationID) != source.Source.OrganizationID || source.Source.OrganizationID == "" {
		return result, errors.New("invalid credit history import source")
	}
	if source.Schema == nil {
		source.Schema = SchemaFromCatalog(source.Catalog)
	}
	source.Source.Schema = "hub_copy"
	if _, err := source.Catalog.Bind(source.Source, source.Schema); err != nil {
		return result, err
	}
	organization := tracker.OrganizationID(source.Source.OrganizationID)
	catalogDigest, err := conversationrecords.CatalogDigest(source.Catalog, source.Schema)
	if err != nil {
		return result, err
	}
	completed := false
	snapshotID := ""

	err = neutralimport.Read(ctx, source.BundlePath, organization, func(bundle *neutralimport.Bundle) error {
		source.neutral = bundle
		snapshotID = bundle.Identity().SourceSHA256
		if err := validateNeutralCreditHistory(ctx, source); err != nil {
			return err
		}
		if err := host.PinVerifiedNeutralImport(ctx, bundle, source.Objects); err != nil {
			return err
		}
		var err error
		completed, result, err = beginCreditHistoryImport(ctx, host, organization, source.Source.Schema, snapshotID, catalogDigest)
		if err != nil || completed {
			return err
		}
		return importCreditHistoryCopy(ctx, host, snapshotID, source, organization, &result)
	})

	if err != nil || completed {
		return result, err
	}
	if err := advanceCreditTransactionSequence(ctx, host, organization); err != nil {
		return result, err
	}
	if err := completeCreditHistoryImport(ctx, host, organization, source.Source.Schema, snapshotID, catalogDigest, result); err != nil {
		return result, err
	}
	return result, nil
}

func beginCreditHistoryImport(ctx context.Context, host ImportHost, organization tracker.OrganizationID, sourceSchema, snapshotID, catalogDigest string) (bool, CreditHistoryImportResult, error) {
	var completed bool
	var result CreditHistoryImportResult
	err := host.Transaction(ctx, organization, false, func(tx pgcore.Transaction, _ CostImportSessionHost) error {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO credit_history_imports(organization_id,source_schema,snapshot_id,catalog_digest) VALUES($1,$2,$3,$4) ON CONFLICT(organization_id) DO NOTHING`, organization, sourceSchema, snapshotID, catalogDigest); err != nil {
			return pgcore.MapError(ctx, err)
		}
		var storedSchema, storedSnapshot, storedCatalog string
		err := tx.DB.QueryRow(ctx, `SELECT source_schema,snapshot_id,catalog_digest,completed,account_rows,pack_rows,transaction_rows FROM credit_history_imports WHERE organization_id=$1`, organization).Scan(&storedSchema, &storedSnapshot, &storedCatalog, &completed, &result.Accounts, &result.Packs, &result.Transactions)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
		if storedSchema != sourceSchema || storedSnapshot != snapshotID || storedCatalog != catalogDigest {
			return mutation.ErrConflict
		}
		return nil
	})
	return completed, result, err
}

func completeCreditHistoryImport(ctx context.Context, host ImportHost, organization tracker.OrganizationID, sourceSchema, snapshotID, catalogDigest string, result CreditHistoryImportResult) error {
	return host.Transaction(ctx, organization, false, func(tx pgcore.Transaction, _ CostImportSessionHost) error {
		written, err := tx.DB.Exec(ctx, `UPDATE credit_history_imports SET completed=true,account_rows=$5,pack_rows=$6,transaction_rows=$7 WHERE organization_id=$1 AND source_schema=$2 AND snapshot_id=$3 AND catalog_digest=$4 AND (NOT completed OR (account_rows=$5 AND pack_rows=$6 AND transaction_rows=$7))`, organization, sourceSchema, snapshotID, catalogDigest, result.Accounts, result.Packs, result.Transactions)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
		count := written.RowsAffected()
		if count != 1 {
			return mutation.ErrConflict
		}
		return nil
	})
}

func importCreditHistoryCopy(ctx context.Context, host ImportHost, copyHash string, source CreditHistoryImportSource, organization tracker.OrganizationID, result *CreditHistoryImportResult) error {
	binding, err := source.Catalog.Bind(source.Source, source.Schema)
	if err != nil {
		return err
	}
	for _, table := range creditHistoryImportTables {
		var after int64
		for {
			var page []creditHistorySourceRow
			var err error

			page, err = readNeutralCreditHistoryPage(ctx, source, binding, table, after)

			if err != nil {
				return fmt.Errorf("read %s import page: %w", table.name, err)
			}
			if len(page) == 0 {
				break
			}
			for _, row := range page {
				var reason billingstore.AuditReference
				if table.name == "ai_credit_transactions" {
					reasonCell := row.cells["reason"]
					if reasonCell.Null || reasonCell.Encoding != "utf8" {
						return storagecatalog.ErrValue
					}
					if len(reasonCell.Data) != 0 {
						reason, err = prepareCreditHistoryReason(ctx, source.Objects, organization, string(reasonCell.Data))
						if err != nil {
							return fmt.Errorf("prepare credit reason row %d: %w", row.id, err)
						}
					}
				}
				if err := importCreditHistoryRow(ctx, host, organization, copyHash, table.name, row, reason); err != nil {
					return fmt.Errorf("write %s import row %d: %w", table.name, row.id, err)
				}
				*creditHistoryCount(result, table.name)++

				after = row.position

			}
		}
	}
	return nil
}

func creditHistoryCount(result *CreditHistoryImportResult, table string) *int64 {
	switch table {
	case "ai_credit_accounts":
		return &result.Accounts
	case "ai_credit_packs":
		return &result.Packs
	default:
		return &result.Transactions
	}
}

func importCreditHistoryRow(ctx context.Context, host ImportHost, organization tracker.OrganizationID, copyHash, table string, row creditHistorySourceRow, reason billingstore.AuditReference) error {
	encoded, err := json.Marshal(struct {
		Snapshot string
		Table    string
		Row      int64
		Cells    map[string]storagecatalog.Cell
		Reason   billingstore.AuditReference
	}{copyHash, table, row.id, row.cells, reason})
	if err != nil {
		return err
	}
	digest := sha256.Sum256(encoded)
	requestHash := hex.EncodeToString(digest[:])
	createdAt := time.Unix(0, 0).UTC()
	if value, ok := row.value["recorded_at"]; ok {
		createdAt = time.UnixMicro(value.Integer).UTC()
	}
	return host.Transaction(ctx, organization, false, func(tx pgcore.Transaction, _ CostImportSessionHost) error {
		var previousSnapshot, previousHash string
		err := tx.DB.QueryRow(ctx, `SELECT snapshot_id,request_hash FROM credit_history_import_rows WHERE organization_id=$1 AND source_table=$2 AND source_row_id=$3`, organization, table, row.id).Scan(&previousSnapshot, &previousHash)
		if err == nil {
			if previousSnapshot != copyHash || previousHash != requestHash {
				return mutation.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return pgcore.MapError(ctx, err)
		}
		switch table {
		case "ai_credit_accounts":
			account := billingstore.CreditAccount{OrganizationID: organization, Mode: row.value["mode"].Text, BalanceMicros: row.value["balance_micros"].Integer, AutoEnabled: row.value["auto_enabled"].Boolean, ThresholdCents: row.value["threshold_cents"].Integer, PriceID: row.value["price_id"].Text, PaymentMethod: row.value["payment_method"].Text, Failure: row.value["failure"].Text}
			if err := CreateBillingCreditAccount(ctx, tx, account); err != nil {
				return err
			}
		case "ai_credit_packs":
			pack := billingstore.CreditPack{OrganizationID: organization, PriceID: row.value["price_id"].Text, Mode: row.value["mode"].Text, USDCents: row.value["usd_cents"].Integer}
			if err := CreateCreditPack(ctx, tx, pack); err != nil {
				return err
			}
		case "ai_credit_transactions":
			id := row.value["id"].Integer
			micros, err := strconv.ParseInt(string(row.cells["recorded_at"].Data), 10, 64)
			if row.cells["recorded_at"].Null || err != nil {
				return storagecatalog.ErrValue
			}
			recordedAt := time.UnixMicro(micros).UTC()
			if recordedAt.Year() < 1 || recordedAt.Year() > 9999 || id != row.id {
				return storagecatalog.ErrValue
			}
			if err := validateCreditKind(row.value["kind"].Text); err != nil {
				return err
			}
			if _, err := tx.DB.Exec(ctx, `INSERT INTO ai_credit_transactions(organization_id,id,mode,source,amount_micros,included_amount_micros,kind,actor,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, organization, id, row.value["mode"].Text, row.value["source"].Text, row.value["amount_micros"].Integer, row.value["included_amount_micros"].Integer, row.value["kind"].Text, row.value["actor"].Text, recordedAt); err != nil {
				return pgcore.MapError(ctx, err)
			}
			if reason.Key != "" {
				if reason.ArchiveReference().Validate(string(organization)) != nil {
					return billingstore.ErrInvalidAmount
				}
				if _, err := tx.DB.Exec(ctx, `INSERT INTO ai_credit_reason_references(organization_id,mode,source,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, organization, row.value["mode"].Text, row.value["source"].Text, reason.BindingID, reason.CustomerOwned, reason.Key, reason.SHA256, reason.CompressedBytes, reason.ContentBytes, reason.Codec, reason.FormatVersion, reason.Kind, reason.Retention); err != nil {
					return pgcore.MapError(ctx, err)
				}
			}
		default:
			return storagecatalog.ErrUnmapped
		}
		_, err = tx.DB.Exec(ctx, `INSERT INTO credit_history_import_rows(organization_id,snapshot_id,source_table,source_row_id,request_hash,created_at) VALUES($1,$2,$3,$4,$5,$6)`, organization, copyHash, table, row.id, requestHash, createdAt)
		return pgcore.MapError(ctx, err)
	})
}

func validateCreditKind(kind string) error {
	if !slices.Contains([]string{"purchase", "auto_fund", "usage", "complimentary"}, kind) {
		return storagecatalog.ErrValue
	}
	return nil
}

func prepareCreditHistoryReason(ctx context.Context, objects attachment.DetailStore, organization tracker.OrganizationID, reason string) (billingstore.AuditReference, error) {
	if !utf8.ValidString(reason) || strings.IndexByte(reason, 0) >= 0 || len(reason) > attachment.MaxArchiveBytes {
		return billingstore.AuditReference{}, storagecatalog.ErrValue
	}
	raw, err := json.Marshal(struct {
		Reason string `json:"reason"`
	}{Reason: reason})
	if err != nil || len(raw) > attachment.MaxArchiveBytes {
		return billingstore.AuditReference{}, errors.Join(storagecatalog.ErrValue, err)
	}
	reference, err := objects.StoreDetail(ctx, string(organization), raw)
	if err != nil || reference.Validate(string(organization)) != nil || reference.BindingID != "" || reference.CustomerOwned || reference.SchemaVersion != 1 {
		return billingstore.AuditReference{}, errors.Join(attachment.ErrInvalid, err)
	}
	stored, err := objects.ReadDetail(ctx, string(organization), reference)
	if err != nil || !bytes.Equal(stored, raw) {
		return billingstore.AuditReference{}, errors.Join(attachment.ErrInvalid, err)
	}
	return billingstore.AuditReferenceFromArchive(reference), nil
}

func advanceCreditTransactionSequence(ctx context.Context, host ImportHost, organization tracker.OrganizationID) error {
	return host.Transaction(ctx, organization, false, func(tx pgcore.Transaction, _ CostImportSessionHost) error {
		_, err := tx.DB.Exec(ctx, `SELECT advance_imported_credit_transaction_id(COALESCE((SELECT max(id) FROM ai_credit_transactions),0))`)
		return pgcore.MapError(ctx, err)
	})
}
