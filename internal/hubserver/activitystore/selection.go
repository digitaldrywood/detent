package activitystore

import (
	"cmp"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type IssueClockWindow struct {
	Known      bool
	ClockStart time.Time
	End        time.Time
}

func IssueClockWindows(
	ids []int64,
	issues map[int64]Issue,
	states map[tracker.ProjectID][]tracker.NativeState,
	transitions []Transition,
	created map[int64]bool,
	now time.Time,
) map[int64]IssueClockWindow {
	byIssue := make(map[int64][]Transition, len(ids))
	for _, tr := range transitions {
		byIssue[tr.IssueID] = append(byIssue[tr.IssueID], tr)
	}
	windows := make(map[int64]IssueClockWindow, len(ids))
	for _, id := range ids {
		issue, ok := issues[id]
		if !ok {
			continue
		}
		lanes := states[issue.ProjectID]
		firstActive := slices.IndexFunc(lanes, func(l tracker.NativeState) bool { return l.Dispatchable && !l.Terminal })
		history := byIssue[id]
		slices.SortFunc(history, func(a, b Transition) int { return cmp.Compare(a.Sequence, b.Sequence) })
		initial := issue.State
		if len(history) > 0 {
			initial = history[0].From
		}
		known := created[id]
		state := ""
		var clockStart, finishedAt time.Time
		visit := func(name string, at time.Time) {
			if name == state {
				return
			}
			state = name
			index := slices.IndexFunc(lanes, func(l tracker.NativeState) bool { return l.Name == name })
			if index < 0 {
				return
			}
			lane := lanes[index]
			if !lane.Dispatchable && !lane.Terminal && index < firstActive {
				known = true
				clockStart = time.Time{}
				finishedAt = time.Time{}
				return
			}
			if known && clockStart.IsZero() && lane.Dispatchable && !lane.Terminal {
				clockStart = at
			}
			if !clockStart.IsZero() {
				if lane.Terminal {
					finishedAt = at
				} else {
					finishedAt = time.Time{}
				}
			}
		}
		visit(initial, issue.CreatedAt)
		for _, tr := range history {
			if tr.At.After(now) {
				break
			}
			visit(tr.To, tr.At)
		}
		end := now
		if !finishedAt.IsZero() {
			end = finishedAt
		}
		windows[id] = IssueClockWindow{Known: true, ClockStart: clockStart, End: end}
	}
	return windows
}

func OverlappingAttempts(attempts []Attempt) map[string]bool {
	byIssue := make(map[int64][]Attempt)
	for _, a := range attempts {
		byIssue[a.IssueID] = append(byIssue[a.IssueID], a)
	}
	overlaps := map[string]bool{}
	for _, list := range byIssue {
		if len(list) < 2 {
			continue
		}
		for i, a := range list {
			for j := i + 1; j < len(list); j++ {
				b := list[j]
				if a.StartedAt.Before(b.FinishedAt) && b.StartedAt.Before(a.FinishedAt) {
					overlaps[a.ID] = true
					overlaps[b.ID] = true
				}
			}
		}
	}
	return overlaps
}

func LiveTimingComplete(a Attempt, now time.Time) bool {
	if !a.Live || a.PhasesDropped > 0 || a.PhaseStartedAt.IsZero() || a.PhaseStartedAt.After(now) {
		return false
	}
	return a.LiveTimingStatus == "open" || a.LiveTimingStatus == "complete"
}

func AttemptNeedsObject(a Attempt, win IssueClockWindow, overlaps bool, now time.Time) bool {
	if a.RunnerID == "" || overlaps || !win.Known {
		return true
	}
	if a.Live {
		if !LiveTimingComplete(a, now) || (a.Role == "" && a.DurationRole == "") {
			return true
		}
		if !win.ClockStart.IsZero() && (a.StartedAt.Before(win.ClockStart) || a.PhaseStartedAt.Before(win.ClockStart) || now.After(win.End)) {
			return true
		}
		return false
	}
	if !a.DurationComplete {
		return true
	}
	if !win.ClockStart.IsZero() && (a.StartedAt.Before(win.ClockStart) || a.FinishedAt.After(win.End)) {
		return true
	}
	return false
}

func SelectDetailIssues(
	ids []int64,
	issues map[int64]Issue,
	states map[tracker.ProjectID][]tracker.NativeState,
	latestTransition map[int64]Transition,
	liveIssues map[int64]bool,
	selectedAttemptIssues map[int64]bool,
	from, to time.Time,
	displayLimit int,
) (attemptIDs, linkIDs []int64) {
	terminalByProject := map[tracker.ProjectID]map[string]bool{}
	for project, projectStates := range states {
		m := map[string]bool{}
		for _, st := range projectStates {
			if st.Terminal {
				m[st.Name] = true
			}
		}
		terminalByProject[project] = m
	}
	type finishedCandidate struct {
		id         int64
		finishedAt time.Time
		workItemID tracker.NativeWorkItemID
	}
	finished := make([]finishedCandidate, 0, len(ids))
	for _, id := range ids {
		if liveIssues[id] {
			continue
		}
		issue := issues[id]
		term := terminalByProject[issue.ProjectID]
		var finishedAt time.Time
		if tr, ok := latestTransition[id]; ok {
			if term[tr.To] {
				finishedAt = tr.At
			}
		} else if term[issue.State] {
			finishedAt = issue.CreatedAt
		}
		if !finishedAt.IsZero() && !finishedAt.Before(from) && finishedAt.Before(to) {
			finished = append(finished, finishedCandidate{id: id, finishedAt: finishedAt, workItemID: issue.WorkItemID})
		}
	}
	slices.SortFunc(finished, func(a, b finishedCandidate) int {
		return cmp.Or(b.finishedAt.Compare(a.finishedAt), cmp.Compare(a.workItemID, b.workItemID))
	})
	if len(finished) > displayLimit {
		finished = finished[:displayLimit]
	}
	attemptSet := map[int64]bool{}
	linkSet := map[int64]bool{}
	for id := range liveIssues {
		if _, ok := issues[id]; ok {
			attemptSet[id] = true
			linkSet[id] = true
		}
	}
	for _, c := range finished {
		attemptSet[c.id] = true
		linkSet[c.id] = true
	}
	for id := range selectedAttemptIssues {
		if _, ok := issues[id]; ok {
			linkSet[id] = true
		}
	}
	attemptIDs = make([]int64, 0, len(attemptSet))
	for id := range attemptSet {
		attemptIDs = append(attemptIDs, id)
	}
	slices.Sort(attemptIDs)
	linkIDs = make([]int64, 0, len(linkSet))
	for id := range linkSet {
		linkIDs = append(linkIDs, id)
	}
	slices.Sort(linkIDs)
	return attemptIDs, linkIDs
}
