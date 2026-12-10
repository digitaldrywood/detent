package runner

import (
	"context"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type fakeReloadWorkspace struct {
	workspace.Backend
	mu     sync.Mutex
	active bool
	report workspace.CommitReport
}

func (f *fakeReloadWorkspace) CommitReport() workspace.CommitReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.report
}

func (f *fakeReloadWorkspace) Problems() []runnerauth.Problem {
	return f.CommitReport().Problems()
}

func (f *fakeReloadWorkspace) ReloadCommitPolicyIfIdle(_ context.Context) (workspace.CommitReport, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active {
		return f.report, false, nil
	}
	f.report = workspace.CommitReport{
		Identity: workspace.CommitIdentity{Name: "Example Signer", Email: "signer@example.invalid"},
		Signing:  "ssh",
	}
	return f.report, true, nil
}

func TestRunnerReloadCommitPolicyIfIdleNotifiesObserver(t *testing.T) {
	t.Parallel()

	ws := &fakeReloadWorkspace{
		active: true,
		report: workspace.CommitReport{
			Identity: workspace.CommitIdentity{Name: "Detent runner", Email: "runner@detent.invalid"},
			Signing:  "unsigned",
		},
	}
	r := &Runner{workspace: ws}
	var observed []workspace.CommitReport
	r.SetCommitPolicyObserver(func(report workspace.CommitReport) {
		observed = append(observed, report)
	})

	report, reloaded, err := r.ReloadCommitPolicyIfIdle(t.Context())
	if err != nil {
		t.Fatalf("ReloadCommitPolicyIfIdle(active) error = %v", err)
	}
	if reloaded || report.Signing != "unsigned" || len(observed) != 0 {
		t.Fatalf("expected active reload to defer without notifying observer: reloaded=%t report=%+v observed=%+v", reloaded, report, observed)
	}
	if len(r.Problems()) == 0 {
		t.Fatal("expected unsigned commit_signing problem while active")
	}

	ws.mu.Lock()
	ws.active = false
	ws.mu.Unlock()

	report, reloaded, err = r.ReloadCommitPolicyIfIdle(t.Context())
	if err != nil {
		t.Fatalf("ReloadCommitPolicyIfIdle(idle) error = %v", err)
	}
	if !reloaded || report.Signing != "ssh" {
		t.Fatalf("expected idle reload to apply ssh policy: reloaded=%t report=%+v", reloaded, report)
	}
	if len(observed) != 1 || observed[0].Signing != "ssh" {
		t.Fatalf("expected observer notified with ssh report, got %+v", observed)
	}
	if got := r.Problems(); len(got) != 0 {
		t.Fatalf("expected commit_signing problem cleared after idle reload, got %+v", got)
	}
}
