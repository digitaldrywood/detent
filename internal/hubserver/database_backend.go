package hubserver

import (
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubconfig"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/requestmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type DatabaseBackend = hubconfig.DatabaseBackend

const DatabasePostgres = hubconfig.DatabasePostgres

var ErrDatabaseBackend = hubconfig.ErrDatabaseBackend
var ErrPostgresServingUnavailable = errors.New("PostgreSQL Hub serving requires the remaining storage owners to be ported")

func validateDatabaseBackend(cfg Config) error {
	return cfg.ValidateDatabaseBackend()
}

func openPostgresDatabase(ctx context.Context, cfg postgres.Config) (*database, error) {
	migrations, err := postgres.MigrationFiles()
	if err != nil {
		return nil, err
	}
	repository, err := postgres.Open(ctx, cfg, migrations)
	if err != nil {
		return nil, err
	}
	version, err := postgres.LatestSchemaVersion()
	if err != nil {
		return nil, errors.Join(err, repository.Close())
	}
	fingerprint, err := postgres.LatestSchemaFingerprint()
	if err != nil {
		return nil, errors.Join(err, repository.Close())
	}
	return &database{postgres: repository, schemaVersion: version, schemaFingerprint: fingerprint, dashboardCommitted: boardCommitChannel(repository)}, nil
}

const maxActionSweepCursors = 16384

type actionSweepCursor struct {
	organization tracker.OrganizationID
	generation   int64
	project      tracker.ProjectID
	id           string
}

type HostedRuntime struct {
	database           *database
	startedAt          time.Time
	runnerWindows      *requestmetrics.RunnerWindows
	actionSweepMu      sync.Mutex
	actionSweepOrder   list.List
	actionSweepCursors map[tracker.OrganizationID]*list.Element
}

func OpenHostedRuntime(ctx context.Context, cfg postgres.Config) (*HostedRuntime, error) {
	db, err := openPostgresDatabase(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &HostedRuntime{
		database:           db,
		startedAt:          time.Now().UTC(),
		runnerWindows:      requestmetrics.NewRunnerWindows(),
		actionSweepCursors: make(map[tracker.OrganizationID]*list.Element),
	}, nil
}

func (h *HostedRuntime) actionSweepCursor(organization tracker.OrganizationID, generation int64) (tracker.ProjectID, string) {
	if h == nil {
		return "", ""
	}
	h.actionSweepMu.Lock()
	defer h.actionSweepMu.Unlock()
	elem := h.actionSweepCursors[organization]
	if elem == nil {
		return "", ""
	}
	cursor, ok := elem.Value.(actionSweepCursor)
	if !ok || cursor.generation != generation {
		return "", ""
	}
	h.actionSweepOrder.MoveToBack(elem)
	return cursor.project, cursor.id
}

func (h *HostedRuntime) setActionSweepCursor(organization tracker.OrganizationID, generation int64, project tracker.ProjectID, id string) {
	if h == nil {
		return
	}
	h.actionSweepMu.Lock()
	defer h.actionSweepMu.Unlock()
	if elem := h.actionSweepCursors[organization]; elem != nil {
		if project == "" && id == "" {
			if existing, ok := elem.Value.(actionSweepCursor); ok && existing.generation == generation {
				h.actionSweepOrder.Remove(elem)
				delete(h.actionSweepCursors, organization)
			}
			return
		}
		if existing, ok := elem.Value.(actionSweepCursor); ok && generation < existing.generation {
			return
		}
		elem.Value = actionSweepCursor{organization: organization, generation: generation, project: project, id: id}
		h.actionSweepOrder.MoveToBack(elem)
		return
	}
	if project == "" && id == "" {
		return
	}
	for len(h.actionSweepCursors) >= maxActionSweepCursors {
		oldest := h.actionSweepOrder.Front()
		if oldest == nil {
			break
		}
		h.actionSweepOrder.Remove(oldest)
		if entry, ok := oldest.Value.(actionSweepCursor); ok {
			delete(h.actionSweepCursors, entry.organization)
		}
	}
	h.actionSweepCursors[organization] = h.actionSweepOrder.PushBack(actionSweepCursor{
		organization: organization,
		generation:   generation,
		project:      project,
		id:           id,
	})
}

func hostedBindsSharedOrganization(cfg *hostedplans.HostedConfig, organization string) bool {
	return cfg != nil && cfg.SharedEntry != nil && organization != "" && cfg.OrganizationID == organization && cfg.SharedEntry.Generation > 0
}

func (h *HostedRuntime) ProvisionTenant(ctx context.Context, organization tracker.OrganizationID, name, slug string, cfg Config) error {
	if !hostedBindsSharedOrganization(cfg.Hosted, string(organization)) || cfg.SecretKeys == nil {
		return ErrHostedDatabaseBinding
	}
	if err := hostedplans.ValidateHostedConfig(cfg.Hosted); err != nil {
		return err
	}
	cfg = cfg.Normalized()
	view, err := h.database.postgres.ForOrganization(organization, cfg.Hosted.SharedEntry.Generation, 0)
	if err != nil {
		return err
	}
	writeErr := view.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
		_, err := w.AccessOrganization(ctx)
		if err == nil || !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		cursor := make([]byte, 32)
		if _, err := rand.Read(cursor); err != nil {
			return err
		}
		defer clear(cursor)
		secret, audit, err := newNativeCursorSecret(cfg, organization)
		if err != nil {
			return err
		}
		if err := w.CreateAccessOrganization(ctx, accessstore.Organization{OrganizationID: organization, Name: name, Slug: slug, CreatedAt: cfg.Clock().UTC()}); err != nil {
			return err
		}
		deployment, generation := cfg.Hosted.Deployment()
		if err := w.CreateAccessTenant(ctx, accessstore.Tenant{OrganizationID: organization, ProviderID: cfg.Hosted.WorkOSOrganizationID, BootstrapSubject: cfg.Hosted.BootstrapSubject, PublicURL: cfg.Hosted.PublicURL, Deployment: deployment, AllocationGeneration: generation}); err != nil {
			return err
		}
		if err := w.CreateHubIdentity(ctx, accessstore.HubIdentity{OrganizationID: organization, ID: hubapi.NewID("hub"), CursorKey: cursor}); err != nil {
			return err
		}
		return w.StoreAccessSecret(ctx, secret, audit)
	})
	if writeErr == nil && cfg.Workspace == nil && cfg.LegacyWorkspacePolicy != nil {
		legacy, found, err := cfg.LegacyWorkspacePolicy()
		if err != nil {
			writeErr = err
		} else if found {
			cfg.Workspace = &legacy
		}
	}
	if writeErr == nil {
		var resolved WorkspaceConfig
		if cfg.Workspace != nil && cfg.Workspace.Enabled {
			if err := cfg.Workspace.Normalized().Validate(); err != nil {
				writeErr = err
			} else {
				resolved = *cfg.Workspace
			}
		}
		if writeErr == nil {
			writeErr = view.SaveOrganizationWorkspacePolicy(ctx, organization, corestore.Background, workspacePolicyToPostgres(resolved))
		}
	}
	return errors.Join(writeErr, view.Close())
}

