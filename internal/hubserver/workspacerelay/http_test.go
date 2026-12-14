package workspacerelay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

func TestRelayFrameAuthorityDeadline(t *testing.T) {
	const budget = 25 * time.Second
	for _, tc := range []struct {
		name   string
		caller time.Duration
		want   time.Duration
	}{
		{name: "connection without a deadline", want: budget},
		{name: "caller deadline", caller: time.Minute, want: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.caller > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.caller)
					defer cancel()
				}
				w := HTTP{HTTPDeps: HTTPDeps{
					RequestBudget: budget,
					Logger:        slog.New(slog.DiscardHandler),
					Repository: func() tenantstore.Repository {
						return relayDeadlineRepository{read: func(ctx context.Context) error {
							deadline, ok := ctx.Deadline()
							if !ok || time.Until(deadline) != tc.want {
								t.Fatalf("authority read deadline present = %t, time remaining = %s, want %s", ok, time.Until(deadline), tc.want)
							}
							<-ctx.Done()
							return ctx.Err()
						}}
					},
				}}
				connection := &Connection{Out: make(chan Outbound, 1), Done: make(chan struct{})}
				w.HandlePersonFrame(ctx, connection, workspacehub.Record{}, workspacesession.Frame{Type: workspacesession.TypeResume})
				select {
				case message := <-connection.Out:
					if message.Final != workspacesession.CodeRevoked {
						t.Errorf("connection close reason = %q, want %q", message.Final, workspacesession.CodeRevoked)
					}
				default:
					t.Error("authority deadline did not close the connection")
				}
			})
		})
	}
}

type relayDeadlineRepository struct {
	tenantstore.Repository
	read func(context.Context) error
}

func (r relayDeadlineRepository) ReadTenant(ctx context.Context, _ tracker.OrganizationID, _ corestore.Workload, _ func(tenantstore.Reader) error) error {
	return r.read(ctx)
}

func TestCloseRelayAuditDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "active caller"},
		{name: "disconnected caller", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					cancel()
				}
				called := false
				w := HTTP{HTTPDeps: HTTPDeps{
					Clock: time.Now,
					AccessWrite: func(ctx context.Context, _ tracker.OrganizationID, _ func(tenantstore.Writer) error) error {
						called = true
						deadline, ok := ctx.Deadline()
						if !ok || time.Until(deadline) != hubapi.DefaultCleanupBudget {
							t.Fatalf("audit deadline present = %t, time remaining = %s, want %s", ok, time.Until(deadline), hubapi.DefaultCleanupBudget)
						}
						if err := ctx.Err(); err != nil {
							t.Fatalf("audit started with canceled context: %v", err)
						}
						<-ctx.Done()
						if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
							t.Errorf("audit context stopped with %v, want deadline exceeded", ctx.Err())
						}
						return nil
					},
				}}
				w.CloseRelayAudit(ctx, workspacehub.Record{}, &Connection{AuditID: "example"}, "person_closed")
				if !called {
					t.Error("audit cleanup did not reach the writer")
				}
			})
		})
	}
}

