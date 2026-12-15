package instancelock

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxOwnerMetadataBytes = 4096

var ErrHeld = errors.New("instance lock is held")
var ErrIdentityChanged = errors.New("instance lock changed identity")
var ErrMetadataTooLarge = errors.New("instance lock metadata exceeds size limit")

var localLocks = struct {
	sync.Mutex
	paths map[string]struct{}
}{paths: make(map[string]struct{})}

type Lock struct {
	path      string
	file      *os.File
	owner     Owner
	recovered *Recovery
	closeOnce sync.Once
	closeErr  error
}

type Owner struct {
	DashboardAddress string
	Metadata         string
	PID              int
	Hostname         string
	StartedAt        time.Time
}

type HeldError struct {
	Path          string
	Owner         Owner
	MetadataError error
}

func (e *HeldError) Error() string {
	if e.Owner.PID > 0 && !e.Owner.StartedAt.IsZero() {
		return fmt.Sprintf("%s: pid %d on %s, started %s", ErrHeld, e.Owner.PID, e.Owner.Hostname, e.Owner.StartedAt.Format(time.RFC3339))
	}
	if e.MetadataError != nil {
		return fmt.Sprintf("%s: %s: unreadable owner metadata: %v", ErrHeld, e.Path, e.MetadataError)
	}
	return fmt.Sprintf("%s: %s", ErrHeld, e.Path)
}

func (e *HeldError) Unwrap() error {
	return ErrHeld
}

type Status string

const (
	StatusMissing Status = "missing"
	StatusClear   Status = "clear"
	StatusStale   Status = "stale"
	StatusHeld    Status = "held"
)

type Inspection struct {
	Path          string
	Status        Status
	Owner         Owner
	MetadataError error
	Info          os.FileInfo
}

type Recovery struct {
	Owner         Owner
	MetadataError error
}

func Acquire(path string) (*Lock, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve instance lock path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
		return nil, fmt.Errorf("create instance lock directory: %w", err)
	}
	if !claimLocal(absolutePath) {
		owner, metadataErr := readLockedOwnerPath(absolutePath)
		return nil, &HeldError{Path: absolutePath, Owner: owner, MetadataError: metadataErr}
	}
	releaseClaim := true
	defer func() {
		if releaseClaim {
			releaseLocal(absolutePath)
		}
	}()

	file, err := os.OpenFile(absolutePath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	if err := tryLock(file); err != nil {
		owner, metadataErr := readLockedOwner(file)
		closeErr := file.Close()
		if errors.Is(err, ErrHeld) {
			return nil, errors.Join(&HeldError{Path: absolutePath, Owner: owner, MetadataError: metadataErr}, closeErr)
		}
		return nil, fmt.Errorf("acquire instance lock: %w", errors.Join(err, closeErr))
	}
	lock, err := finishAcquire(absolutePath, file)
	if err != nil {
		return nil, err
	}
	releaseClaim = false
	return lock, nil
}

func AcquireExisting(path string) (*Lock, error) {
	return AcquireExistingSameFile(path, nil)
}

