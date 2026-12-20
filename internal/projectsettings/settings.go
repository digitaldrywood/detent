package projectsettings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrConflict = errors.New("settings revision changed")
var ErrInvalid = errors.New("invalid settings")

type Content struct {
	Revision                 tracker.Revision `json:"revision,string"`
	RequireVisualAttachments bool             `json:"require_visual_attachments"`
}

type ContentChange struct {
	ExpectedRevision         tracker.Revision `json:"expected_revision,string"`
	RequireVisualAttachments bool             `json:"require_visual_attachments"`
}

func ReadContent(ctx context.Context, db Queryer, organization tracker.OrganizationID, project tracker.ProjectID) (Content, error) {
	var value Content
	err := db.QueryRowContext(ctx, "SELECT content_settings_revision, require_visual_attachments FROM projects WHERE organization_id=? AND id=?", organization, project).Scan(&value.Revision, &value.RequireVisualAttachments)
	return value, err
}

func UpdateContent(ctx context.Context, tx *sql.Tx, organization tracker.OrganizationID, project tracker.ProjectID, change ContentChange) (Content, error) {
	current, err := ReadContent(ctx, tx, organization, project)
	if err != nil {
		return current, err
	}
	if current.Revision != change.ExpectedRevision {
		return current, ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET require_visual_attachments=?, content_settings_revision=content_settings_revision+1 WHERE organization_id=? AND id=?", change.RequireVisualAttachments, organization, project); err != nil {
		return current, err
	}
	return ReadContent(ctx, tx, organization, project)
}

type Queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type Rank struct {
	Revision   int64               `json:"revision"`
	ProjectIDs []tracker.ProjectID `json:"project_ids"`
}

type RankChange struct {
	ExpectedRevision int64               `json:"expected_revision"`
	ProjectIDs       []tracker.ProjectID `json:"project_ids"`
}

func ReadRank(ctx context.Context, db Queryer, organization tracker.OrganizationID) (Rank, error) {
	return readRank(ctx, db, organization, false)
}

func ReadActiveRank(ctx context.Context, db Queryer, organization tracker.OrganizationID) (Rank, error) {
	return readRank(ctx, db, organization, true)
}