func TestReadOperatorFilesCallerDeadline(t *testing.T) {
	const budget = 30 * time.Second
	const readTime = 20 * time.Second
	for _, tc := range []struct {
		name                      string
		caller, cancelAt, elapsed time.Duration
		readErr                   error
	}{
		{name: "caller deadline", caller: budget, elapsed: readTime},
		{name: "configured budget", elapsed: readTime},
		{name: "caller cancellation", caller: budget, cancelAt: time.Second, elapsed: time.Second, readErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.caller > 0 {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tc.caller)
					defer stop()
				}
				started := time.Now()
				identity := operatortool.Identity{PrincipalID: "example", OrganizationID: "org_example", CredentialID: "key_example"}
				ctx = operatortool.WithConnection(ctx, operatortool.Connection{
					Identity: identity,
					Resolve: func(context.Context) (operatortool.Authority, error) {
						return operatortool.Authority{Identity: identity, Check: func(ctx context.Context, _ operatortool.Requirement) error {
							return ctx.Err()
						}}, nil
					},
				})
				record := workspacehub.Record{ID: "ws_example", OrganizationID: "org_example", ProjectID: "prj_example", State: workspacesession.StateReady,
					Capabilities: &workspacesession.Capabilities{Files: true}}
				relay := New(Deps{MemoryBytes: 1 << 20})
				runner := &Connection{WorkspaceID: record.ID, Out: make(chan Outbound, WriteQueue), Done: make(chan struct{})}
				if _, err := relay.AttachRunner(runner); err != nil {
					t.Fatal(err)
				}
				var reads int
				var firstReadErr error
				repository := operatorFileRepository{reader: operatorFileReader{read: func(ctx context.Context) (postgres.WorkspaceSession, error) {
					reads++
					if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(started.Add(budget)) {
						t.Errorf("workspace authorization deadline = %v, want %v", deadline, started.Add(budget))
					}
					if reads == 1 {
						if tc.cancelAt > 0 {
							timer := time.AfterFunc(tc.cancelAt, cancel)
							defer timer.Stop()
						}
						timer := time.NewTimer(readTime)
						defer timer.Stop()
						select {
						case <-ctx.Done():
							firstReadErr = ctx.Err()
							return postgres.WorkspaceSession{}, firstReadErr
						case <-timer.C:
						}
					}
					return postgres.WorkspaceSession{State: record.State}, nil
				}}}
				w := HTTP{HTTPDeps: HTTPDeps{
					RequestBudget:     budget,
					Relay:             relay,
					Clock:             time.Now,
					Logger:            slog.New(slog.DiscardHandler),
					RequireWorkspaces: func() error { return nil },
					Repository:        func() tenantstore.Repository { return repository },
					ReadOperatorWorkspace: func(ctx context.Context, _ hubscope.NativeScope, _ string) (workspacehub.Record, error) {
						if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(started.Add(budget)) {
							t.Errorf("workspace lookup deadline = %v, want %v", deadline, started.Add(budget))
						}
						return record, ctx.Err()
					},
					AccessWrite: func(context.Context, tracker.OrganizationID, func(tenantstore.Writer) error) error { return nil },
				}}
				payload, err := workspacesession.Encode(workspacesession.FilesContent{Path: "example.txt", Data: "example", Size: 7})
				if err != nil {
					t.Fatal(err)
				}
				runnerStopped := make(chan struct{})
				go func() {
					defer close(runnerStopped)
					select {
					case request := <-runner.Out:
						if request.Frame.Type != workspacesession.TypeFilesRead {
							t.Errorf("runner request type = %s, want file read", request.Frame.Type)
							return
						}
						w.HandleRunnerFrame(ctx, runner, workspacesession.Frame{
							Channel: workspacesession.ChannelFiles, Stream: request.Frame.Stream, Type: workspacesession.TypeFilesContent, Payload: payload,
						})
					case <-ctx.Done():
					}
				}()
				defer func() {
					cancel()
					<-runnerStopped
				}()
				result, err := w.ReadOperatorFiles(ctx, hubscope.NativeScope{Organization: record.OrganizationID}, "workspace_file_read",
					operatortool.WorkspaceArguments{WorkspaceID: record.ID, Path: "example.txt"})
				if elapsed := time.Since(started); elapsed != tc.elapsed || !errors.Is(firstReadErr, tc.readErr) {
					t.Errorf("file read took %s, workspace authorization returned %v, want %s and %v", elapsed, firstReadErr, tc.elapsed, tc.readErr)
				}
				if tc.readErr != nil {
					if len(result) != 0 || !errors.Is(err, workspacehub.ErrOperationUnavailable) || reads != 1 {
						t.Errorf("canceled file read returned data or continued authorization: bytes=%d err=%v reads=%d", len(result), err, reads)
					}
					return
				}
				var response struct {
					Status string
					Result workspacesession.FilesContent
				}
				if err != nil || json.Unmarshal(result, &response) != nil || response.Status != "available" || response.Result.Data != "example" || reads != 2 {
					t.Errorf("file read returned %s, err=%v, authority reads=%d", result, err, reads)
				}
			})
		})
	}
}

