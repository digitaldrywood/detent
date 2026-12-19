package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"testing"
	"time"
)

func TestQueuedDispatchRanksSynchronousAndQueuedCallersTogether(t *testing.T) {
	for _, useRegistry := range []bool{false, true} {
		for _, higherQueued := range []bool{false, true} {
			name := map[bool]string{false: "gate", true: "registry"}[useRegistry] + "/" + map[bool]string{false: "higher synchronous", true: "higher queued"}[higherQueued]
			t.Run(name, func(t *testing.T) {
				global := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 1}))
				var gate ProjectDispatchGate = global
				lock, unlock := global.mu.Lock, global.mu.Unlock
				pendingCount := func() int { global.requestMu.Lock(); defer global.requestMu.Unlock(); return len(global.pending) }
				if useRegistry {
					r, err := NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}}}, nil)
					if err != nil {
						t.Fatal(err)
					}
					gate, lock, unlock = r, r.reconfigureMu.Lock, r.reconfigureMu.Unlock
					pendingCount = func() int { r.requestMu.Lock(); defer r.requestMu.Unlock(); return len(r.pending) }
				}
				type result struct {
					id      string
					slot    Slot
					granted bool
					err     error
				}
				results := make(chan result, 2)
				lock()
				for _, project := range []ProjectCandidate{{ID: "lower", Rank: 4}, {ID: "higher", Rank: 1}} {
					go func() {
						out := result{id: project.ID}
						if (project.ID == "higher") == higherQueued {
							response, cancel, _ := gate.(QueuedProjectDispatchGate).Submit(t.Context(), project, SlotRequest{State: "Todo"}, time.Now(), nil)
							select {
							case grant := <-response:
								out.slot, out.granted, out.err = grant.Slot, grant.Err == nil, grant.Err
							default:
							}
							cancel()
						} else {
							out.slot, out.granted, out.err = gate.TryAcquire(t.Context(), project, SlotRequest{State: "Todo"}, time.Now())
						}
						results <- out
					}()
				}
				deadline := time.Now().Add(5 * time.Second)
				for pendingCount() != 2 {
					if time.Now().After(deadline) {
						unlock()
						t.Fatal("mixed callers did not reach the common acquisition path")
					}
					runtime.Gosched()
				}
				unlock()
				var held Slot
				for range 2 {
					got := <-results
					if got.err != nil || got.granted != (got.id == "higher") {
						t.Fatalf("result = %+v", got)
					}
					if got.granted {
						held = got.slot
					}
				}
				if err := gate.Release(held); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestQueuedDispatchReleaseIncludesEnrolledCallers(t *testing.T) {
	for _, useRegistry := range []bool{false, true} {
		t.Run(map[bool]string{false: "gate", true: "registry"}[useRegistry], func(t *testing.T) {
			global := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 1}))
			var gate ProjectDispatchGate = global
			enroll := func(call *dispatchRequest) {
				global.requestMu.Lock()
				defer global.requestMu.Unlock()
				global.pending = append(global.pending, call)
			}
			if useRegistry {
				r, err := NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				gate = r
				enroll = func(call *dispatchRequest) {
					r.requestMu.Lock()
					defer r.requestMu.Unlock()
					r.pending = append(r.pending, call)
				}
			}
			held, ok, err := gate.TryAcquire(t.Context(), ProjectCandidate{ID: "holder"}, SlotRequest{State: "Todo"}, time.Now())
			if err != nil || !ok {
				t.Fatalf("initial grant = %t %v", ok, err)
			}
			lower, cancel, _ := gate.(QueuedProjectDispatchGate).Submit(t.Context(), ProjectCandidate{ID: "lower", Rank: 4}, SlotRequest{State: "Todo"}, time.Now(), nil)
			defer cancel()
			// Freeze a caller after intake enrollment and before mutex acquisition.
			// Release must use this same intake, not only the retained queue.
			higher := &dispatchRequest{ctx: t.Context(), project: ProjectCandidate{ID: "higher", Rank: 1}, request: SlotRequest{State: "Todo"}, now: time.Now()}
			enroll(higher)
			if err := gate.Release(held); err != nil {
				t.Fatal(err)
			}
			if !higher.granted || higher.err != nil {
				t.Fatalf("enrolled higher request ignored: %+v", higher)
			}
			select {
			case got := <-lower:
				t.Fatalf("lower bypassed enrolled higher request: %+v", got)
			default:
			}
			if err := gate.Release(higher.slot); err != nil {
				t.Fatal(err)
			}
			select {
			case grant := <-lower:
				if grant.Err != nil {
					t.Fatal(grant.Err)
				}
				if err := gate.Release(grant.Slot); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("lower was not dispatched on subsequent release")
			}
		})
	}
}

