package apikey

import (
	"errors"
	"strings"
)

type Scope string

const (
	ScopeRead  Scope = "read"
	ScopeWrite Scope = "write"
	ScopeAdmin Scope = "admin"
)

var ErrInvalidScope = errors.New("invalid scope")

func NormalizeProjectIDs(values []string) []string {
	seen := map[string]bool{}
	projectIDs := make([]string, 0, len(values))
	for _, value := range values {
		projectID := strings.TrimSpace(value)
		if projectID == "" || seen[projectID] {
			continue
		}
		seen[projectID] = true
		projectIDs = append(projectIDs, projectID)
	}
	return projectIDs
}

func ValidScope(scope Scope) bool {
	switch scope {
	case ScopeRead, ScopeWrite, ScopeAdmin:
		return true
	default:
		return false
	}
}

func HasScope(granted []string, required Scope) bool {
	if !ValidScope(required) {
		return false
	}
	requiredRank := scopeRank(required)
	for _, value := range granted {
		scope := Scope(strings.ToLower(strings.TrimSpace(value)))
		if !ValidScope(scope) {
			continue
		}
		if scopeRank(scope) >= requiredRank {
			return true
		}
	}
	return false
}

func scopeRank(scope Scope) int {
	switch scope {
	case ScopeAdmin:
		return 3
	case ScopeWrite:
		return 2
	case ScopeRead:
		return 1
	default:
		return 0
	}
}
