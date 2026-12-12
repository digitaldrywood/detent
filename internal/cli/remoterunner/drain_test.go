package remoterunner

import (
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/project"
)

func TestUpdateDrainTimeoutCappedAtDefault(t *testing.T) {
	t.Parallel()

	if got := UpdateDrainTimeout(nil); got != DefaultUpdateDrainTimeout {
		t.Fatalf("UpdateDrainTimeout(nil) = %s, want %s", got, DefaultUpdateDrainTimeout)
	}
	if got := UpdateDrainTimeout(project.NewRegistry()); got != DefaultUpdateDrainTimeout {
		t.Fatalf("UpdateDrainTimeout(empty) = %s, want %s", got, DefaultUpdateDrainTimeout)
	}

	longSessionMS := int((90 * time.Minute) / time.Millisecond)
	shortSessionMS := int((2 * time.Minute) / time.Millisecond)

	tests := []struct {
		name string
		cfg  func() workflowconfig.Config
		want time.Duration
	}{
		{
			name: "default session durations are clamped to 5m cap",
			cfg:  func() workflowconfig.Config { return workflowconfig.Config{} },
			want: DefaultUpdateDrainTimeout,
		},
		{
			name: "long level and session ceilings are clamped to 5m cap",
			cfg: func() workflowconfig.Config {
				cfg := workflowconfig.Config{}
				cfg.Agent.MaxSessionDurationMS = longSessionMS
				cfg.Agent.MergeWorkerMaxDurationMS = longSessionMS
				cfg.Agents.ModelSelection.Levels = map[string]workflowconfig.ModelSelectionDefaults{
					"very_complex": {MaxSessionDurationMS: &longSessionMS},
				}
				return cfg
			},
			want: DefaultUpdateDrainTimeout,
		},
		{
			name: "shorter session and merge ceilings are respected",
			cfg: func() workflowconfig.Config {
				cfg := workflowconfig.Config{}
				cfg.Agent.MaxSessionDurationMS = shortSessionMS
				cfg.Agent.MergeWorkerMaxDurationMS = shortSessionMS
				return cfg
			},
			want: 2 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := updateDrainTimeoutForConfig(tt.cfg()); got != tt.want {
				t.Fatalf("updateDrainTimeoutForConfig() = %s, want %s", got, tt.want)
			}
		})
	}
}
