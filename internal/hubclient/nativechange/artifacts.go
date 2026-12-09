package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type nativeArtifacts struct {
	mu            sync.Mutex
	client        *artifact.Client
	directory     string
	base          string
	finished      bool
	incomplete    bool
	restored      bool
	spooledChunks int
	uploaded      int64
	sequence      int
	reservation   artifact.Reservation
	log           artifact.Upload
	diff          artifact.Upload
	journalRoot   string
	capture       func(context.Context, string, string) (artifact.GitCapture, error)
}

func (e *nativeExecution) attemptDiffBase() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastDiff != nil && artifact.ValidHash(e.lastDiff.BaseSHA, 40) {
		return e.lastDiff.BaseSHA
	}
	return ""
}

func (a *nativeArtifacts) bindServiceLocked(ctx context.Context, client *api.Client, native *api.NativeClient, lease tracker.NativeLease, data tracker.NativeRunData) (bool, error) {
	serviceID, artifactBytes := client.ArtifactConfiguration()
	if serviceID == "" {
		return false, nil
	}
	if artifactBytes <= artifact.MaxManifestBytes || artifactBytes > artifact.MaxArtifactBytes {
		return false, artifact.ErrInvalid
	}
	if a.client == nil {
		var bindings []artifact.Binding
		if err := client.Request(ctx, http.MethodGet, native.Scope()+"/artifact-services", nil, &bindings); err != nil {
			return false, err
		}
		for _, binding := range bindings {
			if binding.ServiceID != serviceID {
				continue
			}
			if !artifact.ValidOrigin(binding.Origin) || binding.Mode != "customer" && binding.Mode != "hosted" || binding.Mode == "hosted" && !binding.HostedOptIn {
				return false, artifact.ErrDenied
			}
			a.reservation.ServiceID, a.reservation.Mode, a.reservation.HostedOptIn = binding.ServiceID, binding.Mode, binding.HostedOptIn
			a.client = &artifact.Client{Origin: binding.Origin, Token: client.ArtifactToken}
		}
		if a.client == nil {
			return false, artifact.ErrMissing
		}
	}
	a.reservation = artifact.Reservation{
		ServiceID:    a.reservation.ServiceID,
		Mode:         a.reservation.Mode,
		HostedOptIn:  a.reservation.HostedOptIn,
		Scope:        artifact.Scope{OrganizationID: string(native.OrganizationID()), ProjectID: string(native.ProjectID()), WorkItemID: string(lease.WorkItemID), RunID: data.RunID, AttemptID: data.AttemptID},
		Key:          data.AttemptID + ":log",
		Kind:         "log",
		Bytes:        artifactBytes,
		LeaseID:      string(lease.ID),
		FencingToken: int64(lease.FencingToken),
	}
	return true, nil
}

func uploadMatchesReservation(u artifact.Upload, r artifact.Reservation) bool {
	if u.OrganizationID != "" && u.OrganizationID != r.OrganizationID {
		return false
	}
	if u.ProjectID != "" && u.ProjectID != r.ProjectID {
		return false
	}
	if u.WorkItemID != "" && u.WorkItemID != r.WorkItemID {
		return false
	}
	if u.RunID != "" && u.RunID != r.RunID {
		return false
	}
	if u.AttemptID != "" && u.AttemptID != r.AttemptID {
		return false
	}
	if u.ServiceID != "" && u.ServiceID != r.ServiceID {
		return false
	}
	if u.Kind != "" && u.Kind != r.Kind {
		return false
	}
	if u.Key != "" && u.Key != r.Key {
		return false
	}
	if u.LeaseID != "" && u.LeaseID != r.LeaseID {
		return false
	}
	if u.FencingToken != 0 && u.FencingToken != r.FencingToken {
		return false
	}
	return true
}