type operatorFileRepository struct {
	tenantstore.Repository
	reader operatorFileReader
}

func (r operatorFileRepository) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, read func(tenantstore.Reader) error) error {
	return read(r.reader)
}

type operatorFileReader struct {
	tenantstore.Reader
	postgres.WorkspaceReader
	read func(context.Context) (postgres.WorkspaceSession, error)
}

func (r operatorFileReader) WorkspaceSession(ctx context.Context, _ tracker.ProjectID, _ string) (postgres.WorkspaceSession, error) {
	return r.read(ctx)
}

func (operatorFileReader) IsWorkspaceWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (bool, error) {
	return false, nil
}

type relayAuthRepository struct {
	tenantstore.Repository
	reader relayAuthReader
}

func (r relayAuthRepository) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, read func(tenantstore.Reader) error) error {
	return read(r.reader)
}

type relayAuthReader struct {
	tenantstore.Reader
	postgres.WorkspaceReader
	workspace  postgres.WorkspaceSession
	credential *accessstore.Credential
	member     *accessstore.Member
	grant      *accessstore.ProjectGrant
	session    *accessstore.Session
}

func (r relayAuthReader) WorkspaceSession(_ context.Context, _ tracker.ProjectID, _ string) (postgres.WorkspaceSession, error) {
	return r.workspace, nil
}

func (relayAuthReader) IsWorkspaceWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (bool, error) {
	return false, nil
}

func (r relayAuthReader) AccessCredential(_ context.Context, id string) (accessstore.Credential, error) {
	if r.credential == nil || r.credential.ID != id {
		return accessstore.Credential{}, corestore.ErrNotFound
	}
	return *r.credential, nil
}

func (r relayAuthReader) AccessMember(_ context.Context, userID string) (accessstore.Member, error) {
	if r.member == nil || r.member.UserID != userID {
		return accessstore.Member{}, corestore.ErrNotFound
	}
	return *r.member, nil
}

func (r relayAuthReader) AccessProjectGrant(_ context.Context, userID string, projectID tracker.ProjectID, _ string) (accessstore.ProjectGrant, error) {
	if r.grant == nil || r.grant.UserID != userID || r.grant.ProjectID != projectID {
		return accessstore.ProjectGrant{}, corestore.ErrNotFound
	}
	return *r.grant, nil
}

func (r relayAuthReader) AccessSession(_ context.Context, hash string) (accessstore.Session, error) {
	if r.session == nil || r.session.Hash != hash {
		return accessstore.Session{}, corestore.ErrNotFound
	}
	return *r.session, nil
}