func readRank(ctx context.Context, db Queryer, organization tracker.OrganizationID, activeOnly bool) (Rank, error) {
	value := Rank{ProjectIDs: []tracker.ProjectID{}}
	if err := db.QueryRowContext(ctx, "SELECT scheduling_revision FROM organizations WHERE id = ?", organization).Scan(&value.Revision); err != nil {
		return value, err
	}
	query := "SELECT id FROM projects WHERE organization_id = ?"
	if activeOnly {
		query += " AND deleted_at IS NULL"
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY scheduling_rank, created_at, id", organization)
	if err != nil {
		return value, err
	}
	defer rows.Close()
	for rows.Next() {
		var id tracker.ProjectID
		if err := rows.Scan(&id); err != nil {
			return value, err
		}
		value.ProjectIDs = append(value.ProjectIDs, id)
	}
	return value, rows.Err()
}

func UpdateRank(ctx context.Context, tx *sql.Tx, organization tracker.OrganizationID, change RankChange) (Rank, error) {
	return updateRank(ctx, tx, organization, change, false, nil)
}

func UpdateActiveRank(ctx context.Context, tx *sql.Tx, organization tracker.OrganizationID, change RankChange, readable []tracker.ProjectID) (Rank, error) {
	return updateRank(ctx, tx, organization, change, true, readable)
}

func updateRank(ctx context.Context, tx *sql.Tx, organization tracker.OrganizationID, change RankChange, activeOnly bool, readable []tracker.ProjectID) (Rank, error) {
	current, err := readRank(ctx, tx, organization, activeOnly)
	if err != nil {
		return current, err
	}
	if current.Revision != change.ExpectedRevision {
		return current, ErrConflict
	}
	if !activeOnly {
		readable = current.ProjectIDs
	}
	if len(change.ProjectIDs) != len(readable) {
		return current, ErrInvalid
	}
	allowed := make(map[tracker.ProjectID]bool, len(readable))
	for _, id := range readable {
		allowed[id] = true
	}
	seen := make(map[tracker.ProjectID]bool, len(readable))
	for _, id := range change.ProjectIDs {
		if !allowed[id] || seen[id] {
			return current, ErrInvalid
		}
		seen[id] = true
	}
	merged := append([]tracker.ProjectID(nil), current.ProjectIDs...)
	next := 0
	for i, id := range merged {
		if allowed[id] {
			merged[i] = change.ProjectIDs[next]
			next++
		}
	}
	if next != len(readable) {
		return current, ErrInvalid
	}
	for rank, id := range merged {
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET scheduling_rank = ? WHERE organization_id = ? AND id = ?", rank, organization, id); err != nil {
			return current, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE organizations SET scheduling_revision = scheduling_revision + 1 WHERE id = ?", organization); err != nil {
		return current, err
	}
	return readRank(ctx, tx, organization, activeOnly)
}

type ModelSelection struct {
	Revision   tracker.Revision       `json:"revision,string"`
	Selection  *config.ModelSelection `json:"selection"`
	Effective  config.ModelSelection  `json:"effective"`
	Configured bool                   `json:"-"`
}

type ModelSelectionChange struct {
	ExpectedRevision tracker.Revision       `json:"expected_revision,string"`
	Selection        *config.ModelSelection `json:"selection"`
}

func ReadModelSelection(ctx context.Context, db Queryer, organization tracker.OrganizationID, project tracker.ProjectID) (ModelSelection, error) {
	var result ModelSelection
	var raw string
	var org config.ModelSelection
	if err := db.QueryRowContext(ctx, "SELECT model_selection_json, model_selection_revision FROM organizations WHERE id=?", organization).Scan(&raw, &result.Revision); err != nil {
		return result, err
	}
	if err := json.Unmarshal([]byte(raw), &org); err != nil {
		return result, err
	}
	result.Selection = &org
	var override config.ModelSelection
	if project != "" {
		var raw sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT model_selection_json, model_selection_revision FROM projects WHERE organization_id=? AND id=?", organization, project).Scan(&raw, &result.Revision); err != nil {
			return result, err
		}
		result.Selection = nil
		if raw.Valid {
			if err := json.Unmarshal([]byte(raw.String), &override); err != nil {
				return result, err
			}
			result.Selection = &override
		}
	}
	result.Effective = config.ResolveCloudModelSelection(org, override)
	return result, nil
}

func UpdateModelSelection(ctx context.Context, tx *sql.Tx, organization tracker.OrganizationID, project tracker.ProjectID, change ModelSelectionChange) (ModelSelection, error) {
	current, err := ReadModelSelection(ctx, tx, organization, project)
	if err != nil {
		return current, err
	}
	if current.Revision != change.ExpectedRevision {
		return current, ErrConflict
	}
	if project == "" && change.Selection == nil {
		return current, ErrInvalid
	}
	var raw any
	if change.Selection != nil {
		encoded, err := json.Marshal(change.Selection)
		if err != nil {
			return current, err
		}
		raw = string(encoded)
	}
	if project == "" {
		_, err = tx.ExecContext(ctx, "UPDATE organizations SET model_selection_json=?, model_selection_revision=model_selection_revision+1 WHERE id=?", raw, organization)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE projects SET model_selection_json=?, model_selection_revision=model_selection_revision+1 WHERE organization_id=? AND id=?", raw, organization, project)
	}
	if err != nil {
		return current, err
	}
	saved, err := ReadModelSelection(ctx, tx, organization, project)
	if err != nil {
		return current, err
	}
	if problems := saved.Effective.Validate(); len(problems) > 0 {
		return current, errors.Join(ErrInvalid, errors.New(strings.Join(problems, "; ")))
	}
	return saved, nil
}
