package attachmentsweep

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
)

type Sweep struct {
	Storage attachment.Storage
	Now     func() time.Time
	Lookup  func(attachment.ObjectLookup) (int, []byte, error)
	Lock    func() func()
	Audit   func() error
}

func (s Sweep) expired(object attachment.Object) bool {
	return !object.CreatedAt.After(s.Now().Add(-attachment.OrphanTTL))
}

func (s Sweep) lookup(input attachment.ObjectLookup, result any) error {
	status, raw, err := s.Lookup(input)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return errors.New("attachment existence metadata unavailable")
	}
	return json.Unmarshal(raw, result)
}

func (s Sweep) exists(input attachment.ObjectLookup) (bool, error) {
	var result struct {
		Exists *bool `json:"exists"`
	}
	if err := s.lookup(input, &result); err != nil {
		return false, err
	}
	if result.Exists == nil {
		return false, errors.New("attachment existence metadata missing")
	}
	return *result.Exists, nil
}

func (s Sweep) remove(ctx context.Context, key string, input attachment.ObjectLookup) error {
	unlock := s.Lock()
	defer unlock()
	current, found, err := s.Storage.Stat(ctx, key)
	if err != nil || !found || !s.expired(current) {
		return err
	}
	exists, err := s.exists(input)
	if err != nil || exists {
		return err
	}
	if err := s.Audit(); err != nil {
		return err
	}
	return s.Storage.Delete(ctx, key)
}

type Result struct {
	Used      int
	NextAfter string
	Done      bool
}

var errBudgetReached = errors.New("attachment sweep budget reached")

func (s Sweep) Run(ctx context.Context, organization, namespace string) error {
	_, err := s.RunBudgeted(ctx, organization, namespace, "", 0)
	return err
}

func (s Sweep) RunBudgeted(ctx context.Context, organization, namespace, afterKey string, budget int) (Result, error) {
	prefix, err := attachment.OrganizationPrefix(organization)
	if err != nil {
		return Result{}, err
	}
	prefix += namespace
	if namespace == "blobs/sha256/" {
		return s.archives(ctx, prefix, afterKey, budget)
	}
	if namespace == "attachments/" {
		return s.attachments(ctx, organization, prefix, afterKey, budget)
	}
	return s.objects(ctx, prefix, afterKey, budget)
}

func (s Sweep) walk(ctx context.Context, prefix, afterKey string, budget int, visit func(attachment.Object) error) error {
	if cursor, ok := s.Storage.(attachment.CursorStorage); ok {
		return cursor.WalkAfter(ctx, prefix, afterKey, budget, visit)
	}
	return s.Storage.Walk(ctx, prefix, func(object attachment.Object) error {
		if afterKey != "" && object.Key <= afterKey {
			return nil
		}
		return visit(object)
	})
}

func (s Sweep) objects(ctx context.Context, prefix, afterKey string, budget int) (Result, error) {
	used := 0
	lastKey := afterKey
	err := s.walk(ctx, prefix, afterKey, budget, func(object attachment.Object) error {
		used++
		lastKey = object.Key
		if s.expired(object) {
			input := attachment.ObjectLookup{Key: object.Key}
			exists, err := s.exists(input)
			if err != nil {
				return err
			}
			if !exists {
				if err := s.remove(ctx, object.Key, input); err != nil {
					return err
				}
			}
		}
		if budget > 0 && used >= budget {
			return errBudgetReached
		}
		return nil
	})
	if errors.Is(err, errBudgetReached) {
		return Result{Used: used, NextAfter: lastKey, Done: false}, nil
	}
	if err != nil {
		return Result{Used: used, NextAfter: lastKey, Done: false}, err
	}
	return Result{Used: used, NextAfter: "", Done: true}, nil
}

func (s Sweep) attachments(ctx context.Context, organization, prefix, afterKey string, budget int) (Result, error) {
	type candidate struct {
		key string
		id  string
	}
	batch := make([]candidate, 0, attachment.ReferenceBatchSize)
	ids := make([]string, 0, attachment.ReferenceBatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var existing []*bool
		if err := s.lookup(attachment.ObjectLookup{IDs: slices.Clone(ids)}, &existing); err != nil {
			return err
		}
		if len(existing) != len(batch) {
			return errors.New("incomplete attachment existence response")
		}
		for i, exists := range existing {
			if exists == nil {
				return errors.New("missing attachment existence result")
			}
			if !*exists {
				if err := s.remove(ctx, batch[i].key, attachment.ObjectLookup{ID: batch[i].id}); err != nil {
					return err
				}
			}
		}
		batch = batch[:0]
		ids = ids[:0]
		return nil
	}
	used := 0
	lastKey := afterKey
	err := s.walk(ctx, prefix, afterKey, budget, func(object attachment.Object) error {
		used++
		lastKey = object.Key
		if s.expired(object) {
			id := strings.TrimPrefix(object.Key, prefix)
			key, err := attachment.Key(organization, id)
			if err != nil || key != object.Key {
				return attachment.ErrInvalid
			}
			batch = append(batch, candidate{key: object.Key, id: id})
			ids = append(ids, id)
			if len(batch) == cap(batch) {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if budget > 0 && used >= budget {
			return errBudgetReached
		}
		return nil
	})
	if errors.Is(err, errBudgetReached) {
		if flushErr := flush(); flushErr != nil {
			return Result{Used: used, NextAfter: lastKey, Done: false}, flushErr
		}
		return Result{Used: used, NextAfter: lastKey, Done: false}, nil
	}
	if err != nil {
		return Result{Used: used, NextAfter: lastKey, Done: false}, err
	}
	if flushErr := flush(); flushErr != nil {
		return Result{Used: used, NextAfter: lastKey, Done: false}, flushErr
	}
	return Result{Used: used, NextAfter: "", Done: true}, nil
}

func (s Sweep) archives(ctx context.Context, prefix, afterKey string, budget int) (Result, error) {
	keys := make([]string, 0, attachment.ReferenceBatchSize)
	flush := func() error {
		if len(keys) == 0 {
			return nil
		}
		var referenced []*bool
		if err := s.lookup(attachment.ObjectLookup{Keys: keys}, &referenced); err != nil {
			return err
		}
		if len(referenced) != len(keys) {
			return errors.New("incomplete archive reference response")
		}
		for i, exists := range referenced {
			if exists == nil {
				return errors.New("missing archive reference result")
			}
			if !*exists {
				if err := s.remove(ctx, keys[i], attachment.ObjectLookup{Key: keys[i]}); err != nil {
					return err
				}
			}
		}
		keys = keys[:0]
		return nil
	}
	used := 0
	lastKey := afterKey
	err := s.walk(ctx, prefix, afterKey, budget, func(object attachment.Object) error {
		used++
		lastKey = object.Key
		if s.expired(object) {
			keys = append(keys, object.Key)
			if len(keys) == cap(keys) {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if budget > 0 && used >= budget {
			return errBudgetReached
		}
		return nil
	})
	if errors.Is(err, errBudgetReached) {
		if flushErr := flush(); flushErr != nil {
			return Result{Used: used, NextAfter: lastKey, Done: false}, flushErr
		}
		return Result{Used: used, NextAfter: lastKey, Done: false}, nil
	}
	if err != nil {
		return Result{Used: used, NextAfter: lastKey, Done: false}, err
	}
	if flushErr := flush(); flushErr != nil {
		return Result{Used: used, NextAfter: lastKey, Done: false}, flushErr
	}
	return Result{Used: used, NextAfter: "", Done: true}, nil
}