func workspacePolicyToPostgres(cfg WorkspaceConfig) postgres.OrganizationWorkspacePolicy {
	return postgres.OrganizationWorkspacePolicy{
		Enabled:           cfg.Enabled,
		RequestTimeout:    cfg.RequestTimeout,
		RetainAfterRun:    cfg.RetainAfterRun,
		IdleTimeout:       cfg.IdleTimeout,
		MaxLifetime:       cfg.MaxLifetime,
		PlanMaxOpen:       cfg.PlanMaxOpen,
		PersonMaxOpen:     cfg.PersonMaxOpen,
		RelayMemoryBytes:  cfg.RelayMemoryBytes,
		FilesDeny:         cfg.FilesDeny,
		TerminalEnabled:   cfg.Terminal.Enabled,
		TerminalIsolation: cfg.Terminal.Isolation,
		TerminalRecord:    cfg.Terminal.Record,
	}
}

func workspacePolicyFromPostgres(stored postgres.OrganizationWorkspacePolicy) WorkspaceConfig {
	return WorkspaceConfig{
		Enabled:          stored.Enabled,
		RequestTimeout:   stored.RequestTimeout,
		RetainAfterRun:   stored.RetainAfterRun,
		IdleTimeout:      stored.IdleTimeout,
		MaxLifetime:      stored.MaxLifetime,
		PlanMaxOpen:      stored.PlanMaxOpen,
		PersonMaxOpen:    stored.PersonMaxOpen,
		RelayMemoryBytes: stored.RelayMemoryBytes,
		FilesDeny:        stored.FilesDeny,
		Terminal: WorkspaceTerminalConfig{
			Enabled:   stored.TerminalEnabled,
			Isolation: stored.TerminalIsolation,
			Record:    stored.TerminalRecord,
		},
	}
}