func TestQueuedDispatchRanksIndependentRequests(t *testing.T) {
	for _, orderCase := range []struct {
		name                          string
		higherRank, lowerRank         int
		higherPriority, lowerPriority int
		higherAge, lowerAge           time.Duration
		refresh                       bool
	}{
		{"rank 1 beats rank 3 issue priority", 1, 3, 2, 1, time.Hour, -time.Hour, false},
		{"project rank breaks priority ties", 1, 4, 2, 2, time.Hour, -time.Hour, false},
		{"oldest issue breaks remaining ties", 1, 1, 2, 2, -time.Hour, time.Hour, false},
		{"local refresh preserves Cloud rank", 1, 4, 2, 2, time.Hour, -time.Hour, true},
	} {
		for _, registry := range []bool{false, true} {
			for _, higherFirst := range []bool{false, true} {
				name := orderCase.name + "/gate"
				if registry {
					name = orderCase.name + "/registry"
				}
				if higherFirst {
					name += "/higher-first"
				} else {
					name += "/lower-first"
				}
				t.Run(name, func(t *testing.T) {
					var gate ProjectDispatchGate = NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 1}))
					if registry {
						r, err := NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}}}, nil)
						if err != nil {
							t.Fatal(err)
						}
						gate = r
					}
					running, ok, err := gate.TryAcquire(t.Context(), ProjectCandidate{ID: "running", Rank: 5}, SlotRequest{State: "Todo"}, time.Now())
					if err != nil || !ok {
						t.Fatalf("initial grant: %t %v", ok, err)
					}
					projects := []ProjectCandidate{{ID: "lower", Rank: orderCase.lowerRank}, {ID: "higher", Rank: orderCase.higherRank}}
					if higherFirst {
						projects[0], projects[1] = projects[1], projects[0]
					}
					results := make(map[string]<-chan DispatchResult)
					for _, project := range projects {
						priority, age := orderCase.lowerPriority, orderCase.lowerAge
						if project.ID == "higher" {
							priority, age = orderCase.higherPriority, orderCase.higherAge
						}
						result, cancel, decision := gate.(QueuedProjectDispatchGate).Submit(t.Context(), project, SlotRequest{State: "Todo", Priority: priority, CreatedAt: time.Unix(100000, 0).Add(age)}, time.Now(), make(chan struct{}, 1))
						t.Cleanup(cancel)
						if decision.Reason != DispatchGateReasonGlobalCapacityFull {
							t.Fatalf("refusal = %+v", decision)
						}
						results[project.ID] = result
						select {
						case got := <-result:
							t.Fatalf("running work replaced: %+v", got)
						default:
						}
					}
					if orderCase.refresh {
						gate.(interface{ SetProjects([]ProjectCandidate) }).SetProjects([]ProjectCandidate{{ID: "running"}, {ID: "lower"}, {ID: "higher"}})
					}
					if err := gate.Release(running); err != nil {
						t.Fatal(err)
					}
					var higher DispatchResult
					select {
					case higher = <-results["higher"]:
					default:
						t.Fatal("higher request was not granted on release")
					}
					if higher.Err != nil || higher.Slot == (Slot{}) {
						t.Fatalf("higher result = %+v", higher)
					}
					select {
					case got := <-results["lower"]:
						t.Fatalf("lower granted too soon: %+v", got)
					default:
					}
					if err := gate.Release(higher.Slot); err != nil {
						t.Fatal(err)
					}
					select {
					case lower := <-results["lower"]:
						if lower.Err != nil || lower.Slot == (Slot{}) {
							t.Fatalf("lower result = %+v", lower)
						}
						if err := gate.Release(lower.Slot); err != nil {
							t.Fatal(err)
						}
					default:
						t.Fatal("lower request was not granted on the next release")
					}
				})
			}
		}
	}
}

