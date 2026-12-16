package workpage

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Deps struct {
	Repository tenantstore.Repository
	Keys       *hubsecrets.Keyring
	Now        func() time.Time
}
type Service struct{ deps Deps }

func New(deps Deps) *Service { return &Service{deps: deps} }

type Caller struct {
	Organization tracker.OrganizationID
	CredentialID string
	HostedRole   string
	PrincipalID  string
	Hosted       bool
	SessionID    string
}
type Cursor struct {
	Version      int                   `json:"v"`
	Scope        string                `json:"scope"`
	After        string                `json:"after"`
	Expires      int64                 `json:"expires"`
	WorkItemID   string                `json:"work_item_id,omitempty"`
	Issues       *IssuePosition        `json:"issues,omitempty"`
	SealedIssues string                `json:"sealed_issues,omitempty"`
	SealIssues   bool                  `json:"-"`
	Scan         *corestore.ScanCursor `json:"scan,omitempty"`
	Compaction   int64                 `json:"compaction,omitempty"`
}

type IssuePosition struct {
	Snapshot               string  `json:"snapshot"`
	Sequence               *int64  `json:"sequence,omitempty"`
	Score                  float64 `json:"score,omitempty"`
	Lane                   int     `json:"lane"`
	State                  string  `json:"state"`
	Priority               int     `json:"priority"`
	ActivityMissing        int     `json:"activity_missing"`
	Activity               string  `json:"activity"`
	Identifier             string  `json:"identifier"`
	SearchExact            bool    `json:"search_exact,omitempty"`
	SearchNumber           int64   `json:"search_number,omitempty"`
	SearchWindow           int64   `json:"search_window,omitempty"`
	SearchFingerprintAfter string  `json:"search_fingerprint_after,omitempty"`
}

func parsePageLimit(params url.Values, maximum, defaultLimit int) (int, error) {
	limit := defaultLimit
	var err error
	if value := strings.TrimSpace(params.Get("limit")); value != "" {
		limit, err = strconv.Atoi(value)
	}
	if err != nil || limit < 1 || limit > maximum {
		return 0, hubapi.PublicInvalid("Page limit is invalid")
	}
	return limit, nil
}

func cursorScopeFingerprint(scope Caller, path string, params url.Values) string {
	cloned := url.Values{}
	for k, v := range params {
		cloned[k] = v
	}
	cloned.Del("cursor")
	cloned.Del("limit")
	cloned.Del("archive_url")

	fingerprint := scope.CredentialID + " " + path + "?" + cloned.Encode()
	if scope.HostedRole != "" {
		fingerprint += " " + scope.HostedRole + " " + scope.PrincipalID
	}
	if scope.Hosted {
		fingerprint += " " + scope.SessionID
	}
	return fingerprint
}

func verifySignedCursor(value string, key []byte) (Cursor, error) {
	parts := strings.Split(value, ".")
	if len(parts) != 2 || len(value) > 4096 {
		return Cursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Cursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Cursor{}, hubapi.PublicInvalid("Cursor is invalid")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return Cursor{}, hubapi.PublicInvalid("Cursor signature is invalid")
	}
	var cursor Cursor
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return Cursor{}, hubapi.PublicInvalid("Cursor scope changed or expired; restart the query")
	}
	if cursor.SealedIssues != "" {
		if cursor.Issues != nil {
			return Cursor{}, hubapi.PublicInvalid("Cursor is invalid")
		}
		opened, err := openIssuePosition(cursor.SealedIssues, cursor.Scope, key)
		if err != nil {
			return Cursor{}, hubapi.PublicInvalid("Cursor is invalid")
		}
		cursor.Issues = opened
		cursor.SealedIssues = ""
		cursor.SealIssues = true
	}
	return cursor, nil
}

func (s *Service) ReadLimit(ctx context.Context, scope Caller, path string, params url.Values, maximum, defaultLimit int) (int, Cursor, []byte, error) {
	limit, err := parsePageLimit(params, maximum, defaultLimit)
	if err != nil {
		return 0, Cursor{}, nil, err
	}
	requestedCursor := params.Get("cursor")
	fingerprint := cursorScopeFingerprint(scope, path, params)
	cursor := Cursor{Version: 2, Scope: fingerprint, Expires: s.deps.Now().Add(time.Hour).Unix(), SealIssues: scope.HostedRole == "reporter"}
	key, err := s.ReadKey(ctx, scope.Organization)
	if err != nil {
		return 0, cursor, nil, err
	}
	if requestedCursor == "" {
		return limit, cursor, key, nil
	}
	decoded, err := verifySignedCursor(requestedCursor, key)
	if err != nil {
		return 0, cursor, nil, err
	}
	if decoded.Version != 2 || decoded.Scope != fingerprint || decoded.Expires <= s.deps.Now().Unix() {
		return 0, cursor, nil, hubapi.PublicInvalid("Cursor scope changed or expired; restart the query")
	}
	decoded.SealIssues = decoded.SealIssues || scope.HostedRole == "reporter"
	return limit, decoded, key, nil
}

