package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type logSegmentOffset struct {
	Sequence int   `json:"sequence"`
	Bytes    int64 `json:"bytes"`
	Pending  bool  `json:"pending,omitempty"`
}

type nativeArtifacts struct {
	mu                sync.Mutex
	client            *artifact.Client
	transport         http.RoundTripper
	directory         string
	base              string
	head              string
	finished          bool
	incomplete        bool
	restored          bool
	reconnected       bool
	logPendingSpool   bool
	logReplayDisabled bool
	logUncertain      bool
	diffUncertain     bool
	spooledChunks     int
	logBaseBytes      int64
	uploaded          int64
	sequence          int
	diffSequence      int
	diffBytes         int64
	diffObjects       []artifact.Object
	diffCapture       *artifact.Capture
	reservation       artifact.Reservation
	log               artifact.Upload
	diff              artifact.Upload
	journalRoot       string
	capture           func(context.Context, string, string) (artifact.GitCapture, error)
}

func (a *nativeArtifacts) clientTransportLocked() http.RoundTripper {
	if a.client != nil && a.client.Transport != nil {
		return a.client.Transport
	}
	return a.transport
}

func (e *nativeExecution) SetArtifactTransport(transport http.RoundTripper) {
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	a.transport = transport
	if a.client != nil {
		a.client.Transport = transport
	}
}

func (e *nativeExecution) artifactTransport() http.RoundTripper {
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.clientTransportLocked()
}

func (e *nativeExecution) attemptDiffCommits() (base, head string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attemptDiffCommitsLocked()
}

func (e *nativeExecution) attemptDiffCommitsLocked() (base, head string, err error) {
	handoff := e.data.Handoff
	if e.pending != nil && e.pending.Data.Handoff != nil {
		handoff = e.pending.Data.Handoff
	}
	if e.deferredCheckpoint != nil {
		handoff = &e.deferredCheckpoint.Handoff
	}
	if handoff != nil {
		if artifact.ValidHash(handoff.BaseSHA, 40) {
			base = handoff.BaseSHA
		}
		if artifact.ValidHash(handoff.HeadSHA, 40) {
			head = handoff.HeadSHA
		}
	}
	if artifact.ValidHash(e.worktreeHead, 40) {
		if head != "" && head != e.worktreeHead {
			return "", "", fmt.Errorf("reconcile attempt diff commits: checkpoint head %s != worktree head %s: %w", head, e.worktreeHead, artifact.ErrIntegrity)
		}
		head = e.worktreeHead
	}
	if e.change != nil {
		if artifact.ValidHash(e.change.BaseSHA, 40) {
			if base != "" && base != e.change.BaseSHA {
				return "", "", fmt.Errorf("reconcile attempt diff commits: base %s != change base %s: %w", base, e.change.BaseSHA, artifact.ErrIntegrity)
			}
			base = e.change.BaseSHA
		}
		if artifact.ValidHash(e.change.HeadSHA, 40) {
			if head != "" && head != e.change.HeadSHA {
				return "", "", fmt.Errorf("reconcile attempt diff commits: head %s != change head %s: %w", head, e.change.HeadSHA, artifact.ErrIntegrity)
			}
			head = e.change.HeadSHA
		}
	}
	if e.lastDiff != nil {
		if artifact.ValidHash(e.lastDiff.HeadSHA, 40) {
			if head != "" && head != e.lastDiff.HeadSHA {
				return base, head, fmt.Errorf("reconcile attempt diff commits: cached diff head %s != attempt head %s: %w", e.lastDiff.HeadSHA, head, artifact.ErrIntegrity)
			}
			head = e.lastDiff.HeadSHA
		}
		if artifact.ValidHash(e.lastDiff.BaseSHA, 40) {
			if base != "" && base != e.lastDiff.BaseSHA {
				return base, head, fmt.Errorf("reconcile attempt diff commits: cached diff base %s != attempt base %s: %w", e.lastDiff.BaseSHA, base, artifact.ErrIntegrity)
			}
			base = e.lastDiff.BaseSHA
		}
	}
	return base, head, nil
}

func (e *nativeExecution) loadRecordedAttemptDiffCommits(ctx context.Context) (base, head string, err error) {
	if e.claim.source == nil || e.claim.source.NativeClient() == nil || e.data.AttemptID == "" {
		return "", "", nil
	}
	native := e.claim.source.NativeClient()
	path, err := api.NativeAttemptDiffPath(e.data.AttemptID)
	if err != nil {
		return "", "", err
	}
	var diff tracker.AttemptDiff
	if err := native.Transport().Request(ctx, http.MethodGet, native.Scope()+path, nil, &diff); err != nil {
		var apiErr *api.APIError
		if errors.As(err, &apiErr) && apiErr != nil && apiErr.Status == http.StatusNotFound {
			return "", "", nil
		}
		return "", "", fmt.Errorf("read recorded attempt diff: %w", err)
	}
	if diff.AttemptID != e.data.AttemptID || diff.Producer.LeaseID != e.claim.lease.ID || diff.Producer.FencingToken != e.claim.lease.FencingToken {
		return "", "", fmt.Errorf("verify recorded attempt diff: %w", artifact.ErrConflict)
	}
	if artifact.ValidHash(diff.BaseSHA, 40) {
		base = diff.BaseSHA
	}
	if artifact.ValidHash(diff.HeadSHA, 40) {
		head = diff.HeadSHA
	}
	return base, head, nil
}