func TestQueuedDispatchPreservesProjectCeilings(t *testing.T) {
	for _, tt := range []struct {
		name    string
		request SlotRequest
		want    string
	}{
		{"project", SlotRequest{State: "Todo", ProjectCapacity: 1}, DecisionReasonProjectCapacityFull},
		{"state", SlotRequest{State: "Todo", ProjectStateCapacity: 1}, DecisionReasonLocalSlotUnavailable},
		{"host", SlotRequest{State: "Todo", Host: "host", ProjectHostCapacity: 1}, DecisionReasonWorkerHostUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gate := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 3}))
			high := ProjectCandidate{ID: "higher", Rank: 1}
			first, ok, err := gate.TryAcquire(t.Context(), high, tt.request, time.Now())
			if err != nil || !ok {
				t.Fatalf("initial grant = %t %v", ok, err)
			}
			result, cancel, decision := gate.Submit(t.Context(), high, tt.request, time.Now(), nil)
			defer cancel()
			if decision.Reason != tt.want {
				t.Fatalf("reason = %q, want %q", decision.Reason, tt.want)
			}
			lower, ok, err := gate.TryAcquire(t.Context(), ProjectCandidate{ID: "lower", Rank: 4}, SlotRequest{State: "Todo"}, time.Now())
			if err != nil || !ok {
				t.Fatalf("lower blocked by unstartable request = %t %v", ok, err)
			}
			if err := gate.Release(first); err != nil {
				t.Fatal(err)
			}
			select {
			case grant := <-result:
				if grant.Err != nil {
					t.Fatal(grant.Err)
				}
				if err := gate.Release(grant.Slot); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("queued request not granted after its ceiling clears")
			}
			if err := gate.Release(lower); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQueuedDispatchCancellationAndReconfigure(t *testing.T) {
	for _, cancelBefore := range []bool{false, true} {
		t.Run(map[bool]string{false: "grant", true: "cancel"}[cancelBefore], func(t *testing.T) {
			gate := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 1}))
			held, ok, err := gate.TryAcquire(t.Context(), ProjectCandidate{ID: "running"}, SlotRequest{State: "Todo"}, time.Now())
			if err != nil || !ok {
				t.Fatalf("grant = %t %v", ok, err)
			}
			result, cancel, _ := gate.Submit(t.Context(), ProjectCandidate{ID: "waiting"}, SlotRequest{State: "Todo"}, time.Now(), nil)
			defer cancel()
			if cancelBefore {
				cancel()
			}
			if err := gate.Reconfigure(Config{Capacity: 2}); err != nil {
				t.Fatal(err)
			}
			select {
			case grant := <-result:
				if cancelBefore || grant.Err != nil {
					t.Fatalf("unexpected result: %+v", grant)
				}
				if err := gate.Release(grant.Slot); err != nil {
					t.Fatal(err)
				}
			default:
				if !cancelBefore {
					t.Fatal("capacity increase left queued work idle")
				}
			}
			if err := gate.Release(held); err != nil {
				t.Fatal(err)
			}
			if got := gate.PoolSnapshot().Used; got != 0 {
				t.Fatalf("leaked capacity: %d", got)
			}
		})
	}
}

