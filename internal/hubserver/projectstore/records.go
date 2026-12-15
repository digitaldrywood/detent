package projectstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/onboarding"
	"github.com/digitaldrywood/detent/internal/projecticon"
	"github.com/digitaldrywood/detent/internal/readableurl"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrActiveWork = errors.New("project has active work")
var ErrStateInUse = errors.New("workflow states are used by work items")
var ErrInvalidOnboardingProgress = errors.New("project onboarding progress is invalid")

type Settings struct {
	Icon                      projecticon.Icon
	OrganizationID            tracker.OrganizationID
	ProjectID                 tracker.ProjectID
	Revision                  int64
	Intake                    string
	Projection                string
	RepositoryEnabled         bool
	Repository                string
	CheckoutRepository        string
	AgingEnabled              bool
	DuplicateChallenge        bool
	ArchiveCompletedAfterDays *int64
	ArchiveCancelledAfterDays *int64
	WorkflowKey               string
	WorkflowSHA256            string
	WorkflowBytes             int64
	WorkflowContentBytes      int64
	RequireVisualAttachments  bool
	ModelRevision             int64
	ModelKey                  string
	ModelSHA256               string
	ModelBytes                int64
	ModelContentBytes         int64
	Paused                    bool
	PauseReason               string
	PausedAt                  *time.Time
	PauseExitAt               *time.Time
	PauseExitIssueID          tracker.NativeWorkItemID
	PauseExitIssueTerminal    bool
}

type Pause struct {
	Paused    bool
	Reason    string
	PausedAt  *time.Time
	ExitAt    *time.Time
	ExitIssue tracker.NativeWorkItemID
}

type ExpirePausesResult struct {
	Unpaused []tracker.ProjectID
	Next     tracker.ProjectID
	Examined int
}

func (s Settings) PauseActive(now time.Time) bool {
	if !s.Paused {
		return false
	}
	if s.PauseExitAt != nil && !now.Before(*s.PauseExitAt) {
		return false
	}
	if s.PauseExitIssueID != "" && s.PauseExitIssueTerminal {
		return false
	}
	return true
}

func (s Settings) EffectivePause(now time.Time) Pause {
	if !s.PauseActive(now) {
		return Pause{}
	}
	return Pause{
		Paused:    true,
		Reason:    s.PauseReason,
		PausedAt:  s.PausedAt,
		ExitAt:    s.PauseExitAt,
		ExitIssue: s.PauseExitIssueID,
	}
}

type Route struct {
	Profile          string
	ProjectSlug      string
	OrganizationSlug string
}

type Version struct {
	Slug                    string
	SettingsRevision        int64
	ContentSettingsRevision int64
	ModelRevision           int64
}

type Metadata struct {
	Core     corestore.Project
	Settings Settings
}

type Record struct {
	Page     *Page
	Core     corestore.Project
	Settings Settings
	States   []tracker.NativeState
}

type Reader interface {
	ProjectLatestAttemptStatus(context.Context, tracker.ProjectID) (string, error)
	ProjectOnboardingProgress(context.Context, tracker.ProjectID) (onboarding.Progress, error)
	ProjectAllowanceUsage(context.Context, int64) (int64, error)
	ProjectMetadata(context.Context, tracker.ProjectID) (Metadata, error)
	ProjectRoute(context.Context, tracker.ProjectID) (Route, error)
	ProjectVersion(context.Context, tracker.ProjectID) (Version, error)
	ProjectRecord(context.Context, tracker.ProjectID) (Record, error)
	ProjectAddressBySlug(context.Context, string) (tracker.ProjectID, string, error)
	ProjectBySlug(context.Context, string) (Record, error)
	ProjectIDByName(context.Context, string) (tracker.ProjectID, error)
	ProjectSlugOwner(context.Context, string) (tracker.ProjectID, error)
}

type GitHubRepositoryBinding struct {
	ProjectID          tracker.ProjectID
	Repository         string
	CheckoutRepository string
}

