package platformstore

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultKeyStreamPollInterval   = 200 * time.Millisecond
	keyStreamPollBatchSize         = 200
	keyStreamPollMaxBatchesPerTick = 4
)

type keyStreamScope struct {
	key          string
	organization tracker.OrganizationID
	project      tracker.ProjectID
}

func (s keyStreamScope) matches(target keyStreamScope) bool {
	if s.key != "" && s.key != target.key {
		return false
	}
	if s.organization != "" && s.organization != target.organization {
		return false
	}
	if s.project != "" && s.project != target.project {
		return false
	}
	return true
}

type keyStreamWatcher struct {
	scope        keyStreamScope
	changed      atomic.Bool
	onInvalidate func(context.Context)
	once         sync.Once
}

func (w *keyStreamWatcher) invalidate(ctx context.Context) {
	w.changed.Store(true)
	w.once.Do(func() {
		if w.onInvalidate != nil {
			w.onInvalidate(ctx)
		}
	})
}

type keyStreams struct {
	mu         sync.Mutex
	watchers   map[*keyStreamWatcher]struct{}
	mutations  map[keyStreamScope]int
	pollCursor int
	pollCancel context.CancelFunc
	pollDone   chan struct{}
	pollers    sync.WaitGroup
	closed     bool
}

func (r *Repository) WatchKeyStream(key string, organization tracker.OrganizationID, project tracker.ProjectID, onInvalidate func(context.Context)) (changed func() bool, release func()) {
	watcher := &keyStreamWatcher{
		scope:        keyStreamScope{key: key, organization: organization, project: project},
		onInvalidate: onInvalidate,
	}
	s := &r.keyStreams
	s.mu.Lock()
	alreadyMutating := s.matchesMutationLocked(watcher.scope)
	if alreadyMutating {
		watcher.changed.Store(true)
	}
	if !s.closed {
		if s.watchers == nil {
			s.watchers = make(map[*keyStreamWatcher]struct{})
		}
		s.watchers[watcher] = struct{}{}
		if r.pool != nil && s.pollCancel == nil {
			pollCtx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			s.pollCancel = cancel
			s.pollDone = done
			s.pollers.Add(1)
			go r.pollKeyStreams(pollCtx, done)
		}
	}
	s.mu.Unlock()
	if alreadyMutating {
		watcher.invalidate(context.Background())
	}

	var releaseOnce sync.Once
	return watcher.changed.Load, func() {
		releaseOnce.Do(func() {
			var cancel context.CancelFunc
			var done chan struct{}
			s.mu.Lock()
			delete(s.watchers, watcher)
			if len(s.watchers) == 0 && s.pollCancel != nil {
				cancel = s.pollCancel
				done = s.pollDone
				s.pollCancel = nil
				s.pollDone = nil
			}
			s.mu.Unlock()
			if cancel != nil {
				cancel()
				<-done
			}
		})
	}
}

func (s *keyStreams) matchesMutationLocked(target keyStreamScope) bool {
	for scope, count := range s.mutations {
		if count > 0 && scope.matches(target) {
			return true
		}
	}
	return false
}

func (s *keyStreams) beginChange(scope keyStreamScope) func() {
	s.mu.Lock()
	if s.mutations == nil {
		s.mutations = make(map[keyStreamScope]int)
	}
	s.mutations[scope]++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mutations[scope]--
		if s.mutations[scope] <= 0 {
			delete(s.mutations, scope)
		}
	}
}

func (s *keyStreams) invalidateMatching(ctx context.Context, scope keyStreamScope) {
	s.mu.Lock()
	var matched []*keyStreamWatcher
	for watcher := range s.watchers {
		if scope.matches(watcher.scope) {
			matched = append(matched, watcher)
		}
	}
	s.mu.Unlock()
	for _, watcher := range matched {
		watcher.invalidate(ctx)
	}
}

func compareKeyStreamScope(a, b keyStreamScope) int {
	if c := cmp.Compare(a.organization, b.organization); c != 0 {
		return c
	}
	if c := cmp.Compare(a.project, b.project); c != 0 {
		return c
	}
	return cmp.Compare(a.key, b.key)
}

func (s *keyStreams) nextPollScopes(limit int) []keyStreamScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.watchers) == 0 {
		s.pollCursor = 0
		return nil
	}
	seen := make(map[keyStreamScope]struct{}, len(s.watchers))
	scopes := make([]keyStreamScope, 0, len(s.watchers))
	for watcher := range s.watchers {
		if watcher.changed.Load() {
			continue
		}
		if _, ok := seen[watcher.scope]; ok {
			continue
		}
		seen[watcher.scope] = struct{}{}
		scopes = append(scopes, watcher.scope)
	}
	if len(scopes) == 0 {
		s.pollCursor = 0
		return nil
	}
	slices.SortFunc(scopes, compareKeyStreamScope)
	if limit <= 0 || len(scopes) <= limit {
		s.pollCursor = 0
		return scopes
	}
	start := s.pollCursor % len(scopes)
	selected := make([]keyStreamScope, 0, limit)
	end := start + limit
	if end <= len(scopes) {
		selected = append(selected, scopes[start:end]...)
	} else {
		selected = append(selected, scopes[start:]...)
		selected = append(selected, scopes[:end-len(scopes)]...)
	}
	s.pollCursor = end % len(scopes)
	return selected
}

