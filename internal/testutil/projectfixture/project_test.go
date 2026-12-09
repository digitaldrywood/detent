package projectfixture

import (
	"context"
	"testing"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hostpressure"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
)

func TestNewStubsHostPressureReaders(t *testing.T) {
	t.Parallel()

	var captured orchestrator.Dependencies
	p, err := New(project.Config{
		Project: globalconfig.Project{ID: "fixture", Weight: 1},
	}, project.Dependencies{
		Runner: orchestrator.FakeRunner{},
		OrchestratorFactory: func(cfg orchestrator.Config, deps orchestrator.Dependencies) (*orchestrator.Orchestrator, error) {
			captured = deps
			return orchestrator.New(cfg, deps)
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})

	readers := []struct {
		name string
		read func(context.Context) (hostpressure.Sample, error)
	}{
		{name: "memory", read: captured.ReadMemoryPressure},
		{name: "io", read: captured.ReadIOPressure},
		{name: "cpu", read: captured.ReadCPUPressure},
	}
	for _, reader := range readers {
		if reader.read == nil {
			t.Fatalf("%s pressure reader = nil, want stubbed reader", reader.name)
		}
		sample, err := reader.read(t.Context())
		if err != nil {
			t.Fatalf("%s pressure reader error = %v, want nil", reader.name, err)
		}
		if sample != (hostpressure.Sample{}) {
			t.Fatalf("%s pressure sample = %+v, want zero sample", reader.name, sample)
		}
	}
}
