package projectsettings

import (
	"errors"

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

type Rank struct {
	Revision   int64               `json:"revision"`
	ProjectIDs []tracker.ProjectID `json:"project_ids"`
}

type RankChange struct {
	ExpectedRevision int64               `json:"expected_revision"`
	ProjectIDs       []tracker.ProjectID `json:"project_ids"`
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