func (s *keyStreams) close() {
	s.mu.Lock()
	s.closed = true
	cancel := s.pollCancel
	s.pollCancel = nil
	s.pollDone = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.pollers.Wait()
}

func (r *Repository) keyStreamPollDelay() time.Duration {
	base := r.keyStreamPollInterval
	if base <= 0 {
		base = defaultKeyStreamPollInterval
	}
	jitter := base / 5
	if jitter <= 0 {
		return base
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return base
	}
	return base + time.Duration(binary.LittleEndian.Uint64(raw[:])%uint64(jitter))
}

func (r *Repository) pollKeyStreams(ctx context.Context, done chan struct{}) {
	defer r.keyStreams.pollers.Done()
	defer close(done)
	timer := time.NewTimer(r.keyStreamPollDelay())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			r.pollKeyStreamsOnce(ctx)
			timer.Reset(r.keyStreamPollDelay())
		}
	}
}

func (r *Repository) pollKeyStreamsOnce(ctx context.Context) {
	scopes := r.keyStreams.nextPollScopes(keyStreamPollBatchSize * keyStreamPollMaxBatchesPerTick)
	if len(scopes) == 0 {
		return
	}
	now := r.now()
	for batch := range slices.Chunk(scopes, keyStreamPollBatchSize) {
		if ctx.Err() != nil {
			return
		}
		revoked, err := r.readRevokedKeyStreams(ctx, batch, now)
		if err != nil {
			return
		}
		for _, scope := range revoked {
			r.keyStreams.invalidateMatching(ctx, scope)
		}
	}
}

func (r *Repository) readRevokedKeyStreams(ctx context.Context, scopes []keyStreamScope, now time.Time) ([]keyStreamScope, error) {
	keys := make([]string, len(scopes))
	organizations := make([]string, len(scopes))
	projects := make([]string, len(scopes))
	for i, scope := range scopes {
		keys[i] = scope.key
		organizations[i] = string(scope.organization)
		projects[i] = string(scope.project)
	}
	var revoked []keyStreamScope
	err := r.read(ctx, corestore.Background, func(reader pgquery.DBTX) error {
		rows, err := reader.Query(ctx, `
SELECT s.key_id, s.organization_id, s.project_id
FROM unnest($1::text[], $2::text[], $3::text[]) AS s(key_id, organization_id, project_id)
LEFT JOIN platform.access_keys k ON k.id = s.key_id
LEFT JOIN platform.organizations tenant ON tenant.id = s.organization_id
LEFT JOIN platform.access_key_organizations o ON o.organization_id = s.organization_id AND o.key_id = s.key_id
LEFT JOIN platform.access_key_projects ap ON ap.organization_id = s.organization_id AND ap.key_id = s.key_id AND ap.project_id = s.project_id
LEFT JOIN platform.access_key_blocked_projects bp ON bp.organization_id = s.organization_id AND bp.key_id = s.key_id AND bp.project_id = s.project_id
LEFT JOIN platform.organization_key_policy p ON p.organization_id = s.organization_id
WHERE k.id IS NULL
   OR k.revoked_at IS NOT NULL
   OR (k.expires_at IS NOT NULL AND k.expires_at <= $4)
   OR tenant.id IS NULL
   OR tenant.state <> 'ready'
   OR COALESCE(o.blocked, false)
   OR ((k.kind <> 'personal' OR k.access_context <> 'global') AND NOT COALESCE(o.selected, false))
   OR (COALESCE(o.project_access, 'all') IN ('selected', 'project') AND ap.project_id IS NULL)
   OR bp.project_id IS NOT NULL
   OR (k.kind = 'personal' AND (
        COALESCE(p.personal_keys, 'allowed') = 'blocked'
        OR (COALESCE(p.personal_keys, 'allowed') = 'approval' AND o.approved_at IS NULL)
      ))`, keys, organizations, projects, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var keyID, orgID, projectID string
			if err := rows.Scan(&keyID, &orgID, &projectID); err != nil {
				return err
			}
			revoked = append(revoked, keyStreamScope{
				key:          keyID,
				organization: tracker.OrganizationID(orgID),
				project:      tracker.ProjectID(projectID),
			})
		}
		return rows.Err()
	})
	return revoked, err
}
