package runnercache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/digitaldrywood/detent/internal/toolcache"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type InactiveCaches struct {
	mu              sync.Mutex
	scan            *os.File
	candidates      []inactiveCacheScan
	discover        bool
	retired         workspace.RetiredScratchReclaimer
	RetiredRoot     func() (string, error)
	WorkerArtifacts *detentupdate.WorkerArtifacts
}

type inactiveCacheScan struct {
	root      string
	reclaimer *toolcache.InactiveReclaimer
}

const inactiveCacheScanLimit = 8

func (c *InactiveCaches) reclaim(ctx context.Context, current string, bytes int64) (resultErr error) {
	if !c.mu.TryLock() {
		return nil
	}
	defer c.mu.Unlock()
	if c.WorkerArtifacts != nil {
		defer func() {
			_, err := c.WorkerArtifacts.ReclaimStaging(ctx)
			resultErr = errors.Join(resultErr, err)
		}()
	}
	if c.RetiredRoot != nil {
		defer func() {
			root, err := c.RetiredRoot()
			if err == nil {
				err = c.retired.Reclaim(ctx, root)
			}
			resultErr = errors.Join(resultErr, err)
		}()
	}
	candidate, err := c.nextCandidate(current)
	if err != nil || candidate.reclaimer == nil {
		return err
	}
	_, done, err := candidate.reclaimer.Reclaim(ctx, candidate.root, bytes)
	if done || err != nil || len(c.candidates) == inactiveCacheScanLimit {
		return errors.Join(err, candidate.reclaimer.Close())
	}
	c.candidates = append(c.candidates, candidate)
	return nil
}

func (c *InactiveCaches) nextCandidate(current string) (inactiveCacheScan, error) {
	var index int
	if c.discover || len(c.candidates) == 0 || filepath.Dir(c.candidates[0].root) != filepath.Dir(current) {
		c.discover = len(c.candidates) == 0
		root, err := c.next(current)
		if err != nil || root == "" {
			c.discover = true
			return inactiveCacheScan{}, err
		}
		index = slices.IndexFunc(c.candidates, func(scan inactiveCacheScan) bool { return scan.root == root })
		if index < 0 {
			return inactiveCacheScan{root: root, reclaimer: &toolcache.InactiveReclaimer{}}, nil
		}
	} else {
		c.discover = true
	}
	candidate := c.candidates[index]
	c.candidates = slices.Delete(c.candidates, index, index+1)
	return candidate, nil
}

func (c *InactiveCaches) next(current string) (string, error) {
	namespace := filepath.Dir(current)
	if c.scan != nil && c.scan.Name() != namespace {
		if err := c.closeScan(); err != nil {
			return "", err
		}
	}
	if c.scan == nil {
		scan, err := os.Open(namespace)
		if err != nil {
			return "", err
		}
		c.scan = scan
	}
	for range 8 {
		entries, err := c.scan.ReadDir(1)
		if errors.Is(err, io.EOF) {
			return "", c.closeScan()
		}
		if err != nil {
			return "", errors.Join(err, c.closeScan())
		}
		entry := entries[0]
		if !entry.IsDir() || len(entry.Name()) != hex.EncodedLen(sha256.Size) {
			continue
		}
		if _, err := hex.DecodeString(entry.Name()); err == nil {
			return filepath.Join(namespace, entry.Name()), nil
		}
	}
	return "", nil
}

func (c *InactiveCaches) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := errors.Join(c.closeScan(), c.retired.Close())
	if c.WorkerArtifacts != nil {
		err = errors.Join(err, c.WorkerArtifacts.Close())
	}
	for _, candidate := range c.candidates {
		err = errors.Join(err, candidate.reclaimer.Close())
	}
	c.candidates = nil
	return err
}

func (c *InactiveCaches) closeScan() error {
	if c.scan == nil {
		return nil
	}
	err := c.scan.Close()
	c.scan = nil
	return err
}
