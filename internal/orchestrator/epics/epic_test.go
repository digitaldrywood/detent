package epics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
)

func TestEpicIssueDetection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		issue connector.Issue
		want  bool
	}{
		{
			name:  "epic label",
			issue: epicTestIssue("issue-label", "Todo", false, "Release", []string{"enhancement", "Epic"}, ""),
			want:  true,
		},
		{
			name:  "title prefix alone",
			issue: epicTestIssue("issue-title", "Todo", false, " epic: Release readiness ", nil, ""),
			want:  false,
		},
		{
			name:  "non epic",
			issue: epicTestIssue("issue-feature", "Todo", false, "Release readiness", []string{"enhancement"}, ""),
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := IsEpic(tt.issue); got != tt.want {
				t.Fatalf("IsEpic() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEpicChildRefs(t *testing.T) {
	t.Parallel()

	issue := epicTestIssue("epic", "Todo", false, "Epic: Release", nil, strings.Join([]string{
		"- [ ] #251",
		"- [x] https://github.com/digitaldrywood/detent/issues/252",
		"Depends on: #253 digitaldrywood/detent#253",
		"Blocked by #256",
		"depends-on digitaldrywood/detent#257",
	}, "\n"))
	issue.BlockedBy = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#254"}}
	issue.ChildIssues = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#255"}}

	got := ChildRefs(issue)
	want := []connector.BlockedRef{
		{Identifier: "digitaldrywood/detent#251"},
		{Identifier: "digitaldrywood/detent#252"},
		{Identifier: "digitaldrywood/detent#253"},
		{Identifier: "digitaldrywood/detent#256"},
		{Identifier: "digitaldrywood/detent#257"},
		{Identifier: "digitaldrywood/detent#254"},
		{Identifier: "digitaldrywood/detent#255"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ChildRefs() = %#v, want %#v", got, want)
	}
}

func TestCloseCompletedEpics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		candidates   []connector.Issue
		stateIssues  []connector.Issue
		resolved     []connector.Issue
		linked       map[string][]connector.BlockedRef
		closeErr     error
		wantUpdates  []epicStateUpdate
		wantClosed   []string
		wantComments []string
		wantReads    [][]string
		transition   bool
	}{
		{
			name: "completed active epic is commented closed and moved to done",
			candidates: []connector.Issue{
				epicTestIssue("epic-258", "Todo", false, "Epic: Release readiness", []string{"epic"}, "- [ ] #251\n- [ ] #252"),
			},
			resolved: []connector.Issue{
				epicTestIssue("child-251", "Done", false, "Child 251", nil, ""),
				epicTestIssue("child-252", "Open", true, "Child 252", nil, ""),
			},
			wantUpdates:  []epicStateUpdate{{issueID: "epic-258", state: "Done"}},
			wantClosed:   []string{"epic-258"},
			wantComments: []string{"Auto-closing completed epic: 2 child issues are Done."},
			wantReads:    [][]string{{"digitaldrywood/detent#251", "digitaldrywood/detent#252"}},
		},
		{
			name: "partial epic is untouched",
			candidates: []connector.Issue{
				epicTestIssue("epic-258", "Todo", false, "Epic: Release readiness", []string{"epic"}, "- [ ] #251\n- [ ] #252"),
				epicTestIssue("child-252", "In Progress", false, "Child 252", nil, ""),
			},
			resolved: []connector.Issue{
				epicTestIssue("child-251", "Done", false, "Child 251", nil, ""),
			},
			wantReads: [][]string{{"digitaldrywood/detent#251"}},
		},
		{
			name:       "known open child avoids resolving a large unrelated checklist",
			transition: true,
			candidates: []connector.Issue{
				func() connector.Issue {
					issue := epicTestIssue("epic-258", "Todo", false, "Epic: Release readiness", []string{"epic"}, "")
					issue.ChildIssues = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#251"}, {Identifier: "digitaldrywood/detent#252"}}
					for number := 1000; number < 2000; number++ {
						issue.ChildIssues = append(issue.ChildIssues, connector.BlockedRef{Identifier: "digitaldrywood/detent#" + strconv.Itoa(number)})
					}
					return issue
				}(),
				epicTestIssue("child-251", "In Progress", false, "Current child", nil, ""),
				epicTestIssue("child-252", "Done", false, "Completed child", nil, ""),
			},
		},
		{
			name:       "later linked reopen overrides an earlier terminal tick read",
			transition: true,
			candidates: []connector.Issue{
				epicTestIssue("epic-258", "Todo", false, "Epic: Release readiness", []string{"epic"}, "- [ ] #251"),
				epicTestIssue("child-251", "Done", false, "Completed child", nil, ""),
			},
			linked: map[string][]connector.BlockedRef{
				"epic-258": {{Identifier: "digitaldrywood/detent#251", State: "In Progress"}},
			},
		},
		{
			name:       "known open parent does not suppress an independent completed parent",
			transition: true,
			candidates: []connector.Issue{
				epicTestIssue("epic-258", "Todo", false, "Epic: Incomplete", []string{"epic"}, "- [ ] #251\n- [ ] #252\n- [ ] #1000"),
				epicTestIssue("epic-259", "Todo", false, "Epic: Complete", []string{"epic"}, "- [ ] #253"),
				epicTestIssue("child-251", "In Progress", false, "Current child", nil, ""),
				epicTestIssue("child-252", "Done", false, "Completed child", nil, ""),
				epicTestIssue("child-253", "Done", false, "Independent child", nil, ""),
			},
			linked: map[string][]connector.BlockedRef{
				"epic-259": {{Identifier: "digitaldrywood/detent#253", State: "Done"}},
			},
			wantUpdates:  []epicStateUpdate{{issueID: "epic-259", state: "Done"}},
			wantClosed:   []string{"epic-259"},
			wantComments: []string{"Auto-closing completed epic: 1 child issue is Done."},
		},
		{
			name: "paginated linked child keeps epic open",
			candidates: []connector.Issue{
				func() connector.Issue {
					issue := epicTestIssue("epic-258", "Todo", false, "Epic: Release readiness", []string{"epic"}, "")
					issue.ChildIssues = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#251", State: "Done"}}
					return issue
				}(),
			},
			linked: map[string][]connector.BlockedRef{
				"epic-258": {
					{Identifier: "digitaldrywood/detent#251", State: "Done"},
					{Identifier: "digitaldrywood/detent#252", State: "In Progress"},
				},
			},
		},
		{
			name: "already closed done epic is idempotent",
			stateIssues: []connector.Issue{
				func() connector.Issue {
					issue := epicTestIssue("epic-258", "Done", true, "Epic: Release readiness", []string{"epic"}, "")
					issue.ChildIssues = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#251"}}
					return issue
				}(),
				epicTestIssue("child-251", "Done", false, "Child 251", nil, ""),
			},
		},
		{
			name: "open done epic is closed without status update",
			stateIssues: []connector.Issue{
				func() connector.Issue {
					issue := epicTestIssue("epic-258", "Done", false, "Epic: Release readiness", []string{"epic"}, "")
					issue.ChildIssues = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#251"}}
					return issue
				}(),
				epicTestIssue("child-251", "Done", false, "Child 251", nil, ""),
			},
			wantClosed:   []string{"epic-258"},
			wantComments: []string{"Auto-closing completed epic: 1 child issue is Done."},
		},
		{
			name: "open done epic close failure does not comment",
			stateIssues: []connector.Issue{
				func() connector.Issue {
					issue := epicTestIssue("epic-258", "Done", false, "Epic: Release readiness", []string{"epic"}, "")
					issue.ChildIssues = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#251"}}
					return issue
				}(),
				epicTestIssue("child-251", "Done", false, "Child 251", nil, ""),
			},
			closeErr: errors.New("close failed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			terminalStates := []string{"done", "cancelled", "closed"}
			tracker := &epicConnector{
				candidates:  tt.candidates,
				stateIssues: tt.stateIssues,
				resolved:    tt.resolved,
				linked:      tt.linked,
				closeErr:    tt.closeErr,
			}
			resolver := New(testDeps{
				connector:      tracker,
				terminalStates: terminalStates,
				logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			})

			issues := append(cloneTestIssues(tt.candidates), tt.stateIssues...)
			if tt.transition {
				tracker.parents = map[string][]connector.Issue{}
				previous := cloneTestIssues(issues)
				for index, issue := range issues {
					if !IsEpic(issue) && TerminalIssue(issue, terminalStates) {
						for _, parent := range tt.candidates {
							if IsEpic(parent) {
								tracker.parents[issue.ID] = append(tracker.parents[issue.ID], parent)
							}
						}
						previous[index].State = "In Progress"
						previous[index].Closed = false
					}
				}
				resolver.CloseCompletedForTerminalTransitions(context.Background(), issues, previous, time.Time{}, nil)
			} else {
				resolver.CloseCompleted(context.Background(), issues)
			}

			if got := tracker.stateUpdates(); !reflect.DeepEqual(got, tt.wantUpdates) {
				t.Fatalf("state updates = %#v, want %#v", got, tt.wantUpdates)
			}
			if got := tracker.closedIssues(); !reflect.DeepEqual(got, tt.wantClosed) {
				t.Fatalf("closed issues = %#v, want %#v", got, tt.wantClosed)
			}
			if got := tracker.commentBodies(); !reflect.DeepEqual(got, tt.wantComments) {
				t.Fatalf("comments = %#v, want %#v", got, tt.wantComments)
			}
			if got := tracker.identifierReads; !reflect.DeepEqual(got, tt.wantReads) {
				t.Fatalf("identifier reads = %#v, want %#v", got, tt.wantReads)
			}
		})
	}
}

func TestParseEpicBodyChildRefsFencedExamples(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "prose", body: "Depends on: #10\n- [ ] #11"},
		{name: "fenced examples", body: "```markdown\nDepends on: #90\n- [ ] #91\n```\nDepends on: #10\n- [ ] #11"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := []connector.BlockedRef{{Identifier: "owner/repo#10"}, {Identifier: "owner/repo#11"}}
			if got := ParseBodyChildRefs(tt.body, "owner/repo"); !reflect.DeepEqual(got, want) {
				t.Fatalf("children = %+v, want %+v", got, want)
			}
		})
	}
}