func TestQueuedDispatchSharedPoolRelease(t *testing.T) {
	r, err := NewPoolRegistry([]PoolConfig{
		{Name: DefaultPoolName, BurstTo: 2, Scheduler: Config{Kind: "strict", Capacity: 1}},
		{Name: "other", BurstTo: 2, Scheduler: Config{Kind: "strict", Capacity: 1}},
	}, []ProjectCandidate{{ID: "holder"}, {ID: "waiting", Pool: "other"}})
	if err != nil {
		t.Fatal(err)
	}
	held, ok, err := r.TryAcquire(t.Context(), ProjectCandidate{ID: "holder"}, SlotRequest{State: "Todo", Weight: 2}, time.Now())
	if err != nil || !ok {
		t.Fatalf("initial grant = %t %v", ok, err)
	}
	result, cancel, decision := r.GateFor("waiting").(QueuedProjectDispatchGate).Submit(t.Context(), ProjectCandidate{ID: "waiting", Pool: "other"}, SlotRequest{State: "Todo"}, time.Now(), nil)
	defer cancel()
	if decision.Reason != DispatchGateReasonGlobalCapacityFull {
		t.Fatalf("refusal = %+v", decision)
	}
	if err := r.Release(held); err != nil {
		t.Fatal(err)
	}
	select {
	case grant := <-result:
		if grant.Err != nil || grant.Slot.poolName != "other" {
			t.Fatalf("grant = %+v", grant)
		}
		if err := r.Release(grant.Slot); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("shared capacity release left other pool idle")
	}
}

func TestQueuedDispatchCapacityChanges(t *testing.T) {
	for _, kind := range []string{"gate unpause", "registry unpause", "registry increase", "remove project", "idle project", "cancel context"} {
		t.Run(kind, func(t *testing.T) {
			project := ProjectCandidate{ID: "waiting"}
			global := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 1}), project)
			var gate ProjectDispatchGate = global
			var registry *PoolRegistry
			if kind == "registry unpause" || kind == "registry increase" {
				var err error
				registry, err = NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}}}, []ProjectCandidate{project})
				if err != nil {
					t.Fatal(err)
				}
				gate = registry
			}
			var held Slot
			var resume func()
			switch kind {
			case "gate unpause":
				resume = global.PauseDispatch()
			case "registry unpause":
				resume = registry.PauseDispatch()
			default:
				var ok bool
				var err error
				held, ok, err = gate.TryAcquire(t.Context(), ProjectCandidate{ID: "holder"}, SlotRequest{State: "Todo"}, time.Now())
				if err != nil || !ok {
					t.Fatalf("initial grant = %t %v", ok, err)
				}
			}
			ctx, cancelContext := context.WithCancel(t.Context())
			defer cancelContext()
			result, cancel, _ := gate.(QueuedProjectDispatchGate).Submit(ctx, project, SlotRequest{State: "Todo"}, time.Now(), make(chan struct{}, 1))
			defer cancel()
			wantError := false
			switch kind {
			case "gate unpause", "registry unpause":
				resume()
			case "registry increase":
				if err := registry.Reconfigure([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 2}}}, []ProjectCandidate{project}); err != nil {
					t.Fatal(err)
				}
			case "remove project":
				global.SetProjects(nil)
				wantError = true
			case "idle project":
				global.MarkIdle(project)
				wantError = true
			case "cancel context":
				cancelContext()
				wantError = true
			}
			if held != (Slot{}) {
				if err := gate.Release(held); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case grant := <-result:
				if (grant.Err != nil) != wantError {
					t.Fatalf("grant = %+v, want error %t", grant, wantError)
				}
				if grant.Slot != (Slot{}) {
					if err := gate.Release(grant.Slot); err != nil {
						t.Fatal(err)
					}
				}
			default:
				t.Fatal("pending owner was not notified")
			}
		})
	}
}