func localFrozenPrefixMatches(spoolDir string, objects int, totalBytes int64) (bool, error) {
	if spoolDir == "" {
		return false, nil
	}
	if objects == 0 {
		return totalBytes == 0, nil
	}
	info, err := os.Stat(filepath.Join(spoolDir, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Size() < totalBytes {
		return false, nil
	}
	var frozenBytes int64
	for seq := range objects {
		partInfo, err := os.Stat(filepath.Join(spoolDir, "part-"+strconv.Itoa(seq)))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		frozenBytes += partInfo.Size()
	}
	return frozenBytes == totalBytes, nil
}

func (a *nativeArtifacts) reconcileWithHubLocked(ctx context.Context, native *api.NativeClient, attemptID, spoolDir string) error {
	refs, err := native.Artifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID))
	if err != nil {
		return fmt.Errorf("read artifact receipts: %w", err)
	}
	logRefs := make(map[string]artifact.Reference)
	diffRefs := make(map[string]artifact.Reference)
	for _, ref := range refs {
		if ref.Scope != a.reservation.Scope || ref.ServiceID != a.reservation.ServiceID {
			continue
		}
		switch ref.Kind {
		case "log":
			if prev, ok := logRefs[ref.ArtifactID]; !ok || ref.Revision > prev.Revision {
				logRefs[ref.ArtifactID] = ref
			}
		case "diff":
			if prev, ok := diffRefs[ref.ArtifactID]; !ok || ref.Revision > prev.Revision {
				diffRefs[ref.ArtifactID] = ref
			}
		}
	}
	if len(logRefs) > 0 || a.log.ArtifactID != "" {
		u, err := a.client.Reserve(ctx, a.reservation)
		if err != nil {
			return fmt.Errorf("reserve log artifact: %w", err)
		}
		if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, a.reservation) {
			return fmt.Errorf("verify log artifact reservation: %w", artifact.ErrIntegrity)
		}
		if ref, ok := logRefs[u.ArtifactID]; ok {
			if ref.Availability != "available" || ref.Objects < 0 || ref.Bytes < 0 || ref.Kind != "log" {
				return fmt.Errorf("verify log artifact receipt: %w", artifact.ErrIntegrity)
			}
			matched, err := localFrozenPrefixMatches(spoolDir, ref.Objects, ref.Bytes)
			if err != nil {
				return err
			}
			if u.ManifestRevision > ref.Revision && !matched {
				return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d (receipt revision %d): %w", u.ArtifactID, u.ManifestRevision, ref.Revision, artifact.ErrConflict)
			}
			a.log = u
			if a.log.State == "" && (ref.State == "complete" || ref.State == "interrupted") {
				a.log.State = ref.State
			}
			a.sequence = ref.Objects
			if ref.Objects > 0 {
				if matched {
					a.uploaded = ref.Bytes
				} else {
					a.uploaded = 0
					if a.log.State != "complete" {
						a.incomplete = true
					}
				}
			}
		} else if u.ManifestRevision > 0 {
			if spoolDir == "" {
				return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
			}
			if _, statErr := os.Stat(filepath.Join(spoolDir, "part-0")); errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
			} else if statErr != nil {
				return statErr
			}
			a.log = u
		}
	}
	if len(diffRefs) > 0 || a.diff.ArtifactID != "" {
		r := a.reservation
		r.Kind, r.Key = "diff", attemptID+":diff"
		u, err := a.client.Reserve(ctx, r)
		if err != nil {
			return fmt.Errorf("reserve diff artifact: %w", err)
		}
		if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, r) {
			return fmt.Errorf("verify diff artifact reservation: %w", artifact.ErrIntegrity)
		}
		if ref, ok := diffRefs[u.ArtifactID]; ok {
			if ref.Availability != "available" || ref.Objects < 0 || ref.Bytes < 0 || ref.Kind != "diff" {
				return fmt.Errorf("verify diff artifact receipt: %w", artifact.ErrIntegrity)
			}
			if u.ManifestRevision > ref.Revision {
				return fmt.Errorf("reconcile diff artifact %s: unacknowledged revision %d (receipt revision %d): %w", u.ArtifactID, u.ManifestRevision, ref.Revision, artifact.ErrConflict)
			}
			if ref.State == "complete" && (u.State == "complete" || u.State == "") {
				u.State = "complete"
				a.diff = u
			}
		} else if u.ManifestRevision > 0 {
			return fmt.Errorf("reconcile diff artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
		}
	}
	return nil
}

func (e *nativeExecution) reconcileArtifacts(ctx context.Context) error {
	if e.scheduler == nil || e.scheduler.client == nil || e.claim.source == nil || e.claim.source.NativeClient() == nil {
		return nil
	}
	diffBase := e.attemptDiffBase()
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	configured, err := a.bindServiceLocked(ctx, e.scheduler.client, e.claim.source.NativeClient(), e.claim.lease, e.data)
	if err != nil || !configured {
		return err
	}
	if a.base == "" && diffBase != "" {
		a.base = diffBase
	}
	a.restored = true
	if err := a.reconcileWithHubLocked(ctx, e.claim.source.NativeClient(), e.data.AttemptID, a.directory); err != nil {
		return err
	}
	if a.log.State != "complete" {
		a.incomplete = true
	}
	return nil
}

func (e *nativeExecution) SetArtifactSource(journalRoot string, source func(context.Context, string, string) (artifact.GitCapture, error)) {
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	a.journalRoot, a.capture = journalRoot, source
}