func AcquireExistingSameFile(path string, expected os.FileInfo) (*Lock, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve instance lock path: %w", err)
	}
	if !claimLocal(absolutePath) {
		owner, metadataErr := readLockedOwnerPath(absolutePath)
		return nil, &HeldError{Path: absolutePath, Owner: owner, MetadataError: metadataErr}
	}
	releaseClaim := true
	defer func() {
		if releaseClaim {
			releaseLocal(absolutePath)
		}
	}()

	lstatInfo, err := os.Lstat(absolutePath)
	if err != nil {
		return nil, fmt.Errorf("stat instance lock: %w", err)
	}
	if !lstatInfo.Mode().IsRegular() || (expected != nil && !os.SameFile(expected, lstatInfo)) {
		return nil, fmt.Errorf("open instance lock: %w", ErrIdentityChanged)
	}
	if lstatInfo.Size() > maxOwnerMetadataBytes {
		return nil, fmt.Errorf("open instance lock: %w", ErrMetadataTooLarge)
	}
	file, err := os.OpenFile(absolutePath, os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open instance lock: %w", err)
	}
	fdInfo, err := file.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("stat open instance lock: %w", err), file.Close())
	}
	if !fdInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fdInfo) || (expected != nil && !os.SameFile(expected, fdInfo)) {
		return nil, errors.Join(ErrIdentityChanged, file.Close())
	}
	if fdInfo.Size() > maxOwnerMetadataBytes {
		return nil, errors.Join(ErrMetadataTooLarge, file.Close())
	}
	if err := tryLock(file); err != nil {
		owner, metadataErr := readLockedOwner(file)
		closeErr := file.Close()
		if errors.Is(err, ErrHeld) {
			return nil, errors.Join(&HeldError{Path: absolutePath, Owner: owner, MetadataError: metadataErr}, closeErr)
		}
		return nil, fmt.Errorf("acquire instance lock: %w", errors.Join(err, closeErr))
	}
	pathInfo, err := os.Lstat(absolutePath)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("verify instance lock: %w", err), unlock(file), file.Close())
	}
	if !pathInfo.Mode().IsRegular() || !os.SameFile(fdInfo, pathInfo) || (expected != nil && !os.SameFile(expected, pathInfo)) {
		return nil, errors.Join(ErrIdentityChanged, unlock(file), file.Close())
	}
	lockedInfo, err := file.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("stat locked instance lock: %w", err), unlock(file), file.Close())
	}
	if lockedInfo.Size() > maxOwnerMetadataBytes {
		return nil, errors.Join(ErrMetadataTooLarge, unlock(file), file.Close())
	}
	previousOwner, metadataErr := readOwner(file)
	if errors.Is(metadataErr, ErrMetadataTooLarge) {
		return nil, errors.Join(ErrMetadataTooLarge, unlock(file), file.Close())
	}
	if metadataErr != nil {
		return nil, errors.Join(ErrIdentityChanged, unlock(file), file.Close())
	}
	lock := &Lock{
		path:      absolutePath,
		file:      file,
		owner:     previousOwner,
		recovered: &Recovery{Owner: previousOwner},
	}
	releaseClaim = false
	return lock, nil
}

func finishAcquire(absolutePath string, file *os.File) (*Lock, error) {
	previousOwner, metadataErr := readOwner(file)
	owner, err := currentOwner()
	if err != nil {
		return nil, errors.Join(err, unlock(file), file.Close())
	}
	if err := writeOwner(file, owner); err != nil {
		return nil, errors.Join(err, unlock(file), file.Close())
	}
	lock := &Lock{path: absolutePath, file: file, owner: owner}
	if !errors.Is(metadataErr, errEmptyOwner) {
		lock.recovered = &Recovery{Owner: previousOwner, MetadataError: metadataErr}
	}
	return lock, nil
}

func (l *Lock) Stat() (os.FileInfo, error) {
	if l == nil || l.file == nil {
		return nil, os.ErrClosed
	}
	return l.file.Stat()
}

func (l *Lock) Close() error {
	return l.close(true)
}

func (l *Lock) ClosePreservingOwner() error {
	return l.close(false)
}

func (l *Lock) close(clear bool) error {
	if l == nil {
		return nil
	}
	l.closeOnce.Do(func() {
		var clearErr error
		if clear {
			clearErr = clearOwner(l.file)
		}
		unlockErr := unlock(l.file)
		closeErr := l.file.Close()
		releaseLocal(l.path)
		l.closeErr = errors.Join(clearErr, unlockErr, closeErr)
	})
	return l.closeErr
}