func TestQueuedDispatchChoosesAvailableHost(t *testing.T) {
	for _, tt := range []struct {
		name           string
		preferred      string
		projectCeiling int
		poolCeiling    int
		otherProject   bool
		outsideUsed    int
		cancelled      bool
		wantHost       string
	}{
		{name: "balance real grants", wantHost: "b"},
		{name: "retry prefers occupied host with capacity", preferred: "a", wantHost: "a"},
		{name: "retry preferred host ceiling", preferred: "a", projectCeiling: 1, wantHost: "b"},
		{name: "retry prefers second host", preferred: "b", wantHost: "b"},
		{name: "pool host ceiling", preferred: "a", poolCeiling: 1, otherProject: true, wantHost: "b"},
		{name: "outside occupancy", projectCeiling: 1, outsideUsed: 1, otherProject: true, wantHost: "b"},
		{name: "both hosts full", projectCeiling: 1, outsideUsed: 1},
		{name: "cancelled with full hosts", projectCeiling: 1, outsideUsed: 1, cancelled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gate := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 3, CapacityPerHost: tt.poolCeiling}))
			project := ProjectCandidate{ID: "project"}
			holder := project
			if tt.otherProject {
				holder.ID = "other"
			}
			held, ok, err := gate.TryAcquire(t.Context(), holder, SlotRequest{State: "Todo", Host: "a"}, time.Now())
			if err != nil || !ok {
				t.Fatalf("initial grant = %t %v", ok, err)
			}
			defer func() {
				if err := gate.Release(held); err != nil {
					t.Error(err)
				}
			}()
			hosts := []HostCandidate{{Host: "a"}, {Host: "b"}}
			if tt.otherProject {
				hosts[0].Used = tt.outsideUsed
			} else {
				hosts[1].Used = tt.outsideUsed
			}
			ctx, cancelContext := context.WithCancel(t.Context())
			defer cancelContext()
			if tt.cancelled {
				cancelContext()
			}
			result, cancel, decision := gate.Submit(ctx, project, SlotRequest{
				State: "Todo", Host: tt.preferred, HostCandidates: hosts, ProjectHostCapacity: tt.projectCeiling,
			}, time.Now(), nil)
			defer cancel()
			if tt.wantHost == "" && !tt.cancelled {
				if decision.Reason != DecisionReasonWorkerHostUnavailable {
					t.Fatalf("decision = %q", decision.Reason)
				}
				select {
				case grant := <-result:
					t.Fatalf("full hosts granted: %+v", grant)
				default:
				}
				if got := gate.PoolSnapshot().Used; got != 1 {
					t.Fatalf("waiting request owns capacity: %d", got)
				}
				return
			}
			select {
			case grant := <-result:
				if tt.cancelled {
					if !errors.Is(grant.Err, context.Canceled) || grant.Slot != (Slot{}) {
						t.Fatalf("cancelled grant = %+v", grant)
					}
					return
				}
				if grant.Err != nil || grant.Slot.Host != tt.wantHost {
					t.Fatalf("grant = %+v, want host %s", grant, tt.wantHost)
				}
				if err := gate.Release(grant.Slot); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("request received no result")
			}
		})
	}
}

func TestStandingDispatchRequestUpdates(t *testing.T) {
	for _, kind := range []string{"gate", "registry", "project pool"} {
		t.Run(kind, func(t *testing.T) {
			var gate ProjectDispatchGate = NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: 1}))
			if kind != "gate" {
				registry, err := NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				gate = registry
				if kind == "project pool" {
					gate = registry.GateFor("project")
				}
			}
			project := ProjectCandidate{ID: "project"}
			now := time.Now()
			held, ok, err := gate.TryAcquire(t.Context(), project, SlotRequest{State: "Todo"}, now)
			if err != nil || !ok {
				t.Fatalf("initial grant = %t %v", ok, err)
			}
			queue := gate.(QueuedProjectDispatchGate)
			first, cancelFirst, _ := queue.Submit(t.Context(), project, SlotRequest{State: "Todo", Priority: 3}, now, nil)
			defer cancelFirst()
			second, cancelSecond, _ := queue.Submit(t.Context(), project, SlotRequest{State: "Todo", Priority: 2}, now, nil)
			defer cancelSecond()
			queue.Update(first, SlotRequest{State: "Rework", Priority: 1, HostCandidates: []HostCandidate{{Host: "updated-host"}}}, now.Add(time.Minute))
			if err := gate.Release(held); err != nil {
				t.Fatal(err)
			}
			select {
			case grant := <-first:
				if grant.Err != nil || grant.Slot.State != "rework" || grant.Slot.Host != "updated-host" {
					t.Fatalf("updated grant = %+v", grant)
				}
				queue.Update(first, SlotRequest{State: "Done"}, now)
				select {
				case unexpected := <-first:
					t.Fatalf("grant redelivered: %+v", unexpected)
				default:
				}
				select {
				case unexpected := <-second:
					t.Fatalf("lower grant = %+v", unexpected)
				default:
				}
				cancelSecond()
				if err := gate.Release(grant.Slot); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("updated request did not win capacity")
			}
		})
	}
}

