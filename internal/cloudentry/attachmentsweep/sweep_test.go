package attachmentsweep

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
)

type bucket struct {
	attachment.Storage
	objects []attachment.Object
	deleted []string
}

func (b *bucket) Walk(_ context.Context, prefix string, visit func(attachment.Object) error) error {
	for _, object := range b.objects {
		if strings.HasPrefix(object.Key, prefix) {
			if err := visit(object); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *bucket) Stat(_ context.Context, key string) (attachment.Object, bool, error) {
	for _, object := range b.objects {
		if object.Key == key {
			return object, true, nil
		}
	}
	return attachment.Object{}, false, nil
}

func (b *bucket) Delete(_ context.Context, key string) error {
	b.deleted = append(b.deleted, key)
	return nil
}

func TestArchiveSweepBatchesTenantRequests(t *testing.T) {
	t.Parallel()
	const count = 513
	now := time.Now()
	b := &bucket{}
	for _, org := range []string{"org_alpha", "org_beta"} {
		for i := range count {
			key, err := attachment.ArchiveKey(org, fmt.Sprintf("%064x", i))
			if err != nil {
				t.Fatal(err)
			}
			b.objects = append(b.objects, attachment.Object{Key: key, CreatedAt: now.Add(-2 * attachment.OrphanTTL)})
		}
	}
	for _, org := range []string{"org_alpha", "org_beta"} {
		calls, examined := 0, 0
		s := Sweep{Now: func() time.Time { return now }, Storage: b, Lookup: func(input attachment.ObjectLookup) (int, []byte, error) {
			calls++
			if len(input.Keys) == 0 || len(input.Keys) > attachment.ReferenceBatchSize || !input.Valid(org) {
				t.Fatalf("invalid or foreign lookup in %s", org)
			}
			live := make([]bool, len(input.Keys))
			for i := range live {
				live[i] = true
			}
			examined += len(live)
			data, err := json.Marshal(live)
			return http.StatusOK, data, err
		}}
		if err := s.Run(t.Context(), org, "blobs/sha256/"); err != nil {
			t.Fatal(err)
		}
		if calls != 3 || examined != count {
			t.Errorf("%s: %d requests for %d objects, want three requests for %d", org, calls, examined, count)
		}
	}
}

func TestAttachmentSweepBatchesTenantRequests(t *testing.T) {
	t.Parallel()
	const count = 513
	now := time.Now()
	b := &bucket{}
	for _, org := range []string{"org_alpha", "org_beta"} {
		for i := range count {
			id := fmt.Sprintf("att_%032x", i)
			key, err := attachment.Key(org, id)
			if err != nil {
				t.Fatal(err)
			}
			b.objects = append(b.objects, attachment.Object{Key: key, CreatedAt: now.Add(-2 * attachment.OrphanTTL)})
		}
	}
	orphanID := fmt.Sprintf("att_%032x", 7)
	for _, org := range []string{"org_alpha", "org_beta"} {
		batchCalls, singleCalls, examined, audited := 0, 0, 0, 0
		b.deleted = nil
		s := Sweep{
			Now:     func() time.Time { return now },
			Storage: b,
			Lock:    func() func() { return func() {} },
			Audit:   func() error { audited++; return nil },
			Lookup: func(input attachment.ObjectLookup) (int, []byte, error) {
				if !input.Valid(org) {
					t.Fatalf("invalid lookup in %s: %+v", org, input)
				}
				if input.IDs != nil {
					batchCalls++
					if len(input.IDs) == 0 || len(input.IDs) > attachment.ReferenceBatchSize {
						t.Fatalf("unexpected batch size %d in %s", len(input.IDs), org)
					}
					live := make([]bool, len(input.IDs))
					for i, id := range input.IDs {
						live[i] = id != orphanID
					}
					examined += len(live)
					data, err := json.Marshal(live)
					return http.StatusOK, data, err
				}
				singleCalls++
				if input.ID != orphanID {
					t.Fatalf("unexpected single re-check for %q in %s", input.ID, org)
				}
				data, err := json.Marshal(map[string]bool{"exists": false})
				return http.StatusOK, data, err
			},
		}
		if err := s.Run(t.Context(), org, "attachments/"); err != nil {
			t.Fatal(err)
		}
		if batchCalls != 3 || examined != count {
			t.Errorf("%s: %d batch requests for %d objects, want 3 requests for %d", org, batchCalls, examined, count)
		}
		if singleCalls != 1 || audited != 1 || len(b.deleted) != 1 {
			t.Errorf("%s: singleCalls=%d audited=%d deleted=%v, want 1 orphan deleted", org, singleCalls, audited, b.deleted)
		}
		wantKey, _ := attachment.Key(org, orphanID)
		if len(b.deleted) == 1 && b.deleted[0] != wantKey {
			t.Errorf("%s: deleted %q, want %q", org, b.deleted[0], wantKey)
		}
	}
}

func TestAttachmentSweepFailClosedEdgeCases(t *testing.T) {
	t.Parallel()
	now := time.Now()
	id1 := fmt.Sprintf("att_%032x", 1)
	id2 := fmt.Sprintf("att_%032x", 2)
	key1, _ := attachment.Key("org_alpha", id1)
	key2, _ := attachment.Key("org_alpha", id2)
	for _, tc := range []struct {
		name    string
		objects []attachment.Object
		lookup  func(attachment.ObjectLookup) (int, []byte, error)
		wantErr bool
	}{
		{
			name:    "re-check finds live attachment under lock",
			objects: []attachment.Object{{Key: key1, CreatedAt: now.Add(-2 * attachment.OrphanTTL)}},
			lookup: func(input attachment.ObjectLookup) (int, []byte, error) {
				if input.IDs != nil {
					return http.StatusOK, []byte(`[false]`), nil
				}
				return http.StatusOK, []byte(`{"exists":true}`), nil
			},
		},
		{
			name:    "unexpired attachment skipped",
			objects: []attachment.Object{{Key: key1, CreatedAt: now}},
			lookup: func(attachment.ObjectLookup) (int, []byte, error) {
				t.Fatal("unexpired attachment should not trigger lookup")
				return 0, nil, nil
			},
		},
		{
			name:    "nil entry in batch response fails closed",
			objects: []attachment.Object{{Key: key1, CreatedAt: now.Add(-2 * attachment.OrphanTTL)}, {Key: key2, CreatedAt: now.Add(-2 * attachment.OrphanTTL)}},
			lookup: func(attachment.ObjectLookup) (int, []byte, error) {
				return http.StatusOK, []byte(`[true,null]`), nil
			},
			wantErr: true,
		},
		{
			name:    "mismatched batch response length fails closed",
			objects: []attachment.Object{{Key: key1, CreatedAt: now.Add(-2 * attachment.OrphanTTL)}, {Key: key2, CreatedAt: now.Add(-2 * attachment.OrphanTTL)}},
			lookup: func(attachment.ObjectLookup) (int, []byte, error) {
				return http.StatusOK, []byte(`[true]`), nil
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &bucket{objects: tc.objects}
			s := Sweep{
				Now:     func() time.Time { return now },
				Storage: b,
				Lock:    func() func() { return func() {} },
				Audit:   func() error { return nil },
				Lookup:  tc.lookup,
			}
			err := s.Run(t.Context(), "org_alpha", "attachments/")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Run() err = %v, wantErr %v", err, tc.wantErr)
			}
			if len(b.deleted) != 0 {
				t.Errorf("unexpected deletions: %v", b.deleted)
			}
		})
	}
}