func (a *nativeArtifacts) captureGit(ctx context.Context, directory, base, head string) (artifact.GitCapture, error) {
	if a.capture != nil {
		return a.capture(ctx, base, head)
	}
	return artifact.CaptureGit(ctx, directory, base, head, 3)
}

func (e *nativeExecution) PrepareArtifacts(ctx context.Context, directory string) error {
	diffBase := e.attemptDiffBase()
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.directory != "" {
		return nil
	}
	client := e.scheduler.client
	native := e.claim.source.NativeClient()
	configured, err := a.bindServiceLocked(ctx, client, native, e.claim.lease, e.data)
	if err != nil || !configured {
		return err
	}
	journalRoot := directory
	if a.capture != nil {
		if a.journalRoot == "" {
			return artifact.ErrInvalid
		}
		journalRoot = a.journalRoot
	}
	spoolDir := filepath.Join(journalRoot, ".detent", "artifacts", e.data.AttemptID)
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return err
	}
	basePath := filepath.Join(spoolDir, "base")
	saved, err := os.ReadFile(basePath)
	if err == nil {
		if !artifact.ValidHash(string(saved), 40) {
			return artifact.ErrIntegrity
		}
		a.base = string(saved)
		a.incomplete = true
	} else if errors.Is(err, os.ErrNotExist) {
		if a.base == "" && diffBase != "" {
			a.base = diffBase
		}
		if a.base == "" {
			capture, err := a.captureGit(ctx, directory, "HEAD", "HEAD")
			if err != nil {
				return err
			}
			a.base = capture.Capture.Head
		}
		if err := writeArtifactFile(basePath, []byte(a.base)); err != nil {
			return err
		}
	} else {
		return err
	}
	if err := a.reconcileWithHubLocked(ctx, native, e.data.AttemptID, spoolDir); err != nil {
		return err
	}
	a.directory = spoolDir
	return nil
}

func writeArtifactFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Sync(), file.Close())
}

func (e *nativeExecution) ArtifactLog(ctx context.Context, delta string) error {
	return e.appendArtifactLog(ctx, delta, true)
}

func (e *nativeExecution) SpoolArtifactLog(ctx context.Context, delta string) error {
	return e.appendArtifactLog(ctx, delta, false)
}