func mergeAttemptDiffCommits(base, head, recordedBase, recordedHead string) (string, string, error) {
	if recordedBase != "" {
		if base != "" && base != recordedBase {
			return "", "", fmt.Errorf("reconcile attempt diff commits: base %s != recorded diff base %s: %w", base, recordedBase, artifact.ErrIntegrity)
		}
		base = recordedBase
	}
	if recordedHead != "" {
		if head != "" && head != recordedHead {
			return "", "", fmt.Errorf("reconcile attempt diff commits: head %s != recorded diff head %s: %w", head, recordedHead, artifact.ErrIntegrity)
		}
		head = recordedHead
	}
	return base, head, nil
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
			a.client = &artifact.Client{Origin: binding.Origin, Token: client.ArtifactToken, Transport: a.transport}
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

func readLogSegmentOffset(spoolDir string) (logSegmentOffset, bool, error) {
	if spoolDir == "" {
		return logSegmentOffset{}, false, nil
	}
	raw, err := os.ReadFile(filepath.Join(spoolDir, "log-offset"))
	if errors.Is(err, os.ErrNotExist) {
		return logSegmentOffset{}, false, nil
	}
	if err != nil {
		return logSegmentOffset{}, false, err
	}
	var offset logSegmentOffset
	if err := json.Unmarshal(raw, &offset); err != nil {
		return logSegmentOffset{}, false, fmt.Errorf("decode local log offset: %w", artifact.ErrIntegrity)
	}
	if offset.Pending {
		if offset.Sequence != 0 || offset.Bytes != 0 {
			return logSegmentOffset{}, false, fmt.Errorf("validate local log offset: %w", artifact.ErrIntegrity)
		}
		return offset, true, nil
	}
	if offset.Sequence < 0 || offset.Bytes < 0 || (offset.Sequence == 0) != (offset.Bytes == 0) {
		return logSegmentOffset{}, false, fmt.Errorf("validate local log offset: %w", artifact.ErrIntegrity)
	}
	return offset, true, nil
}

func markPendingLogSegmentOffset(spoolDir string) error {
	if spoolDir == "" {
		return nil
	}
	if _, hasOffset, err := readLogSegmentOffset(spoolDir); err != nil {
		return err
	} else if hasOffset {
		return nil
	}
	info, err := os.Stat(filepath.Join(spoolDir, "log"))
	if err == nil && info.Size() > 0 {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeLogSegmentOffset(spoolDir, logSegmentOffset{Pending: true})
}

func clearPendingLogSegmentOffset(spoolDir string) error {
	if spoolDir == "" {
		return nil
	}
	offset, hasOffset, err := readLogSegmentOffset(spoolDir)
	if err != nil {
		return err
	}
	if !hasOffset || !offset.Pending {
		return nil
	}
	if err := os.Remove(filepath.Join(spoolDir, "log-offset")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeLogSegmentOffset(spoolDir string, offset logSegmentOffset) error {
	raw, err := json.Marshal(offset)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(spoolDir, "log-offset-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, writeErr := tmp.Write(raw)
	if err := errors.Join(writeErr, tmp.Sync(), tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmpPath))
	}
	if err := os.Rename(tmpPath, filepath.Join(spoolDir, "log-offset")); err != nil {
		return errors.Join(err, os.Remove(tmpPath))
	}
	return nil
}

func readArtifactManifest(ctx context.Context, native *api.NativeClient, ref artifact.Reference) (artifact.Manifest, error) {
	return readArtifactManifestWithTransport(ctx, native, ref, nil)
}

func readArtifactManifestWithTransport(ctx context.Context, native *api.NativeClient, ref artifact.Reference, transport http.RoundTripper) (artifact.Manifest, error) {
	grant, err := native.ArtifactGrant(ctx, tracker.NativeWorkItemID(ref.WorkItemID), ref.ArtifactID, ref.Revision)
	if err != nil {
		if api.NativePublicationUnavailable(err) {
			return artifact.Manifest{}, fmt.Errorf("request artifact read grant %s rev %d: %w", ref.ArtifactID, ref.Revision, errors.Join(artifact.ErrStorage, err))
		}
		return artifact.Manifest{}, fmt.Errorf("request artifact read grant %s rev %d: %w", ref.ArtifactID, ref.Revision, err)
	}
	if !artifact.ValidOrigin(grant.Origin) || grant.SHA256 != ref.SHA256 {
		return artifact.Manifest{}, fmt.Errorf("verify artifact read grant %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrIntegrity)
	}
	if transport == nil {
		owned := &http.Transport{}
		defer owned.CloseIdleConnections()
		transport = owned
	}
	httpClient := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	path := fmt.Sprintf("/v1/artifacts/%s/manifests/%d", ref.ArtifactID, ref.Revision)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, grant.Origin+path, nil)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("build artifact manifest request: %w", artifact.ErrInvalid)
	}
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return artifact.Manifest{}, fmt.Errorf("fetch artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, errors.Join(artifact.ErrStorage, ctxErr))
		}
		return artifact.Manifest{}, fmt.Errorf("fetch artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrStorage)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return artifact.Manifest{}, fmt.Errorf("fetch artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrMissing)
		}
		return artifact.Manifest{}, fmt.Errorf("fetch artifact manifest %s rev %d (status %d): %w", ref.ArtifactID, ref.Revision, resp.StatusCode, artifact.ErrStorage)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, artifact.MaxManifestBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return artifact.Manifest{}, fmt.Errorf("read artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, errors.Join(artifact.ErrStorage, ctxErr))
		}
		return artifact.Manifest{}, fmt.Errorf("read artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrStorage)
	}
	if int64(len(raw)) > artifact.MaxManifestBytes {
		return artifact.Manifest{}, fmt.Errorf("read artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrIntegrity)
	}
	if artifact.Digest(raw) != ref.SHA256 {
		return artifact.Manifest{}, fmt.Errorf("verify artifact manifest digest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrIntegrity)
	}
	var manifest artifact.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return artifact.Manifest{}, fmt.Errorf("decode artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrIntegrity)
	}
	if manifest.Scope != ref.Scope || manifest.ArtifactID != ref.ArtifactID || manifest.Revision != ref.Revision || manifest.Kind != ref.Kind || manifest.TotalBytes != ref.Bytes || len(manifest.Objects) != ref.Objects {
		return artifact.Manifest{}, fmt.Errorf("verify artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrIntegrity)
	}
	if manifest.Kind == "log" || manifest.State == "complete" {
		if err := manifest.Validate(); err != nil {
			return artifact.Manifest{}, fmt.Errorf("validate artifact manifest %s rev %d: %w", ref.ArtifactID, ref.Revision, artifact.ErrIntegrity)
		}
	}
	return manifest, nil
}

type localLogPrefixMatch int

const (
	localLogPrefixAbsent localLogPrefixMatch = iota
	localLogPrefixFull
	localLogPrefixTruncated
)

func verifyLocalLogPrefix(ctx context.Context, native *api.NativeClient, spoolDir string, ref artifact.Reference, base logSegmentOffset, transport http.RoundTripper) (match localLogPrefixMatch, resultErr error) {
	if base.Sequence > ref.Objects || base.Bytes > ref.Bytes {
		return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: local log offset (%d, %d) exceeds acknowledged receipt (%d, %d): %w", ref.ArtifactID, base.Sequence, base.Bytes, ref.Objects, ref.Bytes, artifact.ErrConflict)
	}
	if base.Sequence == ref.Objects && base.Bytes != ref.Bytes {
		return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: local log offset bytes %d != acknowledged receipt %d: %w", ref.ArtifactID, base.Bytes, ref.Bytes, artifact.ErrIntegrity)
	}
	if spoolDir == "" {
		return localLogPrefixAbsent, nil
	}
	logPath := filepath.Join(spoolDir, "log")
	info, err := os.Stat(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return localLogPrefixAbsent, nil
	}
	if err != nil {
		return localLogPrefixAbsent, err
	}
	if info.Size() == 0 {
		return localLogPrefixAbsent, nil
	}
	if ref.Objects == base.Sequence {
		return localLogPrefixFull, nil
	}
	expectedLocalBytes := ref.Bytes - base.Bytes
	manifest, err := readArtifactManifestWithTransport(ctx, native, ref, transport)
	if err != nil {
		return localLogPrefixAbsent, err
	}
	file, err := os.Open(logPath)
	if err != nil {
		return localLogPrefixAbsent, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	var offset int64
	truncated := info.Size() < expectedLocalBytes
	for seq, obj := range manifest.Objects {
		if obj.Sequence != seq || obj.Offset != offset || obj.Size < 0 {
			return localLogPrefixAbsent, fmt.Errorf("verify log manifest %s object %d: %w", ref.ArtifactID, seq, artifact.ErrIntegrity)
		}
		if seq < base.Sequence {
			offset += obj.Size
			continue
		}
		if seq == base.Sequence && offset != base.Bytes {
			return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: local log offset %d != manifest part %d offset %d: %w", ref.ArtifactID, base.Bytes, seq, offset, artifact.ErrIntegrity)
		}
		localPos := offset - base.Bytes
		if localPos >= info.Size() {
			offset += obj.Size
			continue
		}
		if localPos+obj.Size > info.Size() {
			frozen, frozenErr := os.ReadFile(filepath.Join(spoolDir, "part-"+strconv.Itoa(seq)))
			if frozenErr != nil && !errors.Is(frozenErr, os.ErrNotExist) {
				return localLogPrefixAbsent, frozenErr
			}
			if frozenErr != nil || int64(len(frozen)) != obj.Size || artifact.Digest(frozen) != obj.SHA256 {
				return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: local log size %d is shorter than acknowledged prefix %d: %w", ref.ArtifactID, info.Size(), expectedLocalBytes, artifact.ErrConflict)
			}
			buf := make([]byte, info.Size()-localPos)
			if _, err := file.ReadAt(buf, localPos); err != nil {
				return localLogPrefixAbsent, fmt.Errorf("read local log prefix part %d: %w", seq, err)
			}
			if !bytes.Equal(buf, frozen[:len(buf)]) {
				return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: local log prefix mismatch at part %d: %w", ref.ArtifactID, seq, artifact.ErrIntegrity)
			}
			offset += obj.Size
			continue
		}
		buf := make([]byte, obj.Size)
		if _, err := file.ReadAt(buf, localPos); err != nil {
			return localLogPrefixAbsent, fmt.Errorf("read local log prefix part %d: %w", seq, err)
		}
		if artifact.Digest(buf) != obj.SHA256 {
			return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: local log prefix mismatch at part %d: %w", ref.ArtifactID, seq, artifact.ErrIntegrity)
		}
		frozen, frozenErr := os.ReadFile(filepath.Join(spoolDir, "part-"+strconv.Itoa(seq)))
		if frozenErr == nil && !bytes.Equal(frozen, buf) {
			return localLogPrefixAbsent, fmt.Errorf("reconcile log artifact %s: frozen part %d mismatch: %w", ref.ArtifactID, seq, artifact.ErrIntegrity)
		}
		if frozenErr != nil && !errors.Is(frozenErr, os.ErrNotExist) {
			return localLogPrefixAbsent, frozenErr
		}
		offset += obj.Size
	}
	if offset != ref.Bytes {
		return localLogPrefixAbsent, fmt.Errorf("verify log manifest %s total bytes: %w", ref.ArtifactID, artifact.ErrIntegrity)
	}
	if truncated {
		return localLogPrefixTruncated, nil
	}
	return localLogPrefixFull, nil
}

func validateVerifiedObjects(artifactID string, objects []artifact.Object) (int64, error) {
	var totalBytes int64
	for i, obj := range objects {
		if obj.Sequence != i || obj.Size < 0 || !artifact.ValidHash(obj.SHA256, 64) {
			return 0, fmt.Errorf("verify artifact %s object %d: %w", artifactID, i, artifact.ErrIntegrity)
		}
		totalBytes += obj.Size
	}
	return totalBytes, nil
}

func verifyDiffPrefix(artifactID string, bundle artifact.GitCapture, objects []artifact.Object) error {
	if len(objects) == 0 {
		return nil
	}
	if len(bundle.Parts) < len(objects) {
		return fmt.Errorf("verify diff artifact %s: captured %d parts, fewer than acknowledged %d: %w", artifactID, len(bundle.Parts), len(objects), artifact.ErrConflict)
	}
	for i, obj := range objects {
		part := bundle.Parts[i]
		if obj.Sequence != i || part.Sequence != i {
			return fmt.Errorf("verify diff artifact %s: part %d sequence %d mismatch: %w", artifactID, i, part.Sequence, artifact.ErrIntegrity)
		}
		if obj.Size != int64(len(part.Data)) || obj.SHA256 != part.SHA256 || obj.MediaType != part.MediaType || obj.Path != part.Path || obj.Side != part.Side {
			return fmt.Errorf("verify diff artifact %s: captured part %d does not match acknowledged object: %w", artifactID, i, artifact.ErrIntegrity)
		}
	}
	return nil
}

func (a *nativeArtifacts) latestLogReceiptLocked(ctx context.Context, native *api.NativeClient, artifactID string) (artifact.Reference, bool, error) {
	refs, err := native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID), a.reservation.AttemptID)
	if err != nil {
		return artifact.Reference{}, false, fmt.Errorf("read artifact receipts: %w", err)
	}
	var latest artifact.Reference
	found := false
	for _, ref := range refs {
		if ref.Scope != a.reservation.Scope || ref.Kind != "log" {
			continue
		}
		if ref.ServiceID != a.reservation.ServiceID {
			return artifact.Reference{}, false, fmt.Errorf("reconcile artifact %s: receipt service %s does not match configured service %s: %w", ref.ArtifactID, ref.ServiceID, a.reservation.ServiceID, artifact.ErrConflict)
		}
		if ref.ArtifactID != artifactID {
			return artifact.Reference{}, false, fmt.Errorf("reconcile log artifact %s: reservation does not match acknowledged receipt %s: %w", artifactID, ref.ArtifactID, artifact.ErrConflict)
		}
		if !found || ref.Revision > latest.Revision {
			latest = ref
			found = true
		}
	}
	return latest, found, nil
}

func localUnacknowledgedLogReplayable(spoolDir string, base logSegmentOffset, artifactID string, objects []artifact.Object, totalBytes int64) (replayable bool, resultErr error) {
	if spoolDir == "" || base.Pending || len(objects) == 0 {
		return false, nil
	}
	if len(objects) < base.Sequence || totalBytes < base.Bytes {
		return false, nil
	}
	logFile, err := os.Open(filepath.Join(spoolDir, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, logFile.Close()) }()
	info, err := logFile.Stat()
	if err != nil {
		return false, err
	}
	expectedLocalBytes := totalBytes - base.Bytes
	if info.Size() < expectedLocalBytes {
		return false, nil
	}
	var offset int64
	for seq, obj := range objects {
		if obj.Sequence != seq || obj.Offset != offset || obj.Size < 0 {
			return false, fmt.Errorf("verify log artifact %s object %d: %w", artifactID, seq, artifact.ErrIntegrity)
		}
		if seq < base.Sequence {
			offset += obj.Size
			continue
		}
		if seq == base.Sequence && offset != base.Bytes {
			return false, fmt.Errorf("reconcile log artifact %s: local log offset %d != object %d offset %d: %w", artifactID, base.Bytes, seq, offset, artifact.ErrIntegrity)
		}
		if obj.Size == 0 {
			return false, nil
		}
		frozen, err := os.ReadFile(filepath.Join(spoolDir, "part-"+strconv.Itoa(seq)))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if int64(len(frozen)) != obj.Size {
			return false, nil
		}
		buf := make([]byte, obj.Size)
		if _, err := logFile.ReadAt(buf, offset-base.Bytes); err != nil {
			return false, err
		}
		if !bytes.Equal(buf, frozen) || artifact.Digest(buf) != obj.SHA256 {
			return false, nil
		}
		offset += obj.Size
	}
	return offset == totalBytes, nil
}

func (a *nativeArtifacts) reconcileLogUploadLocked(ctx context.Context, native *api.NativeClient, u artifact.Upload, ref artifact.Reference, hasRef bool, spoolDir string) error {
	if hasRef {
		if ref.Availability != "available" || ref.Objects < 0 || ref.Bytes < 0 || ref.Kind != "log" {
			return fmt.Errorf("verify log artifact receipt: %w", artifact.ErrIntegrity)
		}
		finalized := u.State == "complete" || u.State == "interrupted" || ref.State == "complete" || ref.State == "interrupted"
		segOffset, hasSegOffset, err := readLogSegmentOffset(spoolDir)
		if err != nil {
			return err
		}
		if (u.State == "complete" || u.State == "interrupted") && ref.State != u.State {
			return fmt.Errorf("reconcile log artifact %s: unacknowledged state %q (receipt state %q): %w", u.ArtifactID, u.State, ref.State, artifact.ErrConflict)
		}
		if u.ManifestRevision > ref.Revision && u.State != "uploading" {
			return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d (receipt revision %d): %w", u.ArtifactID, u.ManifestRevision, ref.Revision, artifact.ErrConflict)
		}
		var (
			verifiedObjects int
			verifiedBytes   int64
			haveObjects     bool
		)
		if !finalized || u.ManifestRevision > ref.Revision {
			objects, err := a.client.Objects(ctx, u.ArtifactID)
			if err != nil {
				return fmt.Errorf("read log artifact objects %s: %w", u.ArtifactID, err)
			}
			totalBytes, err := validateVerifiedObjects(u.ArtifactID, objects)
			if err != nil {
				return err
			}
			verifiedObjects, verifiedBytes, haveObjects = len(objects), totalBytes, true
			if len(objects) < ref.Objects || (len(objects) == ref.Objects && totalBytes != ref.Bytes) {
				return fmt.Errorf("reconcile log artifact %s: verified objects (%d, %d) != receipt (%d, %d): %w", u.ArtifactID, len(objects), totalBytes, ref.Objects, ref.Bytes, artifact.ErrConflict)
			}
			if u.ManifestRevision > ref.Revision || len(objects) > ref.Objects || totalBytes > ref.Bytes {
				if spoolDir == "" && u.ManifestRevision <= ref.Revision {
					a.log = u
					a.sequence = ref.Objects
					a.uploaded = 0
					a.logBaseBytes = ref.Bytes
					a.incomplete = true
					a.logPendingSpool = true
					return nil
				}
				replayable, err := localUnacknowledgedLogReplayable(spoolDir, segOffset, u.ArtifactID, objects, totalBytes)
				if err != nil {
					return err
				}
				if !replayable {
					return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d objects %d (receipt revision %d objects %d): %w", u.ArtifactID, u.ManifestRevision, len(objects), ref.Revision, ref.Objects, artifact.ErrConflict)
				}
			}
		}
		prefixMatch := localLogPrefixAbsent
		if ref.Objects > 0 && !segOffset.Pending {
			prefixMatch, err = verifyLocalLogPrefix(ctx, native, spoolDir, ref, segOffset, a.clientTransportLocked())
			if err != nil {
				return err
			}
		}
		prevID, prevSeq, prevUploaded, prevBase := a.log.ArtifactID, a.sequence, a.uploaded, a.logBaseBytes
		a.log = u
		a.logPendingSpool = false
		if a.log.State == "" && (ref.State == "complete" || ref.State == "interrupted") {
			a.log.State = ref.State
		}
		a.sequence = ref.Objects
		if ref.Objects > 0 {
			if prefixMatch == localLogPrefixFull {
				a.uploaded = ref.Bytes - segOffset.Bytes
				a.logBaseBytes = segOffset.Bytes
				if prevID == u.ArtifactID && !finalized && haveObjects && prevSeq > ref.Objects && verifiedObjects == prevSeq && verifiedBytes == prevBase+prevUploaded && segOffset.Bytes == prevBase && u.ManifestRevision > ref.Revision {
					a.sequence = prevSeq
					a.uploaded = prevUploaded
				}
				if segOffset.Sequence > 0 && a.log.State != "complete" {
					a.incomplete = true
				}
			} else {
				if prefixMatch == localLogPrefixTruncated && spoolDir != "" {
					if err := os.Remove(filepath.Join(spoolDir, "log")); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
				a.uploaded = 0
				a.logBaseBytes = ref.Bytes
				if spoolDir != "" {
					wantOffset := logSegmentOffset{Sequence: ref.Objects, Bytes: ref.Bytes}
					if !hasSegOffset || segOffset != wantOffset {
						if err := writeLogSegmentOffset(spoolDir, wantOffset); err != nil {
							return err
						}
					}
				}
				if a.log.State != "complete" {
					a.incomplete = true
				}
			}
		} else if segOffset.Pending && !finalized {
			if err := clearPendingLogSegmentOffset(spoolDir); err != nil {
				return err
			}
		}
		return nil
	}
	if u.State != "uploading" && u.State != "" {
		return fmt.Errorf("reconcile log artifact %s: unacknowledged state %q: %w", u.ArtifactID, u.State, artifact.ErrConflict)
	}
	objects, err := a.client.Objects(ctx, u.ArtifactID)
	if err != nil {
		return fmt.Errorf("read log artifact objects %s: %w", u.ArtifactID, err)
	}
	totalBytes, err := validateVerifiedObjects(u.ArtifactID, objects)
	if err != nil {
		return err
	}
	if u.ManifestRevision > 0 || len(objects) > 0 {
		segOffset, _, err := readLogSegmentOffset(spoolDir)
		if err != nil {
			return err
		}
		if segOffset.Pending || segOffset.Sequence != 0 || segOffset.Bytes != 0 {
			return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d objects %d: %w", u.ArtifactID, u.ManifestRevision, len(objects), artifact.ErrConflict)
		}
		replayable, err := localUnacknowledgedLogReplayable(spoolDir, segOffset, u.ArtifactID, objects, totalBytes)
		if err != nil {
			return err
		}
		if !replayable {
			return fmt.Errorf("reconcile log artifact %s: unacknowledged revision %d objects %d: %w", u.ArtifactID, u.ManifestRevision, len(objects), artifact.ErrConflict)
		}
		a.log = u
		a.logPendingSpool = false
		return nil
	}
	a.log = u
	a.logPendingSpool = false
	if err := clearPendingLogSegmentOffset(spoolDir); err != nil {
		return err
	}
	return nil
}

func (a *nativeArtifacts) checkPendingUploadsLocked(ctx context.Context, native *api.NativeClient, kinds ...string) error {
	pending, err := native.AttemptPendingArtifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID), a.reservation.AttemptID)
	if err != nil {
		return fmt.Errorf("read pending artifact uploads: %w", err)
	}
	for _, upload := range pending {
		if upload.Scope != a.reservation.Scope || !slices.Contains(kinds, upload.Kind) {
			continue
		}
		if upload.ServiceID != a.reservation.ServiceID {
			return fmt.Errorf("reconcile pending %s artifact on service %s: service does not match configured service %s: %w", upload.Kind, upload.ServiceID, a.reservation.ServiceID, artifact.ErrConflict)
		}
	}
	return nil
}

var bestEffortLogFinalizeTimeout = 5 * time.Second

func (a *nativeArtifacts) reconcileWithHubLocked(ctx context.Context, native *api.NativeClient, attemptID, spoolDir string, bestEffortLogs, deferLogs bool) error {
	refs, err := native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID), a.reservation.AttemptID)
	if err != nil {
		return fmt.Errorf("read artifact receipts: %w", err)
	}
	logRefs := make(map[string]artifact.Reference)
	diffRefs := make(map[string]artifact.Reference)
	for _, ref := range refs {
		if ref.Scope != a.reservation.Scope || ref.Kind != "log" && ref.Kind != "diff" {
			continue
		}
		if ref.ServiceID != a.reservation.ServiceID {
			if bestEffortLogs && ref.Kind == "log" {
				slog.Warn("best-effort log artifact receipt service mismatch skipped", "artifact_id", ref.ArtifactID, "service_id", ref.ServiceID)
				a.incomplete = true
				continue
			}
			return fmt.Errorf("reconcile artifact %s: receipt service %s does not match configured service %s: %w", ref.ArtifactID, ref.ServiceID, a.reservation.ServiceID, artifact.ErrConflict)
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
	if err := a.checkPendingUploadsLocked(ctx, native, "diff"); err != nil {
		return err
	}
	if err := a.reconcileDiffWithHubLocked(ctx, native, attemptID, diffRefs); err != nil {
		return err
	}
	if deferLogs && a.diff.State != "complete" {
		return nil
	}
	logCtx := ctx
	if bestEffortLogs && bestEffortLogFinalizeTimeout > 0 {
		var cancel context.CancelFunc
		logCtx, cancel = context.WithTimeout(ctx, bestEffortLogFinalizeTimeout)
		defer cancel()
	}
	if err := a.reconcileLogWithHubLocked(logCtx, native, logRefs, spoolDir); err != nil {
		if !bestEffortLogs {
			return err
		}
		slog.Warn("best-effort log artifact reconciliation skipped", "artifact_id", a.log.ArtifactID, "error", err)
		a.incomplete = true
	}
	return nil
}

func (a *nativeArtifacts) reconcileLogWithHubLocked(ctx context.Context, native *api.NativeClient, logRefs map[string]artifact.Reference, spoolDir string) error {
	if err := a.checkPendingUploadsLocked(ctx, native, "log"); err != nil {
		return err
	}
	if len(logRefs) == 0 && a.log.ArtifactID == "" {
		return nil
	}
	u, err := a.client.Reserve(ctx, a.reservation)
	if err != nil {
		return fmt.Errorf("reserve log artifact: %w", err)
	}
	if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, a.reservation) {
		return fmt.Errorf("verify log artifact reservation: %w", artifact.ErrIntegrity)
	}
	if a.log.ArtifactID != "" && u.ArtifactID != a.log.ArtifactID {
		return fmt.Errorf("reconcile log artifact %s: reservation does not match existing upload %s: %w", u.ArtifactID, a.log.ArtifactID, artifact.ErrConflict)
	}
	ref, ok := logRefs[u.ArtifactID]
	if len(logRefs) > 0 && (!ok || len(logRefs) > 1) {
		return fmt.Errorf("reconcile log artifact %s: reservation does not match acknowledged receipt: %w", u.ArtifactID, artifact.ErrConflict)
	}
	return a.reconcileLogUploadLocked(ctx, native, u, ref, ok, spoolDir)
}

func (a *nativeArtifacts) reconcileDiffWithHubLocked(ctx context.Context, native *api.NativeClient, attemptID string, diffRefs map[string]artifact.Reference) error {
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
		if a.diff.ArtifactID != "" && u.ArtifactID != a.diff.ArtifactID {
			return fmt.Errorf("reconcile diff artifact %s: reservation does not match existing upload %s: %w", u.ArtifactID, a.diff.ArtifactID, artifact.ErrConflict)
		}
		if ref, ok := diffRefs[u.ArtifactID]; ok {
			if len(diffRefs) > 1 {
				return fmt.Errorf("reconcile diff artifact %s: multiple acknowledged receipts exist: %w", u.ArtifactID, artifact.ErrConflict)
			}
			if ref.Availability != "available" || ref.Objects < 0 || ref.Bytes < 0 || ref.Kind != "diff" {
				return fmt.Errorf("verify diff artifact receipt: %w", artifact.ErrIntegrity)
			}
			if u.ManifestRevision > ref.Revision {
				return fmt.Errorf("reconcile diff artifact %s: unacknowledged revision %d (receipt revision %d): %w", u.ArtifactID, u.ManifestRevision, ref.Revision, artifact.ErrConflict)
			}
			var diffCapture *artifact.Capture
			if ref.State == "complete" || u.State == "complete" {
				if ref.State != "complete" || (u.State != "complete" && u.State != "") {
					return fmt.Errorf("reconcile diff artifact %s: upload state %q != receipt state %q: %w", u.ArtifactID, u.State, ref.State, artifact.ErrConflict)
				}
				manifest, err := readArtifactManifestWithTransport(ctx, native, ref, a.clientTransportLocked())
				if err != nil {
					return err
				}
				if manifest.State != "complete" || manifest.Capture == nil {
					return fmt.Errorf("verify diff artifact %s capture: %w", u.ArtifactID, artifact.ErrIntegrity)
				}
				if a.base != "" && manifest.Capture.Base != a.base || a.head != "" && manifest.Capture.Head != a.head {
					return fmt.Errorf("verify diff artifact %s capture (%s..%s != %s..%s): %w", u.ArtifactID, manifest.Capture.Base, manifest.Capture.Head, a.base, a.head, artifact.ErrIntegrity)
				}
				u.State = "complete"
				capture := *manifest.Capture
				diffCapture = &capture
			}
			a.diff = u
			a.diffSequence = ref.Objects
			a.diffBytes = ref.Bytes
			a.diffCapture = diffCapture
			if u.State != "complete" {
				objects, err := a.client.Objects(ctx, u.ArtifactID)
				if err != nil {
					return err
				}
				totalBytes, err := validateVerifiedObjects(u.ArtifactID, objects)
				if err != nil {
					return err
				}
				if len(objects) != ref.Objects || totalBytes != ref.Bytes {
					return fmt.Errorf("reconcile diff artifact %s: verified objects (%d, %d) != receipt (%d, %d): %w", u.ArtifactID, len(objects), totalBytes, ref.Objects, ref.Bytes, artifact.ErrConflict)
				}
				a.diffObjects = objects
			}
		} else if len(diffRefs) > 0 {
			return fmt.Errorf("reconcile diff artifact %s: reservation does not match acknowledged receipt: %w", u.ArtifactID, artifact.ErrConflict)
		} else if u.ManifestRevision > 0 {
			return fmt.Errorf("reconcile diff artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
		}
	}
	return nil
}

func reconcileUnconfiguredArtifacts(ctx context.Context, native *api.NativeClient, scope artifact.Scope, bestEffortLogs bool) error {
	if scope.WorkItemID == "" || scope.AttemptID == "" {
		return nil
	}
	refs, err := native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(scope.WorkItemID), scope.AttemptID)
	if err != nil {
		return fmt.Errorf("read artifact receipts: %w", err)
	}
	for _, ref := range refs {
		if ref.Scope != scope || ref.Kind != "diff" && (bestEffortLogs || ref.Kind != "log") {
			continue
		}
		return fmt.Errorf("reconcile artifact %s on service %s: artifact service unavailable: %w", ref.ArtifactID, ref.ServiceID, artifact.ErrMissing)
	}
	pending, err := native.AttemptPendingArtifacts(ctx, tracker.NativeWorkItemID(scope.WorkItemID), scope.AttemptID)
	if err != nil {
		return fmt.Errorf("read pending artifact uploads: %w", err)
	}
	for _, upload := range pending {
		if upload.Scope != scope || upload.Kind != "diff" && (bestEffortLogs || upload.Kind != "log") {
			continue
		}
		return fmt.Errorf("reconcile pending %s artifact on service %s: artifact service unavailable: %w", upload.Kind, upload.ServiceID, artifact.ErrMissing)
	}
	return nil
}

