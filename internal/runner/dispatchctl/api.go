package dispatchctl

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

type AdmissionWorkspace = admissionWorkspace
type AdmissionWorkspaceLeakTracker = admissionWorkspaceLeakTracker
type StartupObservation = startupObservation
type StartupCensus = startupCensus

func (r *Router) Routes() []Route {
	if r == nil {
		return nil
	}
	return r.routes
}

func (r *Router) DefaultModelForRole(role string) string {
	return r.DefaultModelForRoleBackend(role, "")
}

func (r *Router) DefaultModelForRoleBackend(role, backendID string) string {
	if r == nil {
		return ""
	}
	role = normalizeRole(role)
	index, ok := r.defaultIndexes[role]
	if !ok && role != RoleCode {
		index, ok = r.defaultIndexes[RoleCode]
	}
	if !ok {
		return ""
	}
	if backendID != "" && r.routes[index].BackendID != backendID {
		return ""
	}
	return strings.TrimSpace(r.routes[index].Model)
}

func (s startupHostSnapshot) ConcurrentStartups() int {
	return s.concurrentStartups
}

func (s startupHostSnapshot) ActiveWorkers() int {
	return s.activeWorkers
}

func NewAdmissionWorkspace(logger *slog.Logger, leaks *AdmissionWorkspaceLeakTracker) *AdmissionWorkspace {
	return &admissionWorkspace{logger: logger, leaks: leaks}
}

func RemovePathWithRetry(
	ctx context.Context,
	path string,
	removeAll func(string) error,
	wait func(context.Context, time.Duration) error,
) (int, error) {
	return removePathWithRetry(ctx, path, removeAll, wait)
}

func WaitForPathRemovalRetry(ctx context.Context, delay time.Duration) error {
	return waitForPathRemovalRetry(ctx, delay)
}

func NormalizeRole(role string) string {
	return normalizeRole(role)
}

func IssueFieldValue(fields map[string]string, name string) (string, bool) {
	return issueFieldValue(fields, name)
}