func (e *nativeExecution) appendArtifactLog(ctx context.Context, delta string, upload bool) error {
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.directory == "" || a.finished || delta == "" {
		return nil
	}
	if !utf8.ValidString(delta) {
		a.incomplete = true
		return artifact.ErrInvalid
	}
	file, err := os.OpenFile(filepath.Join(a.directory, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		a.incomplete = true
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if info.Size()+int64(len(delta)) > a.reservation.Bytes-artifact.MaxManifestBytes {
		a.incomplete = true
		return errors.Join(artifact.ErrQuota, file.Close())
	}
	_, writeErr := file.WriteString(delta)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		a.incomplete = true
		return err
	}
	if !upload {
		a.spooledChunks++
		return nil
	}
	err = a.flush(ctx, false)
	if errors.Is(err, artifact.ErrQuota) || errors.Is(err, artifact.ErrInvalid) {
		a.incomplete = true
	}
	return err
}

func (a *nativeArtifacts) flush(ctx context.Context, final bool) (resultErr error) {
	if a.log.ArtifactID == "" {
		u, err := a.client.Reserve(ctx, a.reservation)
		if err != nil {
			return err
		}
		if !uploadMatchesReservation(u, a.reservation) {
			return fmt.Errorf("verify log artifact reservation: %w", artifact.ErrIntegrity)
		}
		if u.ManifestRevision > 0 && a.sequence == 0 {
			if a.directory == "" {
				return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
			}
			if _, statErr := os.Stat(filepath.Join(a.directory, "part-0")); errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
			} else if statErr != nil {
				return statErr
			}
		}
		a.log = u
	}
	if a.log.State == "complete" || a.log.State == "interrupted" || a.directory == "" {
		return nil
	}
	file, err := os.Open(filepath.Join(a.directory, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	for a.uploaded < info.Size() {
		remaining := info.Size() - a.uploaded
		chunkPath := filepath.Join(a.directory, "part-"+strconv.Itoa(a.sequence))
		frozen, frozenErr := os.ReadFile(chunkPath)
		if frozenErr != nil && !errors.Is(frozenErr, os.ErrNotExist) {
			return frozenErr
		}
		if !final && remaining < 64<<10 && frozenErr != nil {
			return nil
		}
		size := min(remaining, 64<<10)
		if frozenErr == nil {
			if len(frozen) == 0 || len(frozen) > 64<<10 || int64(len(frozen)) > remaining {
				return artifact.ErrIntegrity
			}
			size = int64(len(frozen))
		}
		data := make([]byte, size)
		if _, err := file.ReadAt(data, a.uploaded); err != nil {
			return err
		}
		if !utf8.Valid(data) {
			end := len(data) - 1
			for end > 0 && !utf8.RuneStart(data[end]) {
				end--
			}
			data = data[:end]
			if len(data) == 0 || !utf8.Valid(data) {
				return artifact.ErrInvalid
			}
		}
		if frozenErr == nil {
			if !bytes.Equal(data, frozen) {
				return artifact.ErrIntegrity
			}
		} else if err := writeArtifactFile(chunkPath, data); err != nil {
			return err
		}
		p := artifact.Part{Sequence: a.sequence, MediaType: "text/plain; charset=utf-8", SHA256: artifact.Digest(data), Data: data}
		if _, err := a.client.Append(ctx, a.log.ArtifactID, p); err != nil {
			return err
		}
		a.sequence++
		a.uploaded += int64(len(data))
	}
	return nil
}

func (e *nativeExecution) FinalizeArtifacts(ctx context.Context, directory string) error {
	return e.FinalizeArtifactsWithSpoolCount(ctx, directory, 0)
}

func (e *nativeExecution) FinalizeArtifactsWithSpoolCount(ctx context.Context, directory string, expected int) error {
	diffBase := e.attemptDiffBase()
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return nil
	}
	if a.directory == "" && a.client == nil {
		return nil
	}
	if a.directory == "" && (directory != "" || a.capture != nil && a.journalRoot != "") {
		journalRoot := directory
		if a.capture != nil {
			if a.journalRoot == "" {
				return artifact.ErrInvalid
			}
			journalRoot = a.journalRoot
		}
		spoolDir := filepath.Join(journalRoot, ".detent", "artifacts", e.data.AttemptID)
		if err := os.MkdirAll(spoolDir, 0o700); err != nil {
			return err
		}
		if e.claim.source != nil && e.claim.source.NativeClient() != nil {
			if err := a.reconcileWithHubLocked(ctx, e.claim.source.NativeClient(), e.data.AttemptID, spoolDir); err != nil {
				return err
			}
		}
		a.directory = spoolDir
	}
	var bundle artifact.GitCapture
	if a.diff.State != "complete" {
		var bundlePath string
		if a.directory != "" {
			bundlePath = filepath.Join(a.directory, "diff.json")
		}
		var saved []byte
		err := os.ErrNotExist
		if bundlePath != "" {
			saved, err = os.ReadFile(bundlePath)
		}
		if err == nil {
			if err := json.Unmarshal(saved, &bundle); err != nil {
				return errors.Join(artifact.ErrIntegrity, err)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if a.base == "" && diffBase != "" {
				a.base = diffBase
			}
			if a.base == "" || directory == "" && a.capture == nil {
				a.incomplete = true
				return fmt.Errorf("capture artifact diff: missing base or workspace: %w", artifact.ErrMissing)
			}
			bundle, err = a.captureGit(ctx, directory, a.base, "HEAD")
			if err != nil {
				a.incomplete = true
				return err
			}
			if bundlePath != "" {
				data, err := json.Marshal(bundle)
				if err != nil {
					return err
				}
				if err := writeArtifactFile(bundlePath, data); err != nil {
					return err
				}
			}
		} else {
			return err
		}
	}
	if err := a.flush(ctx, true); err != nil {
		if !errors.Is(err, artifact.ErrQuota) {
			return err
		}
		a.incomplete = true
	}
	state := "complete"
	if a.incomplete || a.spooledChunks < expected {
		state = "interrupted"
	}
	if a.log.State != "complete" && a.log.State != "interrupted" {
		if _, err := a.client.Finalize(ctx, a.log.ArtifactID, state, nil); err != nil {
			return err
		}
		a.log.State = state
	}
	if a.diff.State != "complete" {
		r := a.reservation
		r.Kind, r.Key = "diff", e.data.AttemptID+":diff"
		u, err := a.client.Reserve(ctx, r)
		if err != nil {
			return err
		}
		if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, r) {
			return fmt.Errorf("verify diff artifact reservation: %w", artifact.ErrIntegrity)
		}
		if u.State != "complete" {
			for _, part := range bundle.Parts {
				if _, err := a.client.Append(ctx, u.ArtifactID, part); err != nil {
					return err
				}
			}
		}
		if _, err := a.client.Finalize(ctx, u.ArtifactID, "complete", &bundle.Capture); err != nil {
			return err
		}
		u.State = "complete"
		a.diff = u
	}
	a.finished = true
	return nil
}