func TestQueuedDispatchSharedPressureRecovery(t *testing.T) {
	for _, higherReady := range []bool{true, false} {
		t.Run(map[bool]string{true: "higher ready", false: "higher has no eligible work"}[higherReady], func(t *testing.T) {
			registry, err := NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(100000, 0)
			running, ok, err := registry.TryAcquire(t.Context(), ProjectCandidate{ID: "running", Rank: 3}, SlotRequest{State: "Todo"}, now)
			if err != nil || !ok {
				t.Fatalf("initial grant = %t, %v", ok, err)
			}
			registry.HostPressure().Update(func(p *HostPressureSnapshot) { p.IO.CapacityConstrained = true; p.IO.DispatchHeld = true })
			if release, allowed := registry.ReserveDispatch(); allowed {
				release()
				t.Fatal("native claim admitted under shared pressure")
			}
			results := map[string]<-chan DispatchResult{}
			for _, project := range []ProjectCandidate{{ID: "b", Rank: 2}, {ID: "a", Rank: 1}} {
				if project.ID == "a" && !higherReady {
					continue
				}
				priority := 1
				if project.ID == "a" {
					priority = 4
				}
				result, cancel, decision := registry.Submit(t.Context(), project, SlotRequest{State: "Todo", Priority: priority}, now, nil)
				t.Cleanup(cancel)
				results[project.ID] = result
				if decision.Reason != DispatchGateReasonPressureCapacityFull {
					t.Fatalf("pressure decision = %+v", decision)
				}
			}
			if registry.PoolSnapshotFor("running").Used != 1 {
				t.Fatal("pressure preempted running work")
			}
			if err := registry.Release(running); err != nil {
				t.Fatal(err)
			}
			for id, result := range results {
				select {
				case grant := <-result:
					t.Fatalf("%s granted under pressure: %+v", id, grant)
				default:
				}
			}
			registry.HostPressure().Update(func(p *HostPressureSnapshot) { p.IO.CapacityConstrained = false; p.IO.DispatchHeld = false })
			release, allowed := registry.ReserveDispatch()
			if !allowed {
				t.Fatal("native claim remained held after recovery")
			}
			release()
			registry.Update(results["b"], SlotRequest{State: "Todo", Priority: 1, ProjectRank: 2}, now.Add(time.Second))
			winner := "b"
			if higherReady {
				winner = "a"
			}
			select {
			case grant := <-results[winner]:
				if grant.Err != nil {
					t.Fatal(grant.Err)
				}
				if higherReady {
					select {
					case other := <-results["b"]:
						t.Fatalf("lower project bypassed rank: %+v", other)
					default:
					}
				}
				if err := registry.Release(grant.Slot); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("%s did not receive freed slot", winner)
			}
			if higherReady {
				select {
				case grant := <-results["b"]:
					if err := registry.Release(grant.Slot); err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("lower project did not receive next slot")
				}
			}
		})
	}
}

