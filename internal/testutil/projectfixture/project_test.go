package projectfixture

import (
	"context"
	"testing"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
)

func TestNewStubsHostPressureReaders(t *testing.T) {
	t.Parallel()

	var observed orchestrator.Dependencies
	p, err := New(project.Config{
		Project: globalconfig.Project{
			ID:      "fixture",
			Workdir: t.TempDir(),
			Weight:  1,
		},
	}, project.Dependencies{
		Runner: orchestrator.FakeRunner{},
		OrchestratorFactory: func(cfg orchestrator.Config, deps orchestrator.Dependencies) (*orchestrator.Orchestrator, error) {
			observed = deps
			return orchestrator.New(cfg, deps)
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	if observed.ReadMemoryPressure == nil || observed.ReadIOPressure == nil || observed.ReadCPUPressure == nil {
		t.Fatalf("host pressure readers not stubbed: mem=%v io=%v cpu=%v",
			observed.ReadMemoryPressure != nil, observed.ReadIOPressure != nil, observed.ReadCPUPressure != nil)
	}
	for _, tc := range []struct {
		name string
		read func(context.Context) error
	}{
		{name: "memory", read: func(ctx context.Context) error { _, err := observed.ReadMemoryPressure(ctx); return err }},
		{name: "io", read: func(ctx context.Context) error { _, err := observed.ReadIOPressure(ctx); return err }},
		{name: "cpu", read: func(ctx context.Context) error { _, err := observed.ReadCPUPressure(ctx); return err }},
	} {
		if err := tc.read(t.Context()); err != nil {
			t.Fatalf("%s stub reader error = %v", tc.name, err)
		}
	}
}