func TestRefuseRelayWriteAuthorizationMatrix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	revokedAt := now.Add(-time.Minute)
	record := workspacehub.Record{
		ID:             "ws_example",
		OrganizationID: "org_example",
		ProjectID:      "prj_example",
		State:          workspacesession.StateReady,
	}
	gitCommit := workspacesession.Frame{Channel: workspacesession.ChannelGit, Type: workspacesession.TypeGitCommit}
	gitPush := workspacesession.Frame{Channel: workspacesession.ChannelGit, Type: workspacesession.TypeGitPush}
	execRun := workspacesession.Frame{Channel: workspacesession.ChannelExec, Type: workspacesession.TypeExecRun}

	tests := []struct {
		name      string
		hostedHub bool
		isolation string
		conn      *Connection
		reader    relayAuthReader
		frames    []workspacesession.Frame
		wantCode  string
	}{
		{
			name:      "hosted member with CanWrite and without ManageRunner is refused on exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_1", Hosted: true, SessionHash: "sess_1",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				member: &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:  &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: false},
			},
			frames:   []workspacesession.Frame{execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "hosted member with CanWrite and without ManageRunner is allowed on git.commit and git.push",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_2", Hosted: true, SessionHash: "sess_2",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				member: &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:  &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: false},
			},
			frames:   []workspacesession.Frame{gitCommit, gitPush},
			wantCode: "",
		},
		{
			name:      "support actor outside container isolation is refused on exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationUser,
			conn: &Connection{
				ID: "relayconn_3", Hosted: true, SessionHash: "sess_3",
				Subject: "user_1", HostedRole: "owner", SupportReason: "ticket-42",
			},
			reader: relayAuthReader{
				member: &accessstore.Member{UserID: "user_1", Role: "owner", Active: true},
				grant:  &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "support actor at container isolation is allowed on exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_4", Hosted: true, SessionHash: "sess_4",
				Subject: "user_1", HostedRole: "admin", SupportReason: "ticket-42",
			},
			reader: relayAuthReader{
				member: &accessstore.Member{UserID: "user_1", Role: "admin", Active: true},
				grant:  &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{execRun},
			wantCode: "",
		},
		{
			name:      "hosted member under user isolation is refused on exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationUser,
			conn: &Connection{
				ID: "relayconn_5", Hosted: true, SessionHash: "sess_5",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				member: &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:  &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "hosted API key with read-only project grant is refused on git.commit, git.push, and exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_6", Hosted: true, CredentialID: "key_1", CredentialHash: "hash_1",
				HostedKeyScope: apikey.ScopeWrite, Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				credential: &accessstore.Credential{ID: "key_1", Hash: "hash_1", KeyScope: string(apikey.ScopeWrite), CreatedAt: now.Add(-time.Hour)},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: false, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{gitCommit, gitPush, execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "hosted API key with read-only key scope is refused on git.commit, git.push, and exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_7", Hosted: true, CredentialID: "key_2", CredentialHash: "hash_2",
				HostedKeyScope: apikey.ScopeRead, Subject: "user_1", HostedRole: "owner",
			},
			reader: relayAuthReader{
				credential: &accessstore.Credential{ID: "key_2", Hash: "hash_2", KeyScope: string(apikey.ScopeRead), CreatedAt: now.Add(-time.Hour)},
				member:     &accessstore.Member{UserID: "user_1", Role: "owner", Active: true},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{gitCommit, gitPush, execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "revoked hosted API key is refused on git.commit and exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_8", Hosted: true, CredentialID: "key_3", CredentialHash: "hash_3",
				HostedKeyScope: apikey.ScopeWrite, Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				credential: &accessstore.Credential{ID: "key_3", Hash: "hash_3", KeyScope: string(apikey.ScopeWrite), CreatedAt: now.Add(-time.Hour), RevokedAt: &revokedAt},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{gitCommit, execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "active hosted API key with write scope and runner grant is allowed on git and exec.run",
			hostedHub: true,
			isolation: workspacesession.IsolationContainer,
			conn: &Connection{
				ID: "relayconn_9", Hosted: true, CredentialID: "key_4", CredentialHash: "hash_4",
				HostedKeyScope: apikey.ScopeWrite, Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				credential: &accessstore.Credential{ID: "key_4", Hash: "hash_4", KeyScope: string(apikey.ScopeWrite), CreatedAt: now.Add(-time.Hour)},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
			},
			frames:   []workspacesession.Frame{gitCommit, gitPush, execRun},
			wantCode: "",
		},
		{
			name:      "non-hosted token with read-only key scope is refused on git.commit and exec.run",
			hostedHub: false,
			conn: &Connection{
				ID: "relayconn_10", CredentialID: "local_1", CredentialHash: "local_hash_1",
				TokenScope: hubapi.APIScopeOperator, HostedKeyScope: apikey.ScopeRead,
			},
			reader: relayAuthReader{
				credential: &accessstore.Credential{ID: "local_1", Hash: "local_hash_1", Scope: string(hubapi.APIScopeOperator), KeyScope: string(apikey.ScopeRead), CreatedAt: now.Add(-time.Hour)},
			},
			frames:   []workspacesession.Frame{gitCommit, gitPush, execRun},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "non-hosted operator token with write scope is allowed on git.commit and exec.run",
			hostedHub: false,
			conn: &Connection{
				ID: "relayconn_11", CredentialID: "local_2", CredentialHash: "local_hash_2",
				TokenScope: hubapi.APIScopeOperator, HostedKeyScope: apikey.ScopeWrite,
			},
			reader: relayAuthReader{
				credential: &accessstore.Credential{ID: "local_2", Hash: "local_hash_2", Scope: string(hubapi.APIScopeOperator), KeyScope: string(apikey.ScopeWrite), CreatedAt: now.Add(-time.Hour)},
			},
			frames:   []workspacesession.Frame{gitCommit, gitPush, execRun},
			wantCode: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := &HTTP{HTTPDeps: HTTPDeps{
				Hosted: func() bool { return tc.hostedHub },
				Clock:  func() time.Time { return now },
				Logger: slog.New(slog.DiscardHandler),
				TerminalConfig: func() workspacehub.TerminalConfig {
					return workspacehub.TerminalConfig{Enabled: true, Isolation: tc.isolation}
				},
				AccessRead: func(_ context.Context, _ tracker.OrganizationID, read func(tenantstore.Reader) error) error {
					return read(tc.reader)
				},
			}}
			for _, frame := range tc.frames {
				if got := w.RefuseRelayWrite(t.Context(), record, tc.conn, frame); got != tc.wantCode {
					t.Errorf("RefuseRelayWrite(%s/%s) = %q, want %q", frame.Channel, frame.Type, got, tc.wantCode)
				}
			}
		})
	}
}

func TestRefuseTerminalRejectsHostedAPIKey(t *testing.T) {
	t.Parallel()
	record := workspacehub.Record{
		ID:             "ws_example",
		OrganizationID: "org_example",
		ProjectID:      "prj_example",
		State:          workspacesession.StateReady,
	}
	terminalOpen := workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Type: workspacesession.TypeTerminalOpen}
	terminalInput := workspacesession.Frame{Channel: workspacesession.ChannelTerminal, Type: workspacesession.TypeTerminalInput}

	tests := []struct {
		name      string
		hostedHub bool
		conn      *Connection
		wantCode  string
	}{
		{
			name:      "hosted API key principal is refused on terminal frames",
			hostedHub: true,
			conn: &Connection{
				ID: "relayconn_key", Hosted: true, CredentialID: "key_1",
				HostedKeyScope: apikey.ScopeAdmin, Subject: "user_1", HostedRole: "owner",
			},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "non-session token on hosted hub is refused on terminal frames",
			hostedHub: true,
			conn: &Connection{
				ID: "relayconn_token", CredentialID: "key_2", HostedKeyScope: apikey.ScopeAdmin,
			},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "local token with read-only key scope is refused on terminal frames",
			hostedHub: false,
			conn: &Connection{
				ID: "relayconn_local_ro", CredentialID: "local_1", HostedKeyScope: apikey.ScopeRead,
			},
			wantCode: workspacesession.CodeForbidden,
		},
		{
			name:      "local operator token without hosted mode is allowed on terminal frames",
			hostedHub: false,
			conn: &Connection{
				ID: "relayconn_local_rw", CredentialID: "local_2",
			},
			wantCode: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := &HTTP{HTTPDeps: HTTPDeps{
				Hosted: func() bool { return tc.hostedHub },
				Logger: slog.New(slog.DiscardHandler),
				TerminalConfig: func() workspacehub.TerminalConfig {
					return workspacehub.TerminalConfig{Enabled: true, Isolation: workspacesession.IsolationContainer}
				},
				AccessRead: func(_ context.Context, _ tracker.OrganizationID, read func(tenantstore.Reader) error) error {
					return read(relayAuthReader{
						member: &accessstore.Member{UserID: "user_1", Role: "owner", Active: true},
						grant:  &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true, ManageRunner: true},
					})
				},
			}}
			for _, frame := range []workspacesession.Frame{terminalOpen, terminalInput} {
				if got := w.RefuseTerminal(t.Context(), record, tc.conn, frame); got != tc.wantCode {
					t.Errorf("RefuseTerminal(%s) = %q, want %q", frame.Type, got, tc.wantCode)
				}
			}
		})
	}
}

