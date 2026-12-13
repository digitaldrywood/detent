package cloudentry

import (
	"sync"

	"github.com/digitaldrywood/detent/internal/attachment"
)

const (
	attachmentNamespaceAttachments = "attachments/"
	attachmentNamespaceDiffs       = "attempt-diffs/"
	attachmentNamespaceBlobs       = "blobs/sha256/"
)

func attachmentDeletionNamespace(record attachment.AttachmentDeletionReceipt) string {
	if record.Archive != nil {
		return attachmentNamespaceBlobs
	}
	return attachmentNamespaceAttachments
}

var attachmentNamespaces = []string{
	attachmentNamespaceAttachments,
	attachmentNamespaceDiffs,
	attachmentNamespaceBlobs,
}

type attachmentLocks struct {
	mu      sync.Mutex
	entries map[string]*attachmentLock
}

type attachmentLock struct {
	sync.RWMutex
	users int
}

func attachmentLockKey(organization, namespace string) string {
	return organization + "\x00" + namespace
}

func (l *attachmentLocks) lock(organization string, write bool) func() {
	unlocks := make([]func(), 0, len(attachmentNamespaces))
	for _, namespace := range attachmentNamespaces {
		unlocks = append(unlocks, l.lockNamespace(organization, namespace, write))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

func (l *attachmentLocks) lockNamespace(organization, namespace string, write bool) func() {
	key := attachmentLockKey(organization, namespace)
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*attachmentLock)
	}
	entry := l.entries[key]
	if entry == nil {
		entry = &attachmentLock{}
		l.entries[key] = entry
	}
	entry.users++
	l.mu.Unlock()
	if write {
		entry.Lock()
	} else {
		entry.RLock()
	}
	return func() {
		if write {
			entry.Unlock()
		} else {
			entry.RUnlock()
		}
		l.mu.Lock()
		entry.users--
		if entry.users == 0 {
			delete(l.entries, key)
		}
		l.mu.Unlock()
	}
}
