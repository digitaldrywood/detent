package webhooks

import (
	"context"
	"slices"
	"strings"
	"sync"
)

type memoryDeferredStore struct {
	mu               sync.Mutex
	nextSeq          int64
	eventSeq         int64
	unresolved       map[string]UnresolvedOrg
	deliveries       []DeferredDelivery
	delivered        map[int64]map[string]struct{}
	recordErr        error
	markErr          error
	onMarkUnresolved func(ctx context.Context, orgID string) error
	onMaxDeferredSeq func(ctx context.Context) error
	onRecordDeferred func(ctx context.Context, delivery DeferredDelivery) error
}

func newMemoryDeferredStore() *memoryDeferredStore {
	return &memoryDeferredStore{
		unresolved: make(map[string]UnresolvedOrg),
		delivered:  make(map[int64]map[string]struct{}),
	}
}

func (s *memoryDeferredStore) setRecordErr(err error) {
	s.mu.Lock()
	s.recordErr = err
	s.mu.Unlock()
}

func (s *memoryDeferredStore) setMarkErr(err error) {
	s.mu.Lock()
	s.markErr = err
	s.mu.Unlock()
}

func (s *memoryDeferredStore) counts() (unresolvedCount, deferredCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.unresolved), len(s.deliveries)
}

func (s *memoryDeferredStore) ListUnresolved(context.Context) ([]UnresolvedOrg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]UnresolvedOrg, 0, len(s.unresolved))
	for _, item := range s.unresolved {
		out = append(out, item)
	}
	return out, nil
}

func (s *memoryDeferredStore) GetUnresolved(_ context.Context, orgID string) (UnresolvedOrg, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.unresolved[orgID]
	return item, ok, nil
}

func (s *memoryDeferredStore) MarkUnresolved(ctx context.Context, orgID string, sinceSeq int64) (UnresolvedOrg, error) {
	s.mu.Lock()
	hook := s.onMarkUnresolved
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, orgID); err != nil {
			return UnresolvedOrg{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.markErr != nil {
		return UnresolvedOrg{}, s.markErr
	}
	s.eventSeq++
	if existing, ok := s.unresolved[orgID]; ok {
		existing.SinceSeq = min(existing.SinceSeq, sinceSeq)
		existing.EventSeq = s.eventSeq
		s.unresolved[orgID] = existing
		return existing, nil
	}
	item := UnresolvedOrg{
		OrganizationID: orgID,
		SinceSeq:       sinceSeq,
		EventSeq:       s.eventSeq,
	}
	s.unresolved[orgID] = item
	return item, nil
}

func (s *memoryDeferredStore) DeleteUnresolved(_ context.Context, orgID string) error {
	s.mu.Lock()
	delete(s.unresolved, orgID)
	s.mu.Unlock()
	return nil
}

func (s *memoryDeferredStore) MaxDeferredSeq(ctx context.Context) (int64, error) {
	s.mu.Lock()
	hook := s.onMaxDeferredSeq
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return 0, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.deliveries) == 0 {
		return 0, nil
	}
	return s.deliveries[len(s.deliveries)-1].Seq, nil
}

func (s *memoryDeferredStore) RecordDeferred(ctx context.Context, delivery DeferredDelivery, deliveredOrgIDs []string, ensureUnresolved []UnresolvedEnsure) (int64, error) {
	s.mu.Lock()
	hook := s.onRecordDeferred
	s.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, delivery); err != nil {
			return 0, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recordErr != nil {
		return 0, s.recordErr
	}
	if len(ensureUnresolved) > 0 && s.markErr != nil {
		return 0, s.markErr
	}
	s.nextSeq++
	delivery.Seq = s.nextSeq
	delivery.Repository = strings.ToLower(strings.TrimSpace(delivery.Repository))
	delivery.Payload = slices.Clone(delivery.Payload)
	s.deliveries = append(s.deliveries, delivery)
	done := make(map[string]struct{}, len(deliveredOrgIDs))
	for _, id := range deliveredOrgIDs {
		done[id] = struct{}{}
	}
	s.delivered[delivery.Seq] = done
	for _, ensure := range ensureUnresolved {
		sinceSeq := delivery.Seq - 1
		if ensure.HasSinceSeq && ensure.SinceSeq < sinceSeq {
			sinceSeq = ensure.SinceSeq
		}
		s.eventSeq++
		if existing, ok := s.unresolved[ensure.OrganizationID]; ok {
			existing.SinceSeq = min(existing.SinceSeq, sinceSeq)
			existing.EventSeq = s.eventSeq
			s.unresolved[ensure.OrganizationID] = existing
			continue
		}
		s.unresolved[ensure.OrganizationID] = UnresolvedOrg{
			OrganizationID: ensure.OrganizationID,
			SinceSeq:       sinceSeq,
			EventSeq:       s.eventSeq,
		}
	}
	return delivery.Seq, nil
}

func (s *memoryDeferredStore) ListDeferredForOrg(_ context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]DeferredDelivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repoSet := make(map[string]struct{}, len(repositories))
	for _, repo := range repositories {
		repoSet[strings.ToLower(strings.TrimSpace(repo))] = struct{}{}
	}
	var out []DeferredDelivery
	for _, delivery := range s.deliveries {
		if delivery.Seq <= afterSeq || delivery.Seq > throughSeq {
			continue
		}
		if _, ok := repoSet[delivery.Repository]; !ok {
			continue
		}
		if _, already := s.delivered[delivery.Seq][orgID]; already {
			continue
		}
		copyItem := delivery
		copyItem.Payload = slices.Clone(delivery.Payload)
		out = append(out, copyItem)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *memoryDeferredStore) MarkDeferredDelivered(_ context.Context, deliverySeq int64, orgID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delivered[deliverySeq] == nil {
		s.delivered[deliverySeq] = make(map[string]struct{})
	}
	s.delivered[deliverySeq][orgID] = struct{}{}
	return nil
}

func (s *memoryDeferredStore) CompleteUnresolved(_ context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.unresolved[orgID]
	if !ok {
		return true, nil
	}
	if item.EventSeq <= expectedEventSeq {
		delete(s.unresolved, orgID)
		return true, nil
	}
	if advanceSinceSeq > item.SinceSeq {
		item.SinceSeq = advanceSinceSeq
		s.unresolved[orgID] = item
	}
	return false, nil
}

func (s *memoryDeferredStore) PruneDeferred(_ context.Context, cursor PruneCursor, limit int) (PruneResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result PruneResult
	examined := 0
	var lastSeq int64
	kept := make([]DeferredDelivery, 0, len(s.deliveries))
	for _, delivery := range s.deliveries {
		if delivery.Seq <= cursor.AfterDeliverySeq || examined >= limit {
			kept = append(kept, delivery)
			continue
		}
		examined++
		lastSeq = delivery.Seq
		needed := false
		for _, item := range s.unresolved {
			if item.SinceSeq < delivery.Seq {
				if _, already := s.delivered[delivery.Seq][item.OrganizationID]; !already {
					needed = true
					break
				}
			}
		}
		if !needed {
			delete(s.delivered, delivery.Seq)
			result.Deleted++
			continue
		}
		kept = append(kept, delivery)
	}
	s.deliveries = kept
	if examined == limit {
		result.NextCursor.AfterDeliverySeq = lastSeq
		result.HasMore = true
	}
	return result, nil
}