func TestRevalidatePersonLocallyChecksHostedAPIKeys(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	revokedAt := now.Add(-time.Minute)
	record := workspacehub.Record{
		ID:             "ws_example",
		OrganizationID: "org_example",
		ProjectID:      "prj_example",
		State:          workspacesession.StateReady,
	}
	liveWorkspace := postgres.WorkspaceSession{
		ID:             record.ID,
		OrganizationID: record.OrganizationID,
		ProjectID:      record.ProjectID,
		State:          workspacesession.StateReady,
	}

	tests := []struct {
		name    string
		conn    *Connection
		reader  relayAuthReader
		wantErr bool
	}{
		{
			name: "active hosted API key with active member and grant passes",
			conn: &Connection{
				ID: "relayconn_ok", Hosted: true, CredentialID: "key_1", CredentialHash: "hash_1",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				workspace:  liveWorkspace,
				credential: &accessstore.Credential{ID: "key_1", Hash: "hash_1", CreatedAt: now.Add(-time.Hour)},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: false},
			},
			wantErr: false,
		},
		{
			name: "revoked hosted API key fails revalidation",
			conn: &Connection{
				ID: "relayconn_revoked", Hosted: true, CredentialID: "key_1", CredentialHash: "hash_1",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				workspace:  liveWorkspace,
				credential: &accessstore.Credential{ID: "key_1", Hash: "hash_1", CreatedAt: now.Add(-time.Hour), RevokedAt: &revokedAt},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true},
			},
			wantErr: true,
		},
		{
			name: "hosted API key with inactive member fails revalidation",
			conn: &Connection{
				ID: "relayconn_inactive", Hosted: true, CredentialID: "key_1", CredentialHash: "hash_1",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				workspace:  liveWorkspace,
				credential: &accessstore.Credential{ID: "key_1", Hash: "hash_1", CreatedAt: now.Add(-time.Hour)},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: false},
				grant:      &accessstore.ProjectGrant{UserID: "user_1", ProjectID: record.ProjectID, CanWrite: true},
			},
			wantErr: true,
		},
		{
			name: "hosted API key with withdrawn project grant fails revalidation",
			conn: &Connection{
				ID: "relayconn_nogrant", Hosted: true, CredentialID: "key_1", CredentialHash: "hash_1",
				Subject: "user_1", HostedRole: "member",
			},
			reader: relayAuthReader{
				workspace:  liveWorkspace,
				credential: &accessstore.Credential{ID: "key_1", Hash: "hash_1", CreatedAt: now.Add(-time.Hour)},
				member:     &accessstore.Member{UserID: "user_1", Role: "member", Active: true},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := &HTTP{HTTPDeps: HTTPDeps{
				Hosted: func() bool { return true },
				Clock:  func() time.Time { return now },
				Repository: func() tenantstore.Repository {
					return relayAuthRepository{reader: tc.reader}
				},
			}}
			err := w.RevalidatePersonLocally(t.Context(), record, tc.conn)
			if (err != nil) != tc.wantErr {
				t.Fatalf("RevalidatePersonLocally() err = %v, wantErr = %t", err, tc.wantErr)
			}
		})
	}
}
