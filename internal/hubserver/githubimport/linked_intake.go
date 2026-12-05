package githubimport

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/githubhosted"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type LinkedSourceURLKey struct{}

type linkedSnapshotSourceError struct {
	err     error
	retryAt time.Time
}

func (failure *linkedSnapshotSourceError) Error() string { return failure.err.Error() }
func (failure *linkedSnapshotSourceError) Unwrap() error { return failure.err }

func (s *Service) FetchLinkedSnapshot(ctx context.Context, scope hubscope.NativeScope, sourceURL string) (*tracker.GitHubIssueSnapshot, error) {
	deps := githubhosted.LinkedIntakeDeps{
		ReadProject: s.deps.Projects.ReadProjectMetadata,
		Importer:    s.deps.ImportBackend,
		Now:         s.deps.Now,
		SourceError: func(err error, retryAt time.Time) error {
			return &linkedSnapshotSourceError{err: err, retryAt: retryAt}
		},
	}
	return deps.Fetch(ctx, scope, sourceURL)
}