type testDeps struct {
	connector      *epicConnector
	terminalStates []string
	logger         *slog.Logger
}

func (d testDeps) Connector() connector.Connector {
	return d.connector
}

func (d testDeps) TerminalStates() []string {
	return d.terminalStates
}

func (d testDeps) Logger() *slog.Logger {
	return d.logger
}

func (d testDeps) CloneIssue(issue connector.Issue) connector.Issue {
	return cloneTestIssue(issue)
}

func (d testDeps) UpdateIssueState(ctx context.Context, issue connector.Issue, targetState string, _ time.Time, _ string) error {
	return d.connector.UpdateIssueState(ctx, issue.ID, targetState)
}

func cloneTestIssue(issue connector.Issue) connector.Issue {
	issue.Labels = append([]string(nil), issue.Labels...)
	issue.BlockedBy = append([]connector.BlockedRef(nil), issue.BlockedBy...)
	issue.ChildIssues = append([]connector.BlockedRef(nil), issue.ChildIssues...)
	return issue
}

func cloneTestIssues(issues []connector.Issue) []connector.Issue {
	cloned := make([]connector.Issue, len(issues))
	for i, issue := range issues {
		cloned[i] = cloneTestIssue(issue)
	}
	return cloned
}

type epicConnector struct {
	mu               sync.Mutex
	candidates       []connector.Issue
	stateIssues      []connector.Issue
	resolved         []connector.Issue
	parents          map[string][]connector.Issue
	linked           map[string][]connector.BlockedRef
	closeErr         error
	parentErrors     map[string][]error
	childErrors      map[string][]error
	identifierErrors []error
	identifierReads  [][]string
	updates          []epicStateUpdate
	closed           []string
	comments         []string
	parentReads      []string
	childReads       []string
}

