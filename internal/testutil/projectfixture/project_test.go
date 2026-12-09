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

	customMemory := func(context.Context) (hostpressure.Sample, error) {
		return hostpressure.Sample{Some: hostpressure.Pressure{Avg60: 42}}, nil
	}

	tests := []struct {
		name               string
		overrideMemory     func(context.Context) (hostpressure.Sample, error)
		wantMemoryAvg60    float64
	}{
		{
			name:            "defaults all pressure readers to zero pressure",
			wantMemoryAvg60: 0,
		},
		{
			name:            "preserves caller supplied pressure reader",
			overrideMemory:  customMemory,
			wantMemoryAvg60: 42,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var observed orchestrator.Dependencies
			baseFactory := func(cfg orchestrator.Config, deps orchestrator.Dependencies) (*orchestrator.Orchestrator, error) {
				if tt.overrideMemory != nil {
					deps.ReadMemoryPressure = tt.overrideMemory
				}
				observed = deps
				return orchestrator.New(cfg, deps)
			}

			var factory func(orchestrator.Config, orchestrator.Dependencies) (*orchestrator.Orchestrator, error)
			if tt.overrideMemory != nil {
				factory = func(cfg orchestrator.Config, deps orchestrator.Dependencies) (*orchestrator.Orchestrator, error) {
					deps.ReadMemoryPressure = tt.overrideMemory
					return StubHostPressure(baseFactory)(cfg, deps)
				}
			} else {
				factory = baseFactory
			}

			got, err := New(project.Config{
				Project: globalconfig.Project{ID: "fixture", Workdir: t.TempDir(), Weight: 1},
			}, project.Dependencies{
				Runner:              orchestrator.FakeRunner{},
				OrchestratorFactory: factory,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			t.Cleanup(func() { _ = got.Close() })

			if observed.ReadMemoryPressure == nil || observed.ReadIOPressure == nil || observed.ReadCPUPressure == nil {
				t.Fatalf("pressure readers = (%v, %v, %v), want all non-nil", observed.ReadMemoryPressure != nil, observed.ReadIOPressure != nil, observed.ReadCPUPressure != nil)
			}
			memSample, err := observed.ReadMemoryPressure(t.Context())
			if err != nil || memSample.Some.Avg60 != tt.wantMemoryAvg60 {
				t.Fatalf("ReadMemoryPressure() = (%+v, %v), want avg60=%v err=nil", memSample, err, tt.wantMemoryAvg60)
			}
			if ioSample, err := observed.ReadIOPressure(t.Context()); err != nil || ioSample.Full.Avg10 != 0 {
				t.Fatalf("ReadIOPressure() = (%+v, %v), want zero sample", ioSample, err)
			}
			if cpuSample, err := observed.ReadCPUPressure(t.Context()); err != nil || cpuSample.Some.Avg10 != 0 {
				t.Fatalf("ReadCPUPressure() = (%+v, %v), want zero sample", cpuSample, err)
			}
		})
	}
}
