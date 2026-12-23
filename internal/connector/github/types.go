package github

import (
	"regexp"
	"time"
)

var (
	actionRunURLPattern = regexp.MustCompile(`/actions/runs/([0-9]+)(?:/|$)`)
)

type label struct {
	Name string `json:"name"`
}

type issueComment struct {
	ID                string  `json:"id"`
	Body              string  `json:"body"`
	URL               string  `json:"url"`
	Author            *actor  `json:"author"`
	AuthorAssociation string  `json:"authorAssociation"`
	CreatedAt         *string `json:"createdAt"`
	UpdatedAt         *string `json:"updatedAt"`
}

type actor struct {
	Login    string `json:"login"`
	Type     string `json:"type"`
	TypeName string `json:"__typename"`
}

type restIssue struct {
	ClosedAt          *time.Time     `json:"closed_at"`
	Comments          int            `json:"comments"`
	ID                int            `json:"id"`
	NodeID            string         `json:"node_id"`
	Number            int            `json:"number"`
	Title             string         `json:"title"`
	Body              *string        `json:"body"`
	State             string         `json:"state"`
	StateReason       string         `json:"state_reason"`
	HTMLURL           string         `json:"html_url"`
	CreatedAt         *time.Time     `json:"created_at"`
	UpdatedAt         *time.Time     `json:"updated_at"`
	User              *actor         `json:"user"`
	AuthorAssociation string         `json:"author_association"`
	Assignees         []restAssignee `json:"assignees"`
	Labels            []label        `json:"labels"`
	PullRequest       *struct{}      `json:"pull_request"`
}

type restIssueSearchResponse struct {
	TotalCount int         `json:"total_count"`
	Items      []restIssue `json:"items"`
}

type restAssignee struct {
	NodeID string `json:"node_id"`
	Login  string `json:"login"`
}

type restPullRequest struct {
	NodeID         string     `json:"node_id"`
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	Body           *string    `json:"body"`
	HTMLURL        string     `json:"html_url"`
	State          string     `json:"state"`
	MergeableState string     `json:"mergeable_state"`
	Draft          bool       `json:"draft"`
	Labels         []label    `json:"labels"`
	Head           restHead   `json:"head"`
	Base           restHead   `json:"base"`
	UpdatedAt      *time.Time `json:"updated_at"`
	MergedAt       *string    `json:"merged_at"`
}

type restHead struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type restCheckRuns struct {
	CheckRuns []restCheckRun `json:"check_runs"`
}

type restCheckRun struct {
	FailureDetail string         `json:"-"`
	ID            int64          `json:"id"`
	Status        string         `json:"status"`
	Conclusion    string         `json:"conclusion"`
	Name          string         `json:"name"`
	DetailsURL    string         `json:"details_url"`
	HTMLURL       string         `json:"html_url"`
	Output        checkRunOutput `json:"output"`
	CreatedAt     *time.Time     `json:"created_at"`
	StartedAt     *time.Time     `json:"started_at"`
	CompletedAt   *time.Time     `json:"completed_at"`
}

type checkRunOutput struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Text    string `json:"text"`
}

type restCommitStatus struct {
	Context   string     `json:"context"`
	State     string     `json:"state"`
	CreatedAt *time.Time `json:"created_at"`
}

type restComment struct {
	ID                int64      `json:"id"`
	NodeID            string     `json:"node_id"`
	Body              string     `json:"body"`
	HTMLURL           string     `json:"html_url"`
	User              *actor     `json:"user"`
	AuthorAssociation string     `json:"author_association"`
	CreatedAt         *time.Time `json:"created_at"`
	UpdatedAt         *time.Time `json:"updated_at"`
}