func (s *Service) ReadCommentCursor(ctx context.Context, scope Caller, project tracker.ProjectID, params url.Values, maximum, defaultLimit int) (Cursor, string, error) {
	if _, err := parsePageLimit(params, maximum, defaultLimit); err != nil {
		return Cursor{}, "", err
	}
	requestedCursor := params.Get("cursor")
	if requestedCursor == "" {
		return Cursor{}, "", hubapi.PublicInvalid("Cursor is invalid")
	}
	key, err := s.ReadKey(ctx, scope.Organization)
	if err != nil {
		return Cursor{}, "", err
	}
	decoded, err := verifySignedCursor(requestedCursor, key)
	if err != nil {
		return Cursor{}, "", err
	}
	if decoded.Version != 2 || decoded.WorkItemID == "" || decoded.Expires <= s.deps.Now().Unix() {
		return Cursor{}, "", hubapi.PublicInvalid("Cursor scope changed or expired; restart the query")
	}
	commentPath := "/api/v2/organizations/" + url.PathEscape(string(scope.Organization)) + "/projects/" + url.PathEscape(string(project)) + "/work-items/" + url.PathEscape(decoded.WorkItemID) + "/comments"
	for _, direction := range []string{"", "oldest", "newest"} {
		scopeParams := url.Values{}
		if direction != "" {
			scopeParams.Set("direction", direction)
		}
		if decoded.Scope == cursorScopeFingerprint(scope, commentPath, scopeParams) {
			return decoded, direction, nil
		}
	}
	return Cursor{}, "", hubapi.PublicInvalid("Cursor scope changed or expired; restart the query")
}

func (s *Service) ReadKey(ctx context.Context, organization tracker.OrganizationID) ([]byte, error) {
	if s.deps.Repository == nil {
		return nil, hubapi.RunEventStorageUnavailable()
	}
	var secret accessstore.Secret
	err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		secret, err = r.AccessSecret(ctx, "", accessstore.NativeCursorKeyKind)
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) {
		repository, ok := s.deps.Repository.(accessstore.OrganizationSecretRepository)
		if !ok {
			return nil, hubapi.RunEventStorageUnavailable()
		}
		candidate, audit, createErr := NewSecret(s.deps.Keys, s.deps.Now, organization)
		if createErr != nil {
			return nil, createErr
		}
		secret, err = repository.EnsureOrganizationSecret(ctx, candidate, audit)
	}
	if err != nil {
		return nil, err
	}
	key, err := accessstore.OpenSecret(s.deps.Keys, secret)
	if err != nil {
		return nil, err
	}
	if len(key) != sha256.Size {
		return nil, errors.New("native cursor key has invalid length")
	}
	return key, nil
}

func NewSecret(keys *hubsecrets.Keyring, nowFunc func() time.Time, organization tracker.OrganizationID) (accessstore.Secret, accessstore.SecretAudit, error) {
	key := make([]byte, sha256.Size)
	defer clear(key)
	if _, err := rand.Read(key); err != nil {
		return accessstore.Secret{}, accessstore.SecretAudit{}, fmt.Errorf("generate native cursor key: %w", err)
	}
	envelope, err := keys.Seal(key, accessstore.SecretAAD(organization, "", accessstore.NativeCursorKeyKind))
	if err != nil {
		return accessstore.Secret{}, accessstore.SecretAudit{}, fmt.Errorf("seal native cursor key: %w", err)
	}
	now := nowFunc().UTC()
	return accessstore.Secret{OrganizationID: organization, Kind: accessstore.NativeCursorKeyKind, Envelope: envelope, UpdatedAt: now},
		accessstore.SecretAudit{OrganizationID: organization, Kind: accessstore.NativeCursorKeyKind, Actor: "system:native-cursor-key", Event: "create", KeyVersion: envelope.Version, RecordedAt: now}, nil
}

func deriveIssueSealKey(key []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("detent-workpage-issue-seal-v1"))
	return mac.Sum(nil)
}

func sealIssuePosition(position *IssuePosition, scope string, key []byte) (string, error) {
	raw, err := json.Marshal(position)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	encKey := deriveIssueSealKey(key)
	defer clear(encKey)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, raw, []byte(scope))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openIssuePosition(encoded, scope string, key []byte) (*IssuePosition, error) {
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	encKey := deriveIssueSealKey(key)
	defer clear(encKey)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	if len(sealed) < nonceSize {
		return nil, errors.New("sealed cursor is truncated")
	}
	raw, err := gcm.Open(nil, sealed[:nonceSize], sealed[nonceSize:], []byte(scope))
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var position IssuePosition
	if err := json.Unmarshal(raw, &position); err != nil {
		return nil, err
	}
	return &position, nil
}

func Encode(cursor Cursor, key []byte) (string, error) {
	if cursor.SealIssues && cursor.Issues != nil {
		sealed, err := sealIssuePosition(cursor.Issues, cursor.Scope, key)
		if err != nil {
			return "", err
		}
		cursor.SealedIssues = sealed
		cursor.Issues = nil
	}
	payload, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}
