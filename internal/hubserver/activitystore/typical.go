package activitystore

import (
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func EligibleForTypicalRollups(from, to, now time.Time, runnerID, principal string) bool {
	if runnerID != "" || principal != "" {
		return false
	}
	if to.Sub(from) != TypicalWindowDays*24*time.Hour {
		return false
	}
	lag := now.Sub(to)
	return lag >= 0 && lag <= time.Minute
}

func HasFreshTypicalRollups(rows []IssueTypicalRow, projects []tracker.ProjectID, now time.Time) bool {
	if len(projects) == 0 {
		return false
	}
	cutoff := now.Add(-TypicalRollupMaxAge)
	fresh := make(map[tracker.ProjectID]bool, len(projects))
	for _, row := range rows {
		if row.LaneName == "" && !row.RefreshedAt.Before(cutoff) {
			fresh[row.ProjectID] = true
		}
	}
	for _, project := range projects {
		if !fresh[project] {
			return false
		}
	}
	return true
}

func IssueFetchLimit(limit, displayLimit int, typicalRollupsUsed bool) int {
	if !typicalRollupsUsed {
		return limit
	}
	return min(limit, max(displayLimit*2, displayLimit))
}