type epicStateUpdate struct {
	issueID string
	state   string
}

func (c *epicConnector) Name() string {
	return "epic"
}

func (c *epicConnector) FetchCandidateIssues(context.Context) ([]connector.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneTestIssues(c.candidates), nil
}

func (c *epicConnector) FetchIssuesByStates(_ context.Context, states []string) ([]connector.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	wanted := make(map[string]struct{}, len(states))
	for _, state := range states {
		wanted[normalizeState(state)] = struct{}{}
	}
	issues := make([]connector.Issue, 0, len(c.stateIssues))
	for _, issue := range c.stateIssues {
		if _, ok := wanted[normalizeState(issue.State)]; ok {
			issues = append(issues, cloneTestIssue(issue))
		}
	}
	return issues, nil
}

func (c *epicConnector) FetchIssueStatesByIDs(_ context.Context, ids []string) ([]connector.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	issues := make([]connector.Issue, 0, len(ids))
	allIssues := append(append(cloneTestIssues(c.candidates), c.stateIssues...), c.resolved...)
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		for _, issue := range allIssues {
			if strings.TrimSpace(issue.ID) == id {
				issues = append(issues, cloneTestIssue(issue))
				break
			}
		}
	}
	return issues, nil
}

func (c *epicConnector) FetchIssueStatesByIdentifiers(_ context.Context, identifiers []string) ([]connector.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.identifierReads = append(c.identifierReads, append([]string(nil), identifiers...))

	if len(c.identifierErrors) > 0 {
		err := c.identifierErrors[0]
		c.identifierErrors = c.identifierErrors[1:]
		if err != nil {
			return nil, err
		}
	}
	wanted := make(map[string]struct{}, len(identifiers))
	for _, identifier := range identifiers {
		wanted[strings.ToLower(strings.TrimSpace(identifier))] = struct{}{}
	}
	issues := make([]connector.Issue, 0, len(c.resolved))
	for _, issue := range c.resolved {
		if _, ok := wanted[strings.ToLower(strings.TrimSpace(issue.Identifier))]; ok {
			issues = append(issues, cloneTestIssue(issue))
		}
	}
	return issues, nil
}

