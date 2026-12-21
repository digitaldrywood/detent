package changesource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubReader struct {
	detail    tracker.ChangeDetail
	detailErr error
	bundle    []byte
	bundleErr error
}

func (s stubReader) CurrentChange(context.Context, tracker.NativeWorkItemID) (tracker.ChangeDetail, error) {
	return s.detail, s.detailErr
}

func (s stubReader) ChangeSource(context.Context, tracker.NativeWorkItemID, string, string) ([]byte, error) {
	return s.bundle, s.bundleErr
}

type stubAuthority struct {
	recovery       tracker.NativeRecovery
	selected       string
	selectedChange string
	canAdvance     bool
	recapture      tracker.ChangeSourceCapture
	recaptureErr   error
	validateErr    error
	accepted       tracker.NativeChangeReference
}

func (s *stubAuthority) Recovery() tracker.NativeRecovery { return s.recovery }
func (s *stubAuthority) Selection(tracker.ChangeDetail, tracker.NativeRecovery) (string, string, bool) {
	return s.selected, s.selectedChange, s.canAdvance
}
func (s *stubAuthority) Recapture(context.Context, tracker.ChangeVersion) (tracker.ChangeSourceCapture, error) {
	return s.recapture, s.recaptureErr
}
func (s *stubAuthority) Validate(context.Context) error           { return s.validateErr }
func (s *stubAuthority) Accept(ref tracker.NativeChangeReference) { s.accepted = ref }

func validBundleMeta(base, head string, bundle []byte) *tracker.ChangeSource {
	sum := sha256.Sum256(bundle)
	return &tracker.ChangeSource{
		Format:       "git-bundle",
		BaseSHA:      base,
		HeadSHA:      head,
		Bytes:        int64(len(bundle)),
		BundleSHA256: hex.EncodeToString(sum[:]),
		DiffSHA256:   strings.Repeat("d", 64),
	}
}

func TestRecover(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	bundle := []byte("# v2 git bundle\n-" + baseSHA + " base\n" + headSHA + " refs/heads/work\n\nPACK")
	meta := validBundleMeta(baseSHA, headSHA, bundle)

	t.Run("loads current version bundle and accepts reference", func(t *testing.T) {
		t.Parallel()
		auth := &stubAuthority{recovery: tracker.NativeRecovery{SourceVersionID: "ver_1"}}
		detail := tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg_1", CurrentVersion: "ver_1"},
			Versions: []tracker.ChangeVersion{
				{
					ID:     "ver_1",
					Number: 1,
					ChangeVersionInput: tracker.ChangeVersionInput{
						Repository: "owner/repo",
						BaseSHA:    baseSHA,
						HeadSHA:    headSHA,
						Source:     meta,
					},
				},
			},
		}
		got, err := Recover(t.Context(), stubReader{detail: detail, bundle: bundle}, "item_1", auth, nil)
		if err != nil {
			t.Fatalf("Recover() error = %v", err)
		}
		if !got.Transferred || string(got.Bundle) != string(bundle) || auth.accepted.VersionID != "ver_1" {
			t.Fatalf("Recover() = %+v, accepted=%+v", got, auth.accepted)
		}
	})

	t.Run("recaptures on permanent 410 change_source_unavailable", func(t *testing.T) {
		t.Parallel()
		recaptured := []byte("# v2 git bundle\n-" + baseSHA + " base\n" + headSHA + " refs/heads/recaptured\n\nPACK")
		recMeta := validBundleMeta(baseSHA, headSHA, recaptured)
		auth := &stubAuthority{recapture: tracker.ChangeSourceCapture{Bundle: recaptured, Source: *recMeta}}
		detail := tracker.ChangeDetail{
			Change: tracker.ChangeRequest{ID: "chg_1", CurrentVersion: "ver_1"},
			Versions: []tracker.ChangeVersion{
				{
					ID:     "ver_1",
					Number: 1,
					ChangeVersionInput: tracker.ChangeVersionInput{
						BaseSHA: baseSHA,
						HeadSHA: headSHA,
						Source:  meta,
					},
				},
			},
		}
		got, err := Recover(t.Context(), stubReader{
			detail:    detail,
			bundleErr: &api.APIError{Status: http.StatusGone, Code: "change_source_unavailable"},
		}, "item_1", auth, nil)
		if err != nil {
			t.Fatalf("Recover() error = %v", err)
		}
		if string(got.Bundle) != string(recaptured) {
			t.Fatalf("bundle = %q", got.Bundle)
		}
	})

	t.Run("rejects superseded version when cannot advance", func(t *testing.T) {
		t.Parallel()
		auth := &stubAuthority{selected: "ver_old", selectedChange: "chg_1", canAdvance: false}
		detail := tracker.ChangeDetail{Change: tracker.ChangeRequest{ID: "chg_1", CurrentVersion: "ver_new"}}
		_, err := Recover(t.Context(), stubReader{detail: detail}, "item_1", auth, nil)
		if !errors.Is(err, runner.ErrChangeSourceVersionSuperseded) {
			t.Fatalf("Recover() error = %v, want ErrChangeSourceVersionSuperseded", err)
		}
	})
}

func TestRetain(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	bundle := []byte("# v2 git bundle\n-" + baseSHA + " base\n" + headSHA + " refs/heads/work\n\nPACK")
	meta := validBundleMeta(baseSHA, headSHA, bundle)
	diff := tracker.AttemptDiffRequest{BaseSHA: baseSHA, HeadSHA: headSHA}

	got, err := Retain(t.Context(), false, nil, diff, nil)
	if err != nil || got.Capture != nil {
		t.Fatalf("Retain(required=false) = (%+v, %v)", got, err)
	}
	if _, err := Retain(t.Context(), true, nil, diff, nil); err == nil {
		t.Fatal("expected error when captureSource is nil")
	}
	got, err = Retain(t.Context(), true, nil, diff, func(context.Context, string, string) (tracker.ChangeSourceCapture, error) {
		return tracker.ChangeSourceCapture{Bundle: bundle, Source: *meta}, nil
	})
	if err != nil || got.Capture == nil || string(got.Capture.Bundle) != string(bundle) {
		t.Fatalf("Retain(capture) = (%+v, %v)", got, err)
	}
}
