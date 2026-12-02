package model

import "errors"

var (
	ErrMissingWorkspace       = errors.New("workspace missing")
	ErrMergeResolutionInvalid = errors.New("merge resolution is invalid")
)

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