func TestQueuedDispatchEqualRankFairShare(t *testing.T) {
	type queuedProject struct {
		project  ProjectCandidate
		priority int
		age      time.Duration
		count    int
	}
	for _, tt := range []struct {
		name     string
		capacity int
		preheld  []ProjectCandidate
		queued   []queuedProject
		want     map[string]int
	}{
		{
			name:     "higher rank takes all slots before lower rank",
			capacity: 3,
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 1}, priority: 3, count: 3},
				{project: ProjectCandidate{ID: "beta", Rank: 2}, priority: 1, count: 2},
				{project: ProjectCandidate{ID: "gamma", Rank: 2}, priority: 1, count: 2},
			},
			want: map[string]int{"alpha": 3},
		},
		{
			name:     "two equal-rank projects split 2 slots evenly",
			capacity: 2,
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 2}, priority: 1, age: -time.Hour, count: 2},
				{project: ProjectCandidate{ID: "beta", Rank: 2}, priority: 3, age: time.Hour, count: 2},
			},
			want: map[string]int{"alpha": 1, "beta": 1},
		},
		{
			name:     "two equal-rank projects split 3 slots 2 and 1",
			capacity: 3,
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 2}, priority: 1, age: -time.Hour, count: 3},
				{project: ProjectCandidate{ID: "beta", Rank: 2}, priority: 3, age: time.Hour, count: 3},
			},
			want: map[string]int{"alpha": 2, "beta": 1},
		},
		{
			name:     "two equal-rank projects split 4 slots evenly",
			capacity: 4,
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 2}, priority: 1, count: 4},
				{project: ProjectCandidate{ID: "beta", Rank: 2}, priority: 3, count: 4},
			},
			want: map[string]int{"alpha": 2, "beta": 2},
		},
		{
			name:     "pre-existing active slot favors idle equal-rank peer",
			capacity: 2,
			preheld:  []ProjectCandidate{{ID: "alpha", Rank: 2}},
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 2}, priority: 1, age: -time.Hour, count: 1},
				{project: ProjectCandidate{ID: "beta", Rank: 2}, priority: 4, age: time.Hour, count: 1},
			},
			want: map[string]int{"beta": 1},
		},
		{
			name:     "rank 1 fills first then equal rank 2 projects split remainder",
			capacity: 4,
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 1}, priority: 4, count: 2},
				{project: ProjectCandidate{ID: "beta", Rank: 2}, priority: 1, count: 2},
				{project: ProjectCandidate{ID: "gamma", Rank: 2}, priority: 3, count: 2},
			},
			want: map[string]int{"alpha": 2, "beta": 1, "gamma": 1},
		},
		{
			name:     "three equal-rank projects split 6 slots evenly",
			capacity: 6,
			queued: []queuedProject{
				{project: ProjectCandidate{ID: "alpha", Rank: 1}, priority: 1, count: 3},
				{project: ProjectCandidate{ID: "beta", Rank: 1}, priority: 2, count: 3},
				{project: ProjectCandidate{ID: "gamma", Rank: 1}, priority: 3, count: 3},
			},
			want: map[string]int{"alpha": 2, "beta": 2, "gamma": 2},
		},
	} {
		for _, useRegistry := range []bool{false, true} {
			mode := "gate"
			if useRegistry {
				mode = "registry"
			}
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				global := NewGlobalDispatchGate(NewStrictPriority(Config{Capacity: tt.capacity}))
				var gate ProjectDispatchGate = global
				pause := global.PauseDispatch
				used := func() int { return global.PoolSnapshot().Used }
				if useRegistry {
					r, err := NewPoolRegistry([]PoolConfig{{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: tt.capacity}}}, nil)
					if err != nil {
						t.Fatal(err)
					}
					gate = r
					pause = r.PauseDispatch
					used = func() int { return r.PoolSnapshotFor("").Used }
				}
				now := time.Unix(100000, 0)
				held := make([]Slot, 0, len(tt.preheld))
				for _, project := range tt.preheld {
					slot, ok, err := gate.TryAcquire(t.Context(), project, SlotRequest{State: "Todo"}, now)
					if err != nil || !ok {
						t.Fatalf("preheld grant for %s = %t, %v", project.ID, ok, err)
					}
					held = append(held, slot)
				}
				resume := pause()
				type pendingResult struct {
					projectID string
					result    <-chan DispatchResult
					cancel    func()
				}
				var submitted []pendingResult
				for _, item := range tt.queued {
					for i := range item.count {
						req := SlotRequest{
							State:     "Todo",
							Priority:  item.priority,
							CreatedAt: now.Add(item.age).Add(time.Duration(i) * time.Second),
							IssueID:   fmt.Sprintf("%s-%d", item.project.ID, i),
						}
						result, cancel, decision := gate.(QueuedProjectDispatchGate).Submit(t.Context(), item.project, req, now, nil)
						if decision.Reason != DispatchGateReasonPaused {
							t.Fatalf("paused submit decision = %+v", decision)
						}
						submitted = append(submitted, pendingResult{
							projectID: item.project.ID,
							result:    result,
							cancel:    cancel,
						})
					}
				}
				resume()
				got := map[string]int{}
				var grantedSlots []Slot
				for _, item := range submitted {
					item.cancel()
					select {
					case grant := <-item.result:
						if grant.Err != nil || grant.Slot == (Slot{}) {
							t.Fatalf("grant for %s = %+v", item.projectID, grant)
						}
						got[item.projectID]++
						grantedSlots = append(grantedSlots, grant.Slot)
					default:
					}
				}
				if !maps.Equal(got, tt.want) {
					t.Fatalf("grants = %v, want %v", got, tt.want)
				}
				for _, slot := range grantedSlots {
					if err := gate.Release(slot); err != nil {
						t.Fatal(err)
					}
				}
				for _, slot := range held {
					if err := gate.Release(slot); err != nil {
						t.Fatal(err)
					}
				}
				if gotUsed := used(); gotUsed != 0 {
					t.Fatalf("used after release = %d", gotUsed)
				}
			})
		}
	}
}