func (a *nativeArtifacts) reconcileSealedDiffLocked(ctx context.Context, native *api.NativeClient, u artifact.Upload, bundle artifact.GitCapture) (artifact.Upload, error) {
	refs, err := native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID), a.reservation.AttemptID)
	if err != nil {
		return artifact.Upload{}, fmt.Errorf("read artifact receipts: %w", err)
	}
	var latest artifact.Reference
	found := false
	for _, ref := range refs {
		if ref.Scope != a.reservation.Scope || ref.Kind != "diff" {
			continue
		}
		if ref.ServiceID != a.reservation.ServiceID {
			return artifact.Upload{}, fmt.Errorf("reconcile artifact %s: receipt service %s does not match configured service %s: %w", ref.ArtifactID, ref.ServiceID, a.reservation.ServiceID, artifact.ErrConflict)
		}
		if ref.ArtifactID != u.ArtifactID {
			return artifact.Upload{}, fmt.Errorf("reconcile diff artifact %s: reservation does not match acknowledged receipt %s: %w", u.ArtifactID, ref.ArtifactID, artifact.ErrConflict)
		}
		if !found || ref.Revision > latest.Revision {
			latest = ref
			found = true
		}
	}
	if !found || u.ManifestRevision > latest.Revision {
		return artifact.Upload{}, fmt.Errorf("reconcile diff artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
	}
	if latest.Availability != "available" || latest.Objects < 0 || latest.Bytes < 0 || latest.Kind != "diff" {
		return artifact.Upload{}, fmt.Errorf("verify diff artifact receipt: %w", artifact.ErrIntegrity)
	}
	manifest, err := readArtifactManifestWithTransport(ctx, native, latest, a.clientTransportLocked())
	if err != nil {
		return artifact.Upload{}, err
	}
	if manifest.Capture == nil || *manifest.Capture != bundle.Capture {
		return artifact.Upload{}, fmt.Errorf("verify sealed diff artifact %s capture: %w", u.ArtifactID, artifact.ErrIntegrity)
	}
	if err := verifyDiffPrefix(u.ArtifactID, bundle, manifest.Objects); err != nil {
		return artifact.Upload{}, err
	}
	if manifest.State == "complete" && len(manifest.Objects) != len(bundle.Parts) {
		return artifact.Upload{}, fmt.Errorf("verify sealed diff artifact %s: sealed %d objects != captured %d parts: %w", u.ArtifactID, len(manifest.Objects), len(bundle.Parts), artifact.ErrIntegrity)
	}
	if latest.State == "complete" && (u.State == "complete" || u.State == "") {
		u.State = "complete"
	}
	a.diffSequence = latest.Objects
	a.diffBytes = latest.Bytes
	a.diffObjects = manifest.Objects
	capture := *manifest.Capture
	a.diffCapture = &capture
	return u, nil
}

