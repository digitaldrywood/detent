package workpage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const WaitCursorTTL = time.Hour

type RunnerWaitState struct {
	ConnectionStatus   string `json:"c"`
	RoutingState       string `json:"r"`
	OccupiedSlots      int    `json:"o"`
	ConfiguredSlots    int    `json:"f"`
	VerifiedReleaseKey string `json:"v,omitempty"`
	NextWindowAt       int64  `json:"na,omitempty"`
}

func RunnerReleaseDigest(version string) string {
	if version == "" {
		return ""
	}
	if len(version) <= 16 {
		return version
	}
	sum := sha256.Sum256([]byte(version))
	return "h:" + hex.EncodeToString(sum[:7])
}

type WaitCursor struct {
	Version      int               `json:"v"`
	Kind         string            `json:"k"`
	Scope        string            `json:"scope"`
	Sequence     int64             `json:"sequence"`
	GrantVersion string            `json:"grant_version"`
	Expires      int64             `json:"expires"`
	Runners      []RunnerWaitState `json:"runners,omitempty"`
}

func waitCursorScope(caller Caller, project tracker.ProjectID, workItemIDs []string) string {
	return waitScopeHash("work_items_wait_v1", caller, string(project), workItemIDs)
}

func runnerWaitCursorScope(caller Caller, runnerIDs []string) string {
	return waitScopeHash("runners_wait_v1", caller, "", runnerIDs)
}

func waitScopeHash(domain string, caller Caller, project string, ids []string) string {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	h := sha256.New()
	writePart := func(value string) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = h.Write(length[:])
		_, _ = h.Write([]byte(value))
	}
	writePart(domain)
	writePart(string(caller.Organization))
	writePart(project)
	writePart(caller.CredentialID)
	writePart(caller.PrincipalID)
	if caller.Hosted {
		writePart("hosted")
		writePart(caller.SessionID)
	} else {
		writePart("api")
	}
	for _, id := range sorted {
		writePart(id)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func EncodeWaitCursor(cursor WaitCursor, key []byte) (string, error) {
	payload, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func verifySignedWaitCursor(value string, key []byte) (WaitCursor, error) {
	parts := strings.Split(value, ".")
	if len(parts) != 2 || len(value) > 4096 {
		return WaitCursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return WaitCursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return WaitCursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return WaitCursor{}, hubapi.PublicInvalid("Cursor signature is invalid")
	}
	var cursor WaitCursor
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return WaitCursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	return cursor, nil
}

func (s *Service) NewWaitCursor(caller Caller, project tracker.ProjectID, workItemIDs []string, sequence int64, grantVersion string) WaitCursor {
	return WaitCursor{
		Version:      1,
		Kind:         "work_items",
		Scope:        waitCursorScope(caller, project, workItemIDs),
		Sequence:     sequence,
		GrantVersion: grantVersion,
		Expires:      s.deps.Now().Add(WaitCursorTTL).Unix(),
	}
}

func (s *Service) ReadWaitCursor(ctx context.Context, caller Caller, project tracker.ProjectID, workItemIDs []string, encoded string) (WaitCursor, bool, []byte, error) {
	key, err := s.ReadKey(ctx, caller.Organization)
	if err != nil {
		return WaitCursor{}, false, nil, err
	}
	if encoded == "" {
		return WaitCursor{}, false, key, nil
	}
	decoded, err := verifySignedWaitCursor(encoded, key)
	if err != nil {
		return WaitCursor{}, false, nil, err
	}
	expectedScope := waitCursorScope(caller, project, workItemIDs)
	if decoded.Version != 1 || decoded.Kind != "work_items" || decoded.Scope != expectedScope || decoded.Sequence < 0 {
		return WaitCursor{}, false, nil, hubapi.PublicInvalid("Cursor scope changed; restart the wait")
	}
	expired := decoded.Expires <= s.deps.Now().Unix()
	return decoded, expired, key, nil
}

func (s *Service) NewRunnerWaitCursor(caller Caller, runnerIDs []string, sequence int64, grantVersion string, states []RunnerWaitState) WaitCursor {
	return WaitCursor{
		Version:      1,
		Kind:         "runners",
		Scope:        runnerWaitCursorScope(caller, runnerIDs),
		Sequence:     sequence,
		GrantVersion: grantVersion,
		Expires:      s.deps.Now().Add(WaitCursorTTL).Unix(),
		Runners:      slices.Clone(states),
	}
}

func (s *Service) ReadRunnerWaitCursor(ctx context.Context, caller Caller, runnerIDs []string, encoded string) (WaitCursor, bool, []byte, error) {
	key, err := s.ReadKey(ctx, caller.Organization)
	if err != nil {
		return WaitCursor{}, false, nil, err
	}
	if encoded == "" {
		return WaitCursor{}, false, key, nil
	}
	decoded, err := verifySignedWaitCursor(encoded, key)
	if err != nil {
		return WaitCursor{}, false, nil, err
	}
	expectedScope := runnerWaitCursorScope(caller, runnerIDs)
	if decoded.Version != 1 || decoded.Kind != "runners" || decoded.Scope != expectedScope || decoded.Sequence < 0 || len(decoded.Runners) != len(runnerIDs) {
		return WaitCursor{}, false, nil, hubapi.PublicInvalid("Cursor scope changed; restart the wait")
	}
	expired := decoded.Expires <= s.deps.Now().Unix()
	return decoded, expired, key, nil
}
