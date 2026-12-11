package remoterunner

import (
	"context"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/project"
)

const DefaultUpdateDrainTimeout = 5 * time.Minute

func WaitForUpdateDrain(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func UpdateDrainTimeout(registry *project.Registry) time.Duration {
	if registry == nil {
		return DefaultUpdateDrainTimeout
	}
	timeout := time.Duration(0)
	for _, trackedProject := range registry.List() {
		timeout = max(timeout, updateDrainTimeoutForConfig(trackedProject.Workflow().Config))
	}
	if timeout == 0 || timeout > DefaultUpdateDrainTimeout {
		return DefaultUpdateDrainTimeout
	}
	return timeout
}

func updateDrainTimeoutForConfig(cfg workflowconfig.Config) time.Duration {
	timeout := time.Duration(0)
	for _, level := range cfg.Agents.ModelSelection.Levels {
		if level.MaxSessionDurationMS != nil {
			timeout = max(timeout, time.Duration(*level.MaxSessionDurationMS)*time.Millisecond)
		}
	}
	ceilings := []struct {
		configured int
		fallback   int
	}{
		{configured: cfg.Agent.MaxSessionDurationMS, fallback: workflowconfig.DefaultMaxSessionDurationMS},
		{configured: cfg.Agent.MergeWorkerMaxDurationMS, fallback: workflowconfig.DefaultMergeWorkerMaxDurationMS},
	}
	for _, ceiling := range ceilings {
		configured := ceiling.configured
		if configured <= 0 {
			configured = ceiling.fallback
		}
		timeout = max(timeout, time.Duration(configured)*time.Millisecond)
	}
	if timeout == 0 || timeout > DefaultUpdateDrainTimeout {
		return DefaultUpdateDrainTimeout
	}
	return timeout
}