func (h *HostedRuntime) OpenTenant(ctx context.Context, organization tracker.OrganizationID, cfg Config) (*Service, error) {
	if !hostedBindsSharedOrganization(cfg.Hosted, string(organization)) {
		return nil, ErrHostedDatabaseBinding
	}
	view, err := h.database.postgres.ForOrganization(organization, cfg.Hosted.SharedEntry.Generation, 0)
	if err != nil {
		return nil, err
	}
	workload := corestore.WorkloadOr(ctx, corestore.Serving)
	stored, found, readErr := view.OrganizationWorkspacePolicy(ctx, organization, workload)
	if readErr == nil {
		if found {
			if stored.Enabled {
				resolved := workspacePolicyFromPostgres(stored)
				cfg.Workspace = &resolved
			} else {
				cfg.Workspace = nil
			}
		} else {
			if cfg.Workspace == nil && cfg.LegacyWorkspacePolicy != nil {
				legacy, found, err := cfg.LegacyWorkspacePolicy()
				if err != nil {
					readErr = err
				} else if found {
					cfg.Workspace = &legacy
				}
			}
			if readErr == nil {
				var resolved WorkspaceConfig
				if cfg.Workspace != nil && cfg.Workspace.Enabled {
					if err := cfg.Workspace.Normalized().Validate(); err != nil {
						readErr = err
					} else {
						resolved = *cfg.Workspace
					}
				} else {
					cfg.Workspace = nil
				}
				if readErr == nil {
					readErr = view.SaveOrganizationWorkspacePolicy(ctx, organization, workload, workspacePolicyToPostgres(resolved))
				}
			}
		}
	}
	if closeErr := view.Close(); readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	hosted := *cfg.Hosted
	cfg.Hosted = &hosted
	cfg.DatabaseBackend = DatabasePostgres
	cfg.Postgres = nil
	return openRuntimeService(ctx, cfg, nil, h, organization)
}

func (h *HostedRuntime) AdoptRuntime(ctx context.Context, tenant hubmaintenance.Tenant, expected string, update hostedplans.HostedRuntimeUpdate, objects attachment.DetailStore) error {
	view, err := h.database.postgres.ForOrganization(tracker.OrganizationID(tenant.Organization), tenant.Generation, 0)
	if err != nil {
		return err
	}
	snapshots, err := NewHostedRuntimeSnapshots(view, objects)
	if err != nil {
		return errors.Join(err, view.Close())
	}
	return errors.Join(snapshots.Adopt(ctx, tenant, expected, update), view.Close())
}

func (h *HostedRuntime) tenantDatabase(organization tracker.OrganizationID, generation int64) (*database, error) {
	repo, err := h.database.postgres.ForOrganization(organization, generation, 0)
	if err != nil {
		return nil, err
	}
	return &database{postgres: repo, schemaVersion: h.database.schemaVersion, schemaFingerprint: h.database.schemaFingerprint, dashboardCommitted: boardCommitChannel(repo)}, nil
}

func (h *HostedRuntime) Stats() *pgxpool.Stat {
	if h == nil || h.database == nil || h.database.postgres == nil {
		return nil
	}
	return h.database.postgres.Stats()
}

func (h *HostedRuntime) Health(ctx context.Context) (MigrationHealth, error) {
	if err := h.database.health(ctx); err != nil {
		return MigrationHealth{}, err
	}
	return MigrationHealth{SchemaVersion: h.database.schemaVersion, SchemaFingerprint: h.database.schemaFingerprint, SchemaFactsComplete: true}, nil
}

func (h *HostedRuntime) Close() error {
	if h == nil || h.database == nil {
		return nil
	}
	return h.database.Close()
}

func boardCommitChannel(repository *postgres.Repository) chan struct{} {
	committed := make(chan struct{}, 1)
	repository.SetBoardCommitNotifier(func() {
		select {
		case committed <- struct{}{}:
		default:
		}
	})
	return committed
}

func MigratePostgres(ctx context.Context, connection pgtransport.Connection) error {
	return MigratePostgresWithConversationSources(ctx, connection)
}

func MigratePostgresWithConversationSources(ctx context.Context, connection pgtransport.Connection, sources ...postgres.ConversationHistoryImportSource) error {
	migrations, err := postgres.MigrationFiles()
	if err != nil {
		return err
	}
	return postgres.Migrate(ctx, connection, migrations, sources...)
}