func (e *nativeExecution) reconcileArtifacts(ctx context.Context) error {
	if e.scheduler == nil || e.scheduler.client == nil || e.claim.source == nil || e.claim.source.NativeClient() == nil {
		return nil
	}
	diffBase, diffHead, diffErr := e.attemptDiffCommits()
	native := e.claim.source.NativeClient()
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	a.restored = true
	configured, err := a.bindServiceLocked(ctx, e.scheduler.client, native, e.claim.lease, e.data)
	if err != nil {
		return err
	}
	if !configured {
		return reconcileUnconfiguredArtifacts(ctx, native, artifact.Scope{
			OrganizationID: string(native.OrganizationID()),
			ProjectID:      string(native.ProjectID()),
			WorkItemID:     string(e.claim.lease.WorkItemID),
			RunID:          e.data.RunID,
			AttemptID:      e.data.AttemptID,
		}, true)
	}
	if diffErr == nil && a.base == "" && diffBase != "" {
		a.base = diffBase
	}
	if a.head == "" && diffHead != "" {
		a.head = diffHead
	}
	if err := a.reconcileWithHubLocked(ctx, native, e.data.AttemptID, a.directory, true, false); err != nil {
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
	e.mu.Lock()
	diffBase, diffHead, diffErr := e.attemptDiffCommitsLocked()
	reconnecting := e.reconnecting
	e.mu.Unlock()
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.directory != "" {
		return nil
	}
	recovered := a.restored || a.reconnected || reconnecting
	if a.restored && a.head == "" && diffHead != "" {
		a.head = diffHead
	}
	client := e.scheduler.client
	native := e.claim.source.NativeClient()
	configured, err := a.bindServiceLocked(ctx, client, native, e.claim.lease, e.data)
	if err != nil {
		return err
	}
	if !configured {
		if recovered {
			return reconcileUnconfiguredArtifacts(ctx, native, artifact.Scope{
				OrganizationID: string(native.OrganizationID()),
				ProjectID:      string(native.ProjectID()),
				WorkItemID:     string(e.claim.lease.WorkItemID),
				RunID:          e.data.RunID,
				AttemptID:      e.data.AttemptID,
			}, true)
		}
		return nil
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
	if recovered && diffErr == nil && (a.base == "" && diffBase == "" || a.restored && a.head == "" && diffHead == "") {
		recordedBase, recordedHead, err := e.loadRecordedAttemptDiffCommits(ctx)
		if err != nil {
			return err
		}
		diffBase, diffHead, err = mergeAttemptDiffCommits(diffBase, diffHead, recordedBase, recordedHead)
		if err != nil {
			return err
		}
		if a.restored && a.head == "" && diffHead != "" {
			a.head = diffHead
		}
	}
	if diffErr == nil && a.base == "" && diffBase != "" {
		a.base = diffBase
	}
	basePath := filepath.Join(spoolDir, "base")
	saved, err := os.ReadFile(basePath)
	if err == nil {
		savedBase := string(saved)
		if !artifact.ValidHash(savedBase, 40) {
			return artifact.ErrIntegrity
		}
		if a.base != "" && savedBase != a.base {
			return fmt.Errorf("verify saved artifact base: %w", artifact.ErrIntegrity)
		}
		a.base = savedBase
		a.incomplete = true
	} else if errors.Is(err, os.ErrNotExist) {
		if a.base == "" && !recovered {
			capture, err := a.captureGit(ctx, directory, "HEAD", "HEAD")
			if err != nil {
				return err
			}
			a.base = capture.Capture.Head
		}
		if a.base != "" {
			if err := writeArtifactFile(basePath, []byte(a.base)); err != nil {
				return err
			}
		}
	} else {
		return err
	}
	if err := a.reconcileWithHubLocked(ctx, native, e.data.AttemptID, spoolDir, true, false); err != nil {
		return err
	}
	if recovered && a.log.State != "complete" {
		a.incomplete = true
	}
	if recovered && a.log.ArtifactID == "" {
		if err := markPendingLogSegmentOffset(spoolDir); err != nil {
			slog.Warn("best-effort log offset state invalid", "error", err)
			a.incomplete = true
			a.logReplayDisabled = true
		}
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
	if a.directory == "" || a.finished || delta == "" || a.logReplayDisabled {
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
	if a.logBaseBytes+info.Size()+int64(len(delta)) > a.reservation.Bytes-artifact.MaxManifestBytes {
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
	var native *api.NativeClient
	if e.claim.source != nil {
		native = e.claim.source.NativeClient()
	}
	err = a.flush(ctx, native, false)
	if errors.Is(err, artifact.ErrQuota) || errors.Is(err, artifact.ErrInvalid) {
		a.incomplete = true
	}
	return err
}

func (a *nativeArtifacts) reconcileUncertainLogLocked(ctx context.Context) error {
	if !a.logUncertain || a.log.ArtifactID == "" || a.log.State == "complete" || a.log.State == "interrupted" {
		return nil
	}
	u, err := a.client.Reserve(ctx, a.reservation)
	if err != nil {
		return err
	}
	if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, a.reservation) {
		return fmt.Errorf("verify log artifact reservation: %w", artifact.ErrIntegrity)
	}
	if u.ArtifactID != a.log.ArtifactID {
		return fmt.Errorf("reconcile log artifact %s: reservation does not match existing upload %s: %w", u.ArtifactID, a.log.ArtifactID, artifact.ErrConflict)
	}
	a.log = u
	if u.State == "complete" || u.State == "interrupted" {
		a.logUncertain = false
		return nil
	}
	objects, err := a.client.Objects(ctx, u.ArtifactID)
	if err != nil {
		return err
	}
	if _, err := validateVerifiedObjects(u.ArtifactID, objects); err != nil {
		return err
	}
	if len(objects) < a.sequence {
		return fmt.Errorf("reconcile log artifact %s: verified objects %d < acknowledged %d: %w", u.ArtifactID, len(objects), a.sequence, artifact.ErrConflict)
	}
	for seq := a.sequence; seq < len(objects); seq++ {
		obj := objects[seq]
		frozen, err := os.ReadFile(filepath.Join(a.directory, "part-"+strconv.Itoa(seq)))
		if err != nil {
			return fmt.Errorf("reconcile log artifact %s part %d: %w", u.ArtifactID, seq, err)
		}
		if int64(len(frozen)) != obj.Size || artifact.Digest(frozen) != obj.SHA256 {
			return fmt.Errorf("reconcile log artifact %s part %d: %w", u.ArtifactID, seq, artifact.ErrIntegrity)
		}
		a.sequence++
		a.uploaded += obj.Size
	}
	a.logUncertain = false
	return nil
}

func (a *nativeArtifacts) reconcileUncertainDiffLocked(ctx context.Context, attemptID string, bundle artifact.GitCapture) error {
	if !a.diffUncertain || a.diff.ArtifactID == "" || a.diff.State == "complete" {
		return nil
	}
	r := a.reservation
	r.Kind, r.Key = "diff", attemptID+":diff"
	u, err := a.client.Reserve(ctx, r)
	if err != nil {
		return err
	}
	if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, r) {
		return fmt.Errorf("verify diff artifact reservation: %w", artifact.ErrIntegrity)
	}
	if u.ArtifactID != a.diff.ArtifactID {
		return fmt.Errorf("reconcile diff artifact %s: reservation does not match existing upload %s: %w", u.ArtifactID, a.diff.ArtifactID, artifact.ErrConflict)
	}
	if u.State == "complete" {
		var expectedBytes int64
		for _, part := range bundle.Parts {
			expectedBytes += int64(len(part.Data))
		}
		prefix := artifact.FinalizePrefix{Objects: len(bundle.Parts), Bytes: expectedBytes}
		ref, err := a.client.FinalizeWithPrefix(ctx, u.ArtifactID, "complete", &bundle.Capture, prefix)
		if err != nil {
			return err
		}
		if ref.ArtifactID != u.ArtifactID || ref.State != "complete" || ref.Objects != prefix.Objects || ref.Bytes != prefix.Bytes {
			return fmt.Errorf("finalize diff artifact %s: sealed (%s, %d, %d) != expected (complete, %d, %d): %w", u.ArtifactID, ref.State, ref.Objects, ref.Bytes, prefix.Objects, prefix.Bytes, artifact.ErrConflict)
		}
		a.diff = u
		a.diff.State = "complete"
		a.diffSequence = prefix.Objects
		a.diffBytes = prefix.Bytes
		a.diffUncertain = false
		return nil
	}
	if u.State != "uploading" {
		return fmt.Errorf("reconcile diff artifact %s: unexpected state %q: %w", u.ArtifactID, u.State, artifact.ErrConflict)
	}
	objects, err := a.client.Objects(ctx, u.ArtifactID)
	if err != nil {
		return err
	}
	totalBytes, err := validateVerifiedObjects(u.ArtifactID, objects)
	if err != nil {
		return err
	}
	if len(objects) < a.diffSequence {
		return fmt.Errorf("reconcile diff artifact %s: verified objects %d < acknowledged %d: %w", u.ArtifactID, len(objects), a.diffSequence, artifact.ErrConflict)
	}
	if err := verifyDiffPrefix(u.ArtifactID, bundle, objects); err != nil {
		return err
	}
	a.diff = u
	a.diffObjects = objects
	a.diffSequence = len(objects)
	a.diffBytes = totalBytes
	a.diffUncertain = false
	return nil
}

func (a *nativeArtifacts) flush(ctx context.Context, native *api.NativeClient, final bool) (resultErr error) {
	if a.logReplayDisabled {
		return nil
	}
	if a.log.ArtifactID != "" && a.logUncertain {
		if err := a.reconcileUncertainLogLocked(ctx); err != nil {
			return err
		}
	}
	if a.log.ArtifactID == "" {
		if native != nil {
			if err := a.checkPendingUploadsLocked(ctx, native, "log"); err != nil {
				return err
			}
		}
		u, err := a.client.Reserve(ctx, a.reservation)
		if err != nil {
			return err
		}
		if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, a.reservation) {
			return fmt.Errorf("verify log artifact reservation: %w", artifact.ErrIntegrity)
		}
		if (u.ManifestRevision > 0 || u.RetainedBytes > 0 || a.restored || a.reconnected || u.State != "uploading" && u.State != "") && a.sequence == 0 {
			var ref artifact.Reference
			var hasRef bool
			if native != nil {
				ref, hasRef, err = a.latestLogReceiptLocked(ctx, native, u.ArtifactID)
				if err != nil {
					return err
				}
			}
			if err := a.reconcileLogUploadLocked(ctx, native, u, ref, hasRef, a.directory); err != nil {
				return err
			}
		} else {
			a.log = u
			if err := clearPendingLogSegmentOffset(a.directory); err != nil {
				return err
			}
		}
	}
	if a.logPendingSpool {
		slog.Warn("best-effort log artifact spool missing on finalize", "artifact_id", a.log.ArtifactID)
		a.incomplete = true
	}
	if a.log.State == "complete" || a.log.State == "interrupted" {
		if a.directory == "" {
			return nil
		}
		info, err := os.Stat(filepath.Join(a.directory, "log"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Size() > a.uploaded {
			return fmt.Errorf("reconcile log artifact %s: %d unacknowledged local log bytes after sealed state %q: %w", a.log.ArtifactID, info.Size()-a.uploaded, a.log.State, artifact.ErrConflict)
		}
		return nil
	}
	if a.directory == "" {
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
			a.logUncertain = true
			return err
		}
		a.sequence++
		a.uploaded += int64(len(data))
	}
	return nil
}

func (a *nativeArtifacts) releaseActiveLogQuotaSlotLocked(ctx context.Context, native *api.NativeClient, expected int, bestEffort bool) {
	if a.client == nil {
		return
	}
	if a.log.ArtifactID == "" && native != nil {
		if err := a.reconcileLogOnlyLocked(ctx, native, a.directory); err != nil {
			slog.Warn("best-effort log reconcile failed", "error", err)
		}
	}
	if a.log.ArtifactID == "" && a.reservation.Key != "" {
		if u, err := a.client.Reserve(ctx, a.reservation); err == nil && artifact.ValidID(u.ArtifactID, "artifact") && uploadMatchesReservation(u, a.reservation) {
			a.log = u
			if a.log.State != "complete" && a.log.State != "interrupted" {
				if ref, err := a.client.Finalize(ctx, a.log.ArtifactID, "interrupted", nil); err == nil {
					a.log.State = ref.State
					a.incomplete = true
				} else {
					slog.Warn("best-effort log quota release failed", "artifact_id", a.log.ArtifactID, "error", err)
				}
				return
			}
		}
	}
	if a.log.ArtifactID == "" || a.log.State == "complete" || a.log.State == "interrupted" {
		return
	}
	if a.logPendingSpool || a.logReplayDisabled {
		if ref, err := a.client.Finalize(ctx, a.log.ArtifactID, "interrupted", nil); err == nil {
			a.log.State = ref.State
			a.incomplete = true
		} else {
			slog.Warn("best-effort log quota release failed", "artifact_id", a.log.ArtifactID, "error", err)
		}
		return
	}
	if err := a.finalizeLogLocked(ctx, native, expected, bestEffort); err != nil {
		slog.Warn("best-effort log finalize failed", "artifact_id", a.log.ArtifactID, "error", err)
	}
}

func (a *nativeArtifacts) reconcileLogOnlyLocked(ctx context.Context, native *api.NativeClient, spoolDir string) error {
	refs, err := native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID), a.reservation.AttemptID)
	if err != nil {
		return err
	}
	logRefs := make(map[string]artifact.Reference)
	for _, ref := range refs {
		if ref.Scope != a.reservation.Scope || ref.Kind != "log" || ref.ServiceID != a.reservation.ServiceID {
			continue
		}
		if prev, ok := logRefs[ref.ArtifactID]; !ok || ref.Revision > prev.Revision {
			logRefs[ref.ArtifactID] = ref
		}
	}
	return a.reconcileLogWithHubLocked(ctx, native, logRefs, spoolDir)
}

func (a *nativeArtifacts) finalizeLogLocked(ctx context.Context, native *api.NativeClient, expected int, bestEffort bool) error {
	if a.logReplayDisabled {
		a.incomplete = true
		if a.log.ArtifactID != "" && a.log.State != "complete" && a.log.State != "interrupted" {
			if ref, err := a.client.Finalize(ctx, a.log.ArtifactID, "interrupted", nil); err == nil {
				a.log.State = ref.State
			} else {
				slog.Warn("best-effort log artifact interrupt failed", "artifact_id", a.log.ArtifactID, "error", err)
			}
		}
		return nil
	}
	if a.logPendingSpool {
		if !bestEffort {
			return fmt.Errorf("reconcile log artifact %s: unacknowledged verified objects without local spool: %w", a.log.ArtifactID, artifact.ErrConflict)
		}
		slog.Warn("best-effort log artifact spool missing on finalize", "artifact_id", a.log.ArtifactID)
		a.incomplete = true
		return nil
	}
	if a.client == nil {
		return nil
	}
	if err := a.flush(ctx, native, true); err != nil {
		if !errors.Is(err, artifact.ErrQuota) {
			if !bestEffort {
				return err
			}
			slog.Warn("best-effort log artifact flush failed", "artifact_id", a.log.ArtifactID, "error", err)
			a.incomplete = true
			return nil
		}
		a.incomplete = true
	}
	if (a.log.State == "complete" || a.log.State == "interrupted") && a.spooledChunks < expected {
		if !bestEffort {
			return fmt.Errorf("reconcile log artifact %s: %d unacknowledged spooled log chunks after sealed state %q: %w", a.log.ArtifactID, expected-a.spooledChunks, a.log.State, artifact.ErrConflict)
		}
		slog.Warn("best-effort log artifact sealed before spooled chunks flushed", "artifact_id", a.log.ArtifactID, "missing_chunks", expected-a.spooledChunks)
		a.incomplete = true
		return nil
	}
	state := "complete"
	if a.incomplete || a.spooledChunks < expected {
		state = "interrupted"
	}
	if a.log.State != "complete" && a.log.State != "interrupted" {
		prefix := artifact.FinalizePrefix{Objects: a.sequence, Bytes: a.logBaseBytes + a.uploaded}
		ref, err := a.client.FinalizeWithPrefix(ctx, a.log.ArtifactID, state, nil, prefix)
		if err != nil {
			a.logUncertain = true
			if !bestEffort {
				return err
			}
			slog.Warn("best-effort log artifact finalize failed", "artifact_id", a.log.ArtifactID, "error", err)
			a.incomplete = true
			return nil
		}
		if ref.ArtifactID != a.log.ArtifactID || ref.State != state || ref.Objects != prefix.Objects || ref.Bytes != prefix.Bytes {
			if !bestEffort {
				return fmt.Errorf("finalize log artifact %s: sealed (%s, %d, %d) != expected (%s, %d, %d): %w", a.log.ArtifactID, ref.State, ref.Objects, ref.Bytes, state, prefix.Objects, prefix.Bytes, artifact.ErrConflict)
			}
			slog.Warn("best-effort log artifact finalize mismatch", "artifact_id", a.log.ArtifactID, "sealed_state", ref.State, "expected_state", state)
			a.incomplete = true
			return nil
		}
		a.log.State = state
	}
	return nil
}

func (e *nativeExecution) FinalizeArtifacts(ctx context.Context, directory string) error {
	return e.FinalizeArtifactsWithSpoolCount(ctx, directory, 0)
}

func (e *nativeExecution) FinalizeArtifactsWithSpoolCount(ctx context.Context, directory string, expected int) error {
	e.mu.Lock()
	diffBase, diffHead, diffErr := e.attemptDiffCommitsLocked()
	reconnecting := e.reconnecting
	e.mu.Unlock()
	return e.finalizeArtifactsWithCommits(ctx, diffBase, diffHead, diffErr, reconnecting, directory, expected, true)
}

func (e *nativeExecution) finalizeRestoredArtifactsLocked(ctx context.Context) error {
	a := &e.artifacts
	a.mu.Lock()
	restored := a.restored
	finished := a.finished
	a.mu.Unlock()
	if !restored || finished {
		return nil
	}
	diffBase, diffHead, diffErr := e.attemptDiffCommitsLocked()
	return e.finalizeArtifactsWithCommits(ctx, diffBase, diffHead, diffErr, e.reconnecting, "", 0, true)
}

func (e *nativeExecution) finalizeArtifactsWithCommits(ctx context.Context, diffBase, diffHead string, diffErr error, reconnecting bool, directory string, expected int, bestEffortLogs bool) error {
	a := &e.artifacts
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished {
		return nil
	}
	recovered := a.restored || a.reconnected || reconnecting
	reconciled := false
	if a.directory == "" && a.client == nil {
		if !recovered || e.scheduler == nil || e.scheduler.client == nil || e.claim.source == nil || e.claim.source.NativeClient() == nil {
			return nil
		}
		native := e.claim.source.NativeClient()
		configured, err := a.bindServiceLocked(ctx, e.scheduler.client, native, e.claim.lease, e.data)
		if err != nil {
			return err
		}
		if !configured {
			return reconcileUnconfiguredArtifacts(ctx, native, artifact.Scope{
				OrganizationID: string(native.OrganizationID()),
				ProjectID:      string(native.ProjectID()),
				WorkItemID:     string(e.claim.lease.WorkItemID),
				RunID:          e.data.RunID,
				AttemptID:      e.data.AttemptID,
			}, bestEffortLogs)
		}
		if diffErr == nil && a.base == "" && diffBase != "" {
			a.base = diffBase
		}
		if a.head == "" && diffHead != "" {
			a.head = diffHead
		}
		if err := a.reconcileWithHubLocked(ctx, native, e.data.AttemptID, a.directory, bestEffortLogs, bestEffortLogs); err != nil {
			return err
		}
		reconciled = true
		if a.log.State != "complete" {
			a.incomplete = true
		}
	}
	if diffErr != nil {
		a.incomplete = true
		return diffErr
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
			if err := a.reconcileWithHubLocked(ctx, e.claim.source.NativeClient(), e.data.AttemptID, spoolDir, bestEffortLogs, bestEffortLogs); err != nil {
				return err
			}
		}
		a.directory = spoolDir
	} else if !reconciled && !a.diffUncertain && a.client != nil && recovered && e.claim.source != nil && e.claim.source.NativeClient() != nil {
		if err := a.reconcileWithHubLocked(ctx, e.claim.source.NativeClient(), e.data.AttemptID, a.directory, bestEffortLogs, bestEffortLogs); err != nil {
			return err
		}
		if a.directory == "" && a.log.State != "complete" {
			a.incomplete = true
		}
	}
	if recovered && (a.base == "" && diffBase == "" || a.head == "" && diffHead == "") {
		recordedBase, recordedHead, err := e.loadRecordedAttemptDiffCommits(ctx)
		if err != nil {
			return err
		}
		diffBase, diffHead, err = mergeAttemptDiffCommits(diffBase, diffHead, recordedBase, recordedHead)
		if err != nil {
			return err
		}
	}
	if a.logPendingSpool && !bestEffortLogs {
		return fmt.Errorf("reconcile log artifact %s: unacknowledged verified objects without local spool: %w", a.log.ArtifactID, artifact.ErrConflict)
	}
	var bundle artifact.GitCapture
	if a.diff.State == "complete" && a.diffCapture != nil {
		checkBase := a.base
		if checkBase == "" {
			checkBase = diffBase
		}
		checkHead := a.head
		if checkHead == "" {
			checkHead = diffHead
		}
		if checkBase != "" && a.diffCapture.Base != checkBase || checkHead != "" && a.diffCapture.Head != checkHead {
			a.incomplete = true
			return fmt.Errorf("verify diff artifact %s capture (%s..%s != %s..%s): %w", a.diff.ArtifactID, a.diffCapture.Base, a.diffCapture.Head, checkBase, checkHead, artifact.ErrIntegrity)
		}
	}
	if a.diff.State != "complete" {
		if a.base != "" && diffBase != "" && a.base != diffBase {
			a.incomplete = true
			return fmt.Errorf("verify attempt diff base (%s != %s): %w", a.base, diffBase, artifact.ErrIntegrity)
		}
		if a.head != "" && diffHead != "" && a.head != diffHead {
			a.incomplete = true
			return fmt.Errorf("verify attempt diff head (%s != %s): %w", a.head, diffHead, artifact.ErrIntegrity)
		}
		if a.base == "" && diffBase != "" {
			a.base = diffBase
		}
		if a.head == "" && diffHead != "" {
			a.head = diffHead
		}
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
			if a.base != "" && bundle.Capture.Base != a.base || a.head != "" && bundle.Capture.Head != a.head {
				a.incomplete = true
				return fmt.Errorf("verify saved artifact diff: %w", artifact.ErrIntegrity)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if a.base == "" || directory == "" && a.capture == nil {
				a.incomplete = true
				return fmt.Errorf("capture artifact diff: missing base or workspace: %w", artifact.ErrMissing)
			}
			headRef := a.head
			if headRef == "" {
				if a.restored {
					a.incomplete = true
					return fmt.Errorf("capture artifact diff: missing recorded head: %w", artifact.ErrMissing)
				}
				headRef = "HEAD"
			}
			bundle, err = a.captureGit(ctx, directory, a.base, headRef)
			if err != nil {
				a.incomplete = true
				if (a.restored || artifact.ValidHash(headRef, 40)) && errors.Is(err, artifact.ErrInvalid) {
					return fmt.Errorf("capture artifact diff %s..%s: %w", a.base, headRef, errors.Join(artifact.ErrMissing, err))
				}
				return err
			}
			if bundle.Capture.Base != a.base || artifact.ValidHash(headRef, 40) && bundle.Capture.Head != headRef {
				a.incomplete = true
				return fmt.Errorf("verify captured artifact diff %s..%s: %w", a.base, headRef, artifact.ErrIntegrity)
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
	var native *api.NativeClient
	if e.claim.source != nil {
		native = e.claim.source.NativeClient()
	}
	if a.diff.State != "complete" {
		if a.diff.ArtifactID == "" {
			if native != nil {
				if err := a.checkPendingUploadsLocked(ctx, native, "diff"); err != nil {
					return err
				}
			}
			r := a.reservation
			r.Kind, r.Key = "diff", e.data.AttemptID+":diff"
			u, err := a.client.Reserve(ctx, r)
			if errors.Is(err, artifact.ErrQuota) {
				logCtx := ctx
				if bestEffortLogs && bestEffortLogFinalizeTimeout > 0 {
					var cancel context.CancelFunc
					logCtx, cancel = context.WithTimeout(ctx, bestEffortLogFinalizeTimeout)
					defer cancel()
				}
				a.releaseActiveLogQuotaSlotLocked(logCtx, native, expected, bestEffortLogs)
				u, err = a.client.Reserve(ctx, r)
			}
			if err != nil {
				return err
			}
			if !artifact.ValidID(u.ArtifactID, "artifact") || !uploadMatchesReservation(u, r) {
				return fmt.Errorf("verify diff artifact reservation: %w", artifact.ErrIntegrity)
			}
			if u.ManifestRevision > 0 {
				if native == nil {
					return fmt.Errorf("reconcile diff artifact %s: unacknowledged revision %d: %w", u.ArtifactID, u.ManifestRevision, artifact.ErrConflict)
				}
				reconciled, err := a.reconcileSealedDiffLocked(ctx, native, u, bundle)
				if err != nil {
					return err
				}
				u = reconciled
			} else if recovered && native != nil {
				refs, err := native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(a.reservation.WorkItemID), a.reservation.AttemptID)
				if err != nil {
					return fmt.Errorf("read artifact receipts: %w", err)
				}
				for _, ref := range refs {
					if ref.Scope != a.reservation.Scope || ref.Kind != "diff" {
						continue
					}
					if ref.ServiceID != a.reservation.ServiceID {
						return fmt.Errorf("reconcile artifact %s: receipt service %s does not match configured service %s: %w", ref.ArtifactID, ref.ServiceID, a.reservation.ServiceID, artifact.ErrConflict)
					}
					if ref.ArtifactID != u.ArtifactID {
						return fmt.Errorf("reconcile diff artifact %s: reservation does not match acknowledged receipt %s: %w", u.ArtifactID, ref.ArtifactID, artifact.ErrConflict)
					}
					if ref.Revision > 0 {
						return fmt.Errorf("reconcile diff artifact %s: acknowledged revision %d missing on artifact service: %w", u.ArtifactID, ref.Revision, artifact.ErrConflict)
					}
				}
			}
			a.diff = u
		}
		if a.diff.State != "complete" && a.diffUncertain {
			if err := a.reconcileUncertainDiffLocked(ctx, e.data.AttemptID, bundle); err != nil {
				return err
			}
		}
		if a.diff.State != "complete" {
			if len(a.diffObjects) == 0 && (recovered || a.diff.RetainedBytes > 0 || a.diffSequence > 0) {
				objects, err := a.client.Objects(ctx, a.diff.ArtifactID)
				if err != nil {
					return err
				}
				totalBytes, err := validateVerifiedObjects(a.diff.ArtifactID, objects)
				if err != nil {
					return err
				}
				if a.diffSequence > 0 && (len(objects) != a.diffSequence || totalBytes != a.diffBytes) {
					return fmt.Errorf("reconcile diff artifact %s: verified objects (%d, %d) != acknowledged (%d, %d): %w", a.diff.ArtifactID, len(objects), totalBytes, a.diffSequence, a.diffBytes, artifact.ErrConflict)
				}
				a.diffObjects = objects
				a.diffSequence = len(objects)
				a.diffBytes = totalBytes
			}
			if len(a.diffObjects) > 0 {
				if err := verifyDiffPrefix(a.diff.ArtifactID, bundle, a.diffObjects); err != nil {
					return err
				}
			}
			for _, part := range bundle.Parts[a.diffSequence:] {
				obj, err := a.client.Append(ctx, a.diff.ArtifactID, part)
				if err != nil {
					a.diffUncertain = true
					return err
				}
				a.diffObjects = append(a.diffObjects, obj)
				a.diffSequence++
				a.diffBytes += int64(len(part.Data))
			}
			prefix := artifact.FinalizePrefix{Objects: a.diffSequence, Bytes: a.diffBytes}
			ref, err := a.client.FinalizeWithPrefix(ctx, a.diff.ArtifactID, "complete", &bundle.Capture, prefix)
			if err != nil {
				a.diffUncertain = true
				return err
			}
			if ref.ArtifactID != a.diff.ArtifactID || ref.State != "complete" || ref.Objects != prefix.Objects || ref.Bytes != prefix.Bytes {
				return fmt.Errorf("finalize diff artifact %s: sealed (%s, %d, %d) != expected (complete, %d, %d): %w", a.diff.ArtifactID, ref.State, ref.Objects, ref.Bytes, prefix.Objects, prefix.Bytes, artifact.ErrConflict)
			}
			a.diff.State = "complete"
			a.diffUncertain = false
		}
	}
	logCtx := ctx
	if bestEffortLogs && bestEffortLogFinalizeTimeout > 0 {
		var cancel context.CancelFunc
		logCtx, cancel = context.WithTimeout(ctx, bestEffortLogFinalizeTimeout)
		defer cancel()
	}
	if bestEffortLogs && recovered && native != nil && a.log.ArtifactID == "" {
		if err := a.reconcileLogOnlyLocked(logCtx, native, a.directory); err != nil {
			slog.Warn("best-effort post-diff log reconciliation skipped", "artifact_id", a.log.ArtifactID, "error", err)
			a.incomplete = true
		}
	}
	if err := a.finalizeLogLocked(logCtx, native, expected, bestEffortLogs); err != nil {
		return err
	}
	a.finished = true
	return nil
}
