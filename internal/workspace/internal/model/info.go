package model

import (
	"errors"
	"strings"
	"time"
)

var (
	ErrMissingWorkspace       = errors.New("workspace missing")
	ErrMergeResolutionInvalid = errors.New("merge resolution is invalid")
)

type MergePrepareStatus string

const (
	MergePrepareStatusClean    MergePrepareStatus = "clean"
	MergePrepareStatusConflict MergePrepareStatus = "conflict"
	MergePrepareStatusDirty    MergePrepareStatus = "dirty"
)

const (
	WorktreeReworkBasePrefix = "refs/worktree/detent-rework-base/"
	WorktreeReworkDefaultRef = WorktreeReworkBasePrefix + "default"
	WorktreeReworkPendingRef = WorktreeReworkBasePrefix + "pending"
)

func WorktreeReworkBranchRef(branch string) string {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return WorktreeReworkDefaultRef
	}
	return WorktreeReworkBasePrefix + "refs/heads/" + branch
}

type DeliverableState struct {
	CommitsAhead       int
	Remote             string
	RemoteRef          string
	LocalHeadSHA       string
	RemoteHeadSHA      string
	RemoteBranchExists bool
}

type Info struct {
	Path              string
	Key               string
	Branch            string
	ReviewBranch      string
	PublicationBranch string
	StartHeadSHA      string
	RecoveredPhase    PhaseSource
	PhaseRemoteHead   *string
	Created           bool
}

func (i Info) PublishBranch() string {
	if i.PublicationBranch != "" {
		return i.PublicationBranch
	}
	return i.Branch
}

type PhaseSource struct {
	Branch  string
	HeadSHA string
	TreeSHA string
}

type DiffStat struct {
	Files          int       `json:"files"`
	Added          int       `json:"added"`
	Removed        int       `json:"removed"`
	Fingerprint    string    `json:"fingerprint,omitempty"`
	TreeSHA        string    `json:"tree_sha,omitempty"`
	HeadSHA        string    `json:"head_sha,omitempty"`
	HeadObservedAt time.Time `json:"head_observed_at,omitzero"`
}

func (s DiffStat) IsEmpty() bool {
	return s.Files == 0 && s.Added == 0 && s.Removed == 0 && s.Fingerprint == ""
}
