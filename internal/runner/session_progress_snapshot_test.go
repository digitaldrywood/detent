package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestSessionProgressSnapshotReadFailures(t *testing.T) {
	t.Parallel()
	failed := errors.New("read failed")
	tests := []struct {
		name    string
		backend workspace.Backend
		wantErr bool
	}{
		{name: "recovery failure", backend: &fakeWorkspaceBackend{recoveryErr: failed}, wantErr: true},
		{name: "diff fallback failure", backend: diffOnlyProgressBackend{&fakeWorkspaceBackend{diffErr: failed}}, wantErr: true},
		{name: "diff fallback", backend: diffOnlyProgressBackend{&fakeWorkspaceBackend{diffStat: workspace.DiffStat{Files: 1, Fingerprint: "tracked"}}}},
		{name: "local failure", backend: failingLocalProgressBackend{&fakeWorkspaceBackend{}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &Runner{}
			_, err := runner.sessionProgressSnapshot(t.Context(), tt.backend, workspace.Info{}, workspace.Issue{}, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error=%v, want error %t", err, tt.wantErr)
			}
		})
	}
}

type diffOnlyProgressBackend struct{ workspace.Backend }

type failingLocalProgressBackend struct{ *fakeWorkspaceBackend }

func (failingLocalProgressBackend) LocalProgress(context.Context, workspace.Info, workspace.Issue) (workspace.LocalProgress, error) {
	return workspace.LocalProgress{}, errors.New("local progress unavailable")
}
