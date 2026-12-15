package hubserver

import (
	"context"
	"encoding/json"
	"net/url"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/boardops"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/operatorcommands"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

func (s *Service) executeWorkBoard(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	deps := operatorcommands.WorkBoardDeps{
		EncodeState: func(archived bool, window string) ([]byte, error) {
			state := defaultWorkBoardState()
			state.Archived = archived
			if window != "" {
				state.CompletedWindow = window
			}
			return json.Marshal(state)
		},
		ReadBoard: func(ctx context.Context, credential hubapi.APICredential, organization string, params url.Values) (*boardview.CompactBoard, error) {
			request, err := parseWorkBoardRequest(params)
			if err != nil {
				return nil, err
			}
			request.Budget = operatortool.MaxResultBytes - 16<<10
			view, err := s.readWorkBoardFor(ctx, credential, organization, request)
			return view.Compact, err
		},
	}
	return deps.Read(ctx, call)
}

func (s *Service) executeWaitForChanges(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	hooks := boardops.WaitHooks{WorkPage: s.workPageService()}
	if origin, ok := ctx.Value(hubscope.OperatorEntryOriginKey{}).(string); ok && origin != "" && s.hostedShared() && s.config.Hosted.SharedEntry.ResolveKey != nil {
		hooks.Revalidate = func(ctx context.Context, scope hubscope.NativeScope) (hubscope.NativeScope, error) {
			credential, err := s.currentEntryOriginCredential(ctx, origin)
			if err != nil {
				return hubscope.NativeScope{}, err
			}
			if !hubscope.HostedKeyAllows(credential.HostedKeyScope, apikey.ScopeRead) {
				return hubscope.NativeScope{}, &apikey.Refusal{Code: "key_permission_denied", Message: "The key permission does not allow this call"}
			}
			if !hubscope.HostedRoleAllows(credential.HostedRole, apikey.ScopeRead, operatortool.WaitForChanges) {
				return hubscope.NativeScope{}, &apikey.Refusal{Code: "role_denied", Message: "The current organization role does not allow this call"}
			}
			if credential.EntryKey != nil && !credential.EntryKey.Allows(string(scope.Project)) {
				return hubscope.NativeScope{}, &apikey.Refusal{Code: "key_project_denied", Message: "The project is outside this key's access context"}
			}
			scope.Credential = credential
			return scope, nil
		}
		hooks.RevalidateRunner = func(ctx context.Context, scope hubscope.NativeScope) (hubscope.NativeScope, error) {
			credential, err := s.currentEntryOriginCredential(ctx, origin)
			if err != nil {
				return hubscope.NativeScope{}, err
			}
			if !hubscope.HostedKeyAllows(credential.HostedKeyScope, apikey.ScopeAdmin) {
				return hubscope.NativeScope{}, &apikey.Refusal{Code: "key_permission_denied", Message: "The key permission does not allow this call"}
			}
			if credential.EntryKey != nil && (credential.EntryKey.Access != "all" || len(credential.EntryKey.BlockedProjects) > 0) {
				return hubscope.NativeScope{}, &apikey.Refusal{Code: "key_project_denied", Message: "The runner fleet is outside this key's access context"}
			}
			if credential.HostedRole != "owner" && credential.HostedRole != "admin" && credential.HostedRole != "member" {
				return hubscope.NativeScope{}, &apikey.Refusal{Code: "role_denied", Message: "The current organization role does not allow this call"}
			}
			scope.Credential = credential
			return scope, nil
		}
	}
	if d := s.dashboard; d != nil {
		hooks.Register = func(reg boardops.WaitRegistration) (<-chan struct{}, func(), bool) {
			sub := &dashboardSubscription{scope: reg.Scope, sequence: reg.Sequence, grantVersion: reg.GrantVersion, access: reg.Access, waiter: reg.Waiter}
			if !d.add(sub) {
				return nil, nil, false
			}
			return sub.done, func() { d.remove(sub) }, true
		}
		hooks.RegisterRunner = func(reg boardops.RunnerWaitRegistration) (<-chan struct{}, func(), bool) {
			sub := &dashboardSubscription{scope: reg.Scope, sequence: reg.Sequence, grantVersion: reg.GrantVersion, access: reg.Access, runnerWaiter: reg.Waiter, nextTransition: reg.NextTransition}
			if !d.add(sub) {
				return nil, nil, false
			}
			return sub.done, func() { d.remove(sub) }, true
		}
		hooks.NewTimer = func(dur time.Duration) (<-chan time.Time, func()) {
			timer := d.config.NewTimer(dur)
			return timer.C, timer.Stop
		}
	}
	return s.boardOps().ExecuteWaitForChanges(ctx, call, hooks)
}

func (s *Service) deliverBoardWaiter(ctx context.Context, d *dashboardDelivery, sub *dashboardSubscription) (bool, error) {
	seq, grant, terminal, more, err := s.boardOps().DeliverBoardWaiter(ctx, sub.scope, sub.waiter, d.config.PageSize, s.workPageService())
	if err != nil {
		return false, err
	}
	sub.sequence, sub.grantVersion, sub.terminal = seq, grant, terminal
	return more, nil
}

func (s *Service) deliverRunnerWaiter(ctx context.Context, d *dashboardDelivery, sub *dashboardSubscription) (bool, error) {
	seq, grant, nextTransition, terminal, more, err := s.boardOps().DeliverRunnerWaiter(ctx, sub.scope, sub.runnerWaiter, d.config.PageSize, s.workPageService())
	if err != nil {
		return false, err
	}
	sub.sequence, sub.grantVersion, sub.nextTransition, sub.terminal = seq, grant, nextTransition, terminal
	return more, nil
}