// SetDashboardAddress publishes the bound listener in the existing owner metadata.
// Call once after binding, before closing the lock.
func (l *Lock) SetDashboardAddress(address string) error {
	host, port, err := net.SplitHostPort(address)
	number, parseErr := strconv.Atoi(port)
	if err != nil || parseErr != nil || host == "" || number <= 0 || number > 65535 || strings.ContainsAny(address, "\r\n") {
		return fmt.Errorf("invalid dashboard address %q", address)
	}
	next := l.owner
	next.DashboardAddress = address
	if err := writeOwner(l.file, next); err != nil {
		return fmt.Errorf("write dashboard address: %w", err)
	}
	l.owner = next
	return nil
}

func (l *Lock) Metadata() string {
	if l == nil {
		return ""
	}
	return l.owner.Metadata
}

func (l *Lock) SetMetadata(value string) error {
	if l == nil || l.file == nil {
		return os.ErrClosed
	}
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("invalid instance lock metadata %q", value)
	}
	next := l.owner
	next.Metadata = value
	if err := writeOwner(l.file, next); err != nil {
		return fmt.Errorf("write instance lock metadata: %w", err)
	}
	l.owner = next
	return nil
}

func (l *Lock) Recovery() (Recovery, bool) {
	if l == nil || l.recovered == nil {
		return Recovery{}, false
	}
	return *l.recovered, true
}

func Inspect(path string) (Inspection, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return Inspection{}, fmt.Errorf("resolve instance lock path: %w", err)
	}
	inspection := Inspection{Path: absolutePath, Status: StatusMissing}
	if isLocallyClaimed(absolutePath) {
		inspection.Status = StatusHeld
		inspection.Owner, inspection.MetadataError = readLockedOwnerPath(absolutePath)
		return inspection, nil
	}
	file, err := os.OpenFile(absolutePath, os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return inspection, nil
	}
	if err != nil {
		return Inspection{}, fmt.Errorf("open instance lock: %w", err)
	}

	if err := tryLock(file); err != nil {
		if !errors.Is(err, ErrHeld) {
			return Inspection{}, fmt.Errorf("inspect instance lock: %w", errors.Join(err, file.Close()))
		}
		inspection.Status = StatusHeld
		inspection.Owner, inspection.MetadataError = readLockedOwner(file)
		return inspection, file.Close()
	}

	info, statErr := file.Stat()
	if statErr != nil {
		return Inspection{}, fmt.Errorf("stat instance lock: %w", errors.Join(statErr, unlock(file), file.Close()))
	}
	inspection.Info = info
	if info.Size() > maxOwnerMetadataBytes {
		inspection.MetadataError = ErrMetadataTooLarge
	} else {
		inspection.Owner, inspection.MetadataError = readOwner(file)
	}
	cleanupErr := errors.Join(unlock(file), file.Close())
	if cleanupErr != nil {
		return Inspection{}, fmt.Errorf("finish instance lock inspection: %w", cleanupErr)
	}
	if errors.Is(inspection.MetadataError, errEmptyOwner) {
		inspection.Status = StatusClear
		inspection.MetadataError = nil
		return inspection, nil
	}
	inspection.Status = StatusStale
	return inspection, nil
}

var errEmptyOwner = errors.New("instance lock owner is empty")

func currentOwner() (Owner, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return Owner{}, fmt.Errorf("resolve instance lock hostname: %w", err)
	}
	return Owner{PID: os.Getpid(), Hostname: hostname, StartedAt: time.Now().UTC()}, nil
}

func writeOwner(file *os.File, owner Owner) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "\npid=%d\nhostname=%s\nstarted_at=%s\n", owner.PID, owner.Hostname, owner.StartedAt.Format(time.RFC3339Nano))
	if owner.DashboardAddress != "" {
		fmt.Fprintf(&buf, "dashboard_address=%s\n", owner.DashboardAddress)
	}
	if owner.Metadata != "" {
		fmt.Fprintf(&buf, "metadata=%s\n", owner.Metadata)
	}
	if buf.Len() > maxOwnerMetadataBytes {
		return ErrMetadataTooLarge
	}
	if _, err := file.Seek(0, 0); err != nil {
		return fmt.Errorf("seek instance lock: %w", err)
	}
	if _, err := file.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("write instance lock owner: %w", err)
	}
	if err := file.Truncate(int64(buf.Len())); err != nil {
		return fmt.Errorf("truncate instance lock: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync instance lock owner: %w", err)
	}
	return nil
}