func TestQueuedDispatchEqualRankFairShareCountsDrainingPoolSlots(t *testing.T) {
	r, err := NewPoolRegistry([]PoolConfig{
		{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}},
		{Name: "old", Scheduler: Config{Kind: "strict", Capacity: 1}},
	}, []ProjectCandidate{
		{ID: "alpha", Rank: 1, Pool: "old"},
		{ID: "beta", Rank: 1, Pool: DefaultPoolName},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100000, 0)
	held, ok, err := r.TryAcquire(t.Context(), ProjectCandidate{ID: "alpha", Rank: 1, Pool: "old"}, SlotRequest{State: "Todo", PressureCapacity: 2}, now)
	if err != nil || !ok {
		t.Fatalf("initial alpha grant = %t, %v", ok, err)
	}
	if err := r.Reconfigure([]PoolConfig{
		{Name: DefaultPoolName, Scheduler: Config{Kind: "strict", Capacity: 1}},
	}, []ProjectCandidate{
		{ID: "alpha", Rank: 1, Pool: DefaultPoolName},
		{ID: "beta", Rank: 1, Pool: DefaultPoolName},
	}); err != nil {
		t.Fatal(err)
	}
	resume := r.PauseDispatch()
	alphaRes, alphaCancel, alphaDecision := r.Submit(t.Context(), ProjectCandidate{ID: "alpha", Rank: 1, Pool: DefaultPoolName}, SlotRequest{
		State:            "Todo",
		Priority:         1,
		CreatedAt:        now.Add(-time.Hour),
		IssueID:          "alpha-2",
		PressureCapacity: 2,
	}, now, nil)
	if alphaDecision.Reason != DispatchGateReasonPaused {
		t.Fatalf("alpha paused decision = %+v", alphaDecision)
	}
	betaRes, betaCancel, betaDecision := r.Submit(t.Context(), ProjectCandidate{ID: "beta", Rank: 1, Pool: DefaultPoolName}, SlotRequest{
		State:            "Todo",
		Priority:         3,
		CreatedAt:        now.Add(time.Hour),
		IssueID:          "beta-1",
		PressureCapacity: 2,
	}, now, nil)
	if betaDecision.Reason != DispatchGateReasonPaused {
		t.Fatalf("beta paused decision = %+v", betaDecision)
	}
	resume()
	alphaCancel()
	betaCancel()

	var betaSlot Slot
	select {
	case grant := <-betaRes:
		if grant.Err != nil || grant.Slot == (Slot{}) {
			t.Fatalf("beta grant = %+v", grant)
		}
		betaSlot = grant.Slot
	default:
		t.Fatal("expected beta to receive the default pool slot while alpha holds a draining slot")
	}
	select {
	case grant := <-alphaRes:
		t.Fatalf("alpha unexpectedly received a second slot: %+v", grant)
	default:
	}

	if err := r.Release(betaSlot); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(held); err != nil {
		t.Fatal(err)
	}
	for _, snap := range r.PoolSnapshots() {
		if snap.Used != 0 {
			t.Fatalf("pool %q still has used=%d after release", snap.Name, snap.Used)
		}
	}
}