type GitHubRepositoryBindingsPageReader interface {
	GitHubRepositoryBindings(context.Context, tracker.ProjectID, int) ([]GitHubRepositoryBinding, error)
}

type Writer interface {
	Reader
	SaveProjectOnboardingProgress(context.Context, tracker.ProjectID, onboarding.Progress, tracker.Revision) error
	InitializeProjectAccess(context.Context, tracker.ProjectID, string) error
	CreateProjectRecord(context.Context, Record) (Record, error)
	UpdateProjectRecord(context.Context, Record) (Record, error)
	RetireProject(context.Context, tracker.ProjectID, int64, time.Time) error
	UpdateProjectIcon(context.Context, tracker.ProjectID, int64, projecticon.Icon) error
	UpdateProjectContent(context.Context, tracker.ProjectID, int64, bool) error
	UpdateProjectModel(context.Context, Settings) error
	SetProjectPause(context.Context, tracker.ProjectID, Pause) error
	ClearProjectPause(context.Context, tracker.ProjectID) error
	ExpireProjectPauses(context.Context, time.Time, tracker.ProjectID, int) (ExpirePausesResult, error)
	RequireProjectIdle(context.Context, tracker.ProjectID, time.Time) error
	UpdateProjectSlug(context.Context, tracker.ProjectID, string, string) error
}

func Slug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	value := strings.Trim(b.String(), "-")
	if len(value) > 60 {
		value = strings.TrimRight(value[:60], "-")
	}
	if value == "" {
		value = "project"
	}
	if readableurl.Validate(value) != nil {
		value += "-project"
	}
	return value
}

func CollisionSlug(base string, id tracker.ProjectID) string {
	digest := sha256.Sum256([]byte(id))
	return base + "-" + hex.EncodeToString(digest[:6])
}

func TriageStates(states []tracker.NativeState) []tracker.NativeState {
	triage := tracker.NativeState{Name: "Triage", Transitions: []string{}}
	result := make([]tracker.NativeState, 0, len(states)+1)
	for _, state := range states {
		if state.Name == "Triage" {
			triage.Transitions = append(triage.Transitions, state.Transitions...)
			continue
		}
		if state.Transitions == nil {
			state.Transitions = []string{}
		}
		result = append(result, state)
	}
	for _, state := range result {
		if slices.Contains([]string{"Backlog", "Todo", "Cancelled"}, state.Name) && !slices.Contains(triage.Transitions, state.Name) {
			triage.Transitions = append(triage.Transitions, state.Name)
		}
	}
	if len(triage.Transitions) == 0 {
		for _, state := range result {
			if !state.OperatorOnly && (len(triage.Transitions) == 0 || !state.Terminal) {
				triage.Transitions = []string{state.Name}
				if !state.Terminal {
					break
				}
			}
		}
	}
	return append([]tracker.NativeState{triage}, result...)
}

func HistoricalHostedStates(states []tracker.NativeState) []tracker.NativeState {
	for _, upgrade := range []struct{ before, after []tracker.NativeState }{
		{before: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Done"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, after: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}},
		{before: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, after: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress", "Merging"}}, {Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Human Review", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}},
		{before: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress", "Merging"}}, {Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Human Review", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, after: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Merging", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress", "Merging"}}, {Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Human Review", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}},
		{before: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Merging", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress", "Merging"}}, {Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Human Review", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}, after: []tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}}, {Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Blocked", "Human Review", "Merging", "Done"}}, {Name: "Blocked", Transitions: []string{"Todo", "In Progress", "Done"}}, {Name: "Human Review", Transitions: []string{"Done", "In Progress", "Blocked", "Merging"}}, {Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Blocked", "Human Review", "In Progress"}}, {Name: "Done", Terminal: true, Transitions: []string{"Todo"}}}},
	} {
		if reflect.DeepEqual(states, upgrade.before) {
			states = upgrade.after
		}
	}
	return states
}