func clearOwner(file *os.File) error {
	if err := file.Truncate(0); err != nil {
		return fmt.Errorf("clear instance lock owner: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync cleared instance lock owner: %w", err)
	}
	return nil
}

func readLockedOwnerPath(path string) (Owner, error) {
	file, err := os.Open(path)
	if err != nil {
		return Owner{}, err
	}
	owner, readErr := readLockedOwner(file)
	return owner, errors.Join(readErr, file.Close())
}

func readOwner(file *os.File) (Owner, error) {
	if _, err := file.Seek(0, 0); err != nil {
		return Owner{}, fmt.Errorf("seek instance lock owner: %w", err)
	}
	return scanOwner(file)
}

func readLockedOwner(file *os.File) (Owner, error) {
	if err := seekLockedOwner(file); err != nil {
		return Owner{}, fmt.Errorf("seek locked instance lock owner: %w", err)
	}
	return scanOwner(file)
}

func scanOwner(file *os.File) (Owner, error) {
	data, err := io.ReadAll(io.LimitReader(file, maxOwnerMetadataBytes+1))
	if err != nil {
		return Owner{}, fmt.Errorf("read instance lock owner: %w", err)
	}
	if len(data) > maxOwnerMetadataBytes {
		return Owner{}, ErrMetadataTooLarge
	}
	if len(data) == 0 {
		return Owner{}, errEmptyOwner
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return Owner{}, errors.New("invalid instance lock metadata")
	}

	var (
		pidRaw           string
		hostname         string
		startedAtRaw     string
		dashboardAddress string
		metadata         string
	)
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if !ok {
			return Owner{}, errors.New("invalid instance lock metadata line")
		}
		switch strings.TrimSpace(key) {
		case "pid":
			pidRaw = strings.TrimSpace(value)
		case "hostname":
			hostname = strings.TrimSpace(value)
		case "started_at":
			startedAtRaw = strings.TrimSpace(value)
		case "dashboard_address":
			dashboardAddress = strings.TrimSpace(value)
		case "metadata":
			metadata = strings.TrimSpace(value)
		default:
			return Owner{}, fmt.Errorf("unexpected instance lock metadata key %q", strings.TrimSpace(key))
		}
	}
	pid, err := strconv.Atoi(pidRaw)
	if err != nil || pid <= 0 {
		return Owner{}, fmt.Errorf("invalid pid %q", pidRaw)
	}
	if hostname == "" {
		return Owner{PID: pid}, errors.New("hostname is missing")
	}
	startedAt, err := time.Parse(time.RFC3339Nano, startedAtRaw)
	if err != nil {
		return Owner{PID: pid, Hostname: hostname}, fmt.Errorf("invalid started_at %q: %w", startedAtRaw, err)
	}
	return Owner{PID: pid, Hostname: hostname, StartedAt: startedAt, DashboardAddress: dashboardAddress, Metadata: metadata}, nil
}

func claimLocal(path string) bool {
	localLocks.Lock()
	defer localLocks.Unlock()
	if _, exists := localLocks.paths[path]; exists {
		return false
	}
	localLocks.paths[path] = struct{}{}
	return true
}

func releaseLocal(path string) {
	localLocks.Lock()
	defer localLocks.Unlock()
	delete(localLocks.paths, path)
}

func isLocallyClaimed(path string) bool {
	localLocks.Lock()
	defer localLocks.Unlock()
	_, exists := localLocks.paths[path]
	return exists
}