func (c *epicConnector) FetchIssueParents(_ context.Context, issueID string) ([]connector.Issue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.parentReads = append(c.parentReads, issueID)
	if errs := c.parentErrors[issueID]; len(errs) > 0 {
		err := errs[0]
		c.parentErrors[issueID] = errs[1:]
		if err != nil {
			return nil, err
		}
	}
	return cloneTestIssues(c.parents[issueID]), nil
}

func (c *epicConnector) FetchIssueChildren(_ context.Context, issueID string) ([]connector.BlockedRef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.childReads = append(c.childReads, issueID)
	if errs := c.childErrors[issueID]; len(errs) > 0 {
		err := errs[0]
		c.childErrors[issueID] = errs[1:]
		if err != nil {
			return nil, err
		}
	}
	if c.linked != nil {
		return append([]connector.BlockedRef(nil), c.linked[issueID]...), nil
	}
	for _, issue := range append(append([]connector.Issue(nil), c.candidates...), c.stateIssues...) {
		if issue.ID == issueID {
			return append([]connector.BlockedRef(nil), issue.ChildIssues...), nil
		}
	}
	return []connector.BlockedRef{}, nil
}

func (c *epicConnector) CreateComment(_ context.Context, _ string, body string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.comments = append(c.comments, body)
	return nil
}

func (c *epicConnector) CloseIssue(_ context.Context, issueID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr != nil {
		return c.closeErr
	}
	c.closed = append(c.closed, issueID)
	return nil
}

func (c *epicConnector) UpdateIssueState(_ context.Context, issueID string, state string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updates = append(c.updates, epicStateUpdate{issueID: issueID, state: state})
	return nil
}

func (c *epicConnector) SetAssignee(context.Context, string, string) error {
	return nil
}

func (c *epicConnector) SetField(context.Context, string, string, string) error {
	return nil
}

func (c *epicConnector) stateUpdates() []epicStateUpdate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]epicStateUpdate(nil), c.updates...)
}

func (c *epicConnector) closedIssues() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.closed...)
}

func (c *epicConnector) commentBodies() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.comments...)
}

func epicTestIssue(id string, state string, closed bool, title string, labels []string, description string) connector.Issue {
	issue := connector.NewIssue()
	issue.ID = id
	issue.Identifier = "digitaldrywood/detent#" + strings.TrimPrefix(id, "child-")
	if after, ok := strings.CutPrefix(id, "epic-"); ok {
		issue.Identifier = "digitaldrywood/detent#" + after
	}
	issue.Title = title
	issue.State = state
	issue.Closed = closed
	issue.Description = description
	issue.Labels = append([]string(nil), labels...)
	issue.URL = "https://github.com/" + strings.ReplaceAll(issue.Identifier, "#", "/issues/")
	return issue
}
