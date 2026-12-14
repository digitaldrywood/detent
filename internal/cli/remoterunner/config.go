package remoterunner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type Manager interface {
	Reconcile(context.Context, project.ManagerConfig) (project.ReconcileResult, error)
}

type hubConfigurationManager interface {
	ApplyHubConfiguration(context.Context, string, runnerauth.ProjectConfiguration) runnerauth.ProjectConfiguration
}

type ConfigOwner struct {
	apply        sync.Mutex
	mu           sync.RWMutex
	current      globalconfig.Config
	applyRuntime func(globalconfig.Config) error
	manager      Manager
	syncDispatch func([]globalconfig.Project)
}

func NewConfigOwner(current globalconfig.Config, applyRuntime func(globalconfig.Config) error) *ConfigOwner {
	return &ConfigOwner{current: current, applyRuntime: applyRuntime}
}

func (o *ConfigOwner) Attach(manager Manager, syncDispatch func([]globalconfig.Project)) {
	o.apply.Lock()
	defer o.apply.Unlock()
	o.manager, o.syncDispatch = manager, syncDispatch
}

func (o *ConfigOwner) Current() globalconfig.Config {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.current
}

func (o *ConfigOwner) ApplyProjects(ctx context.Context, routed globalconfig.Config) error {
	o.apply.Lock()
	defer o.apply.Unlock()
	next := o.Current()
	next.Projects = slices.Clone(routed.Projects)
	next.Client.NativeProjects = maps.Clone(routed.Client.NativeProjects)
	_, err := o.applyLocked(ctx, next)
	return err
}

func (o *ConfigOwner) ApplyFile(ctx context.Context, next globalconfig.Config) (project.ReconcileResult, error) {
	o.apply.Lock()
	defer o.apply.Unlock()
	current := o.Current()
	next.Projects = slices.Clone(current.Projects)
	next.Client.NativeProjects = maps.Clone(current.Client.NativeProjects)
	return o.applyLocked(ctx, next)
}

func (o *ConfigOwner) ApplyHubConfiguration(ctx context.Context, id string, desired runnerauth.ProjectConfiguration) runnerauth.ProjectConfiguration {
	o.apply.Lock()
	defer o.apply.Unlock()
	hubManager, ok := o.manager.(hubConfigurationManager)
	if !ok || hubManager == nil {
		view := project.MissingConfigurationOwner(desired.ProjectID)
		view.Authority = "hub_configuration"
		return view
	}
	view := hubManager.ApplyHubConfiguration(ctx, id, desired)
	o.syncHubConfigurationLocked(id, view)
	return view
}

func (o *ConfigOwner) syncHubConfigurationLocked(id string, view runnerauth.ProjectConfiguration) {
	current := o.Current()
	projects := slices.Clone(current.Projects)
	changed := false
	if !view.RuntimeRegistered {
		if view.Applied && !view.Registered {
			before := len(projects)
			projects = slices.DeleteFunc(projects, func(selected globalconfig.Project) bool {
				return selected.ID == id
			})
			if len(projects) != before {
				changed = true
			}
			if _, ok := current.Client.NativeProjects[id]; ok {
				current.Client.NativeProjects = maps.Clone(current.Client.NativeProjects)
				delete(current.Client.NativeProjects, id)
				changed = true
			}
		}
	} else {
		for i, selected := range projects {
			if selected.ID != id {
				continue
			}
			if selected.Paused != view.Paused {
				selected.Paused = view.Paused
				changed = true
			}
			if selected.GlobalWorker.AllowLocalBinding == nil || *selected.GlobalWorker.AllowLocalBinding != view.AllowLocalBinding {
				selected.GlobalWorker.AllowLocalBinding = new(view.AllowLocalBinding)
				changed = true
			}
			projects[i] = selected
			break
		}
	}
	if !changed {
		return
	}
	current.Projects = projects
	o.mu.Lock()
	o.current = current
	o.mu.Unlock()
	if o.syncDispatch != nil {
		o.syncDispatch(projects)
	}
}

func (o *ConfigOwner) applyLocked(ctx context.Context, next globalconfig.Config) (project.ReconcileResult, error) {
	if o.manager == nil {
		return project.ReconcileResult{}, errors.New("runner project manager is unavailable")
	}
	previous := o.Current()
	if err := o.applyRuntime(next); err != nil {
		return project.ReconcileResult{}, err
	}
	result, err := o.manager.Reconcile(ctx, project.ManagerConfigFromGlobal(next))
	if err != nil {
		return result, errors.Join(fmt.Errorf("reconcile runner projects: %w", err), o.applyRuntime(previous))
	}
	if o.syncDispatch != nil {
		o.syncDispatch(next.Projects)
	}
	o.mu.Lock()
	o.current = next
	o.mu.Unlock()
	return result, nil
}
