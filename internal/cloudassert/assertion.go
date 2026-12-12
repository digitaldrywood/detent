package cloudassert

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
)

const (
	Header         = "Detent-Entry-Assertion"
	MaxLifetime    = 30 * time.Second
	MaxBodyBytes   = 2 << 20
	KindBrowser    = "browser"
	KindMachine    = "machine"
	KindService    = "service"
	KindKey        = "key"
	maxReplayCache = 1 << 16
	maxHeaderBytes = 8 << 10
	clockSkew      = 5 * time.Second
)

var ErrInvalid = errors.New("entry assertion is missing, invalid, expired or replayed")

type Claims struct {
	Key                  *apikey.KeyAuthority `json:"key,omitempty"`
	Issuer               string               `json:"iss"`
	Audience             string               `json:"aud"`
	OrganizationSlug     string               `json:"organization_slug,omitempty"`
	Generation           int64                `json:"gen"`
	Kind                 string               `json:"kind"`
	Subject              string               `json:"sub,omitempty"`
	Email                string               `json:"email,omitempty"`
	ProviderOrganization string               `json:"provider_org,omitempty"`
	ProviderSession      string               `json:"provider_session,omitempty"`
	SessionCreatedAt     time.Time            `json:"session_created_at,omitzero"`
	SessionExpiresAt     time.Time            `json:"session_expires_at,omitzero"`
	SupportActor         string               `json:"support_actor,omitempty"`
	SupportReason        string               `json:"support_reason,omitempty"`
	PlatformRole         string               `json:"platform_role,omitempty"`
	Role                 string               `json:"role,omitempty"`
	AccessExpiresAt      time.Time            `json:"access_expires_at,omitzero"`
	Binding              string               `json:"binding,omitempty"`
	CSRF                 string               `json:"csrf,omitempty"`
	Method               string               `json:"method"`
	Path                 string               `json:"path"`
	BodyDigest           string               `json:"body"`
	Preflight            bool                 `json:"preflight,omitempty"`
	IssuedAt             time.Time            `json:"iat"`
	ExpiresAt            time.Time            `json:"exp"`
	ID                   string               `json:"jti"`
}

func BodyDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func NewID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func Sign(key ed25519.PrivateKey, claims Claims) (string, error) {
	if len(key) != ed25519.PrivateKeySize || claims.ID == "" || !claims.ExpiresAt.After(claims.IssuedAt) || claims.ExpiresAt.Sub(claims.IssuedAt) > MaxLifetime {
		return "", ErrInvalid
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signature := ed25519.Sign(key, payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

type Verifier struct {
	PublicKeys []ed25519.PublicKey
	Issuer     string
	Audience   string
	Generation int64
	Now        func() time.Time

	mu   sync.Mutex
	seen map[string]time.Time
}

func (v *Verifier) Verify(value, method, path string, body []byte) (Claims, error) {
	claims, now, err := v.verifyClaims(value, method, path)
	if err != nil {
		return Claims{}, err
	}
	if !VerifyBodyDigest(claims.BodyDigest, body) {
		return Claims{}, ErrInvalid
	}
	if !v.remember(claims.ID, claims.ExpiresAt, now) {
		return Claims{}, ErrInvalid
	}
	return claims, nil
}

func (v *Verifier) VerifyHeader(value, method, path string) (Claims, error) {
	claims, now, err := v.verifyClaims(value, method, path)
	if err != nil {
		return Claims{}, err
	}
	if !v.remember(claims.ID, claims.ExpiresAt, now) {
		return Claims{}, ErrInvalid
	}
	return claims, nil
}

func (v *Verifier) VerifyBody(claims Claims, body []byte) error {
	if v == nil || !claims.ExpiresAt.After(v.now()) || !VerifyBodyDigest(claims.BodyDigest, body) {
		return ErrInvalid
	}
	return nil
}

func (v *Verifier) now() time.Time {
	if v != nil && v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func VerifyBodyDigest(expected string, body []byte) bool {
	return subtle.ConstantTimeCompare([]byte(expected), []byte(BodyDigest(body))) == 1
}

func (v *Verifier) verifyClaims(value, method, path string) (Claims, time.Time, error) {
	if v == nil || len(value) == 0 || len(value) > maxHeaderBytes {
		return Claims{}, time.Time{}, ErrInvalid
	}
	encodedPayload, encodedSignature, ok := strings.Cut(value, ".")
	if !ok {
		return Claims{}, time.Time{}, ErrInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return Claims{}, time.Time{}, ErrInvalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return Claims{}, time.Time{}, ErrInvalid
	}
	verified := false
	for _, key := range v.PublicKeys {
		if len(key) == ed25519.PublicKeySize && ed25519.Verify(key, payload, signature) {
			verified = true
			break
		}
	}
	if !verified {
		return Claims{}, time.Time{}, ErrInvalid
	}
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.DisallowUnknownFields()
	var claims Claims
	if err := decoder.Decode(&claims); err != nil {
		return Claims{}, time.Time{}, ErrInvalid
	}
	now := v.now()
	if claims.Issuer != v.Issuer || claims.Audience != v.Audience || claims.Generation != v.Generation || claims.Method != method || claims.Path != path || claims.ID == "" || len(claims.ID) > 64 {
		return Claims{}, time.Time{}, ErrInvalid
	}
	if !claims.ExpiresAt.After(claims.IssuedAt) || claims.ExpiresAt.Sub(claims.IssuedAt) > MaxLifetime || claims.IssuedAt.After(now.Add(clockSkew)) || !claims.ExpiresAt.After(now) {
		return Claims{}, time.Time{}, ErrInvalid
	}
	if !validKind(claims) {
		return Claims{}, time.Time{}, ErrInvalid
	}
	return claims, now, nil
}

func validKind(claims Claims) bool {
	if claims.Preflight && claims.Kind != KindMachine {
		return false
	}
	if claims.Key != nil {
		return claims.Kind == KindKey && claims.Key.Valid() && claims.Subject != "" && claims.ProviderOrganization != "" && validRole(claims.Role) && claims.SupportActor == "" && claims.PlatformRole == "" && claims.Binding == "" && claims.CSRF == "" && claims.ProviderSession == "" && claims.SupportReason == "" && claims.SessionCreatedAt.IsZero() && claims.SessionExpiresAt.IsZero() && claims.AccessExpiresAt.IsZero()
	}
	browser := claims.PlatformRole != "" || claims.Subject != "" || claims.Email != "" || claims.ProviderOrganization != "" || claims.ProviderSession != "" || claims.Binding != "" || claims.CSRF != "" || claims.SupportActor != "" || claims.SupportReason != "" || !claims.SessionCreatedAt.IsZero() || !claims.SessionExpiresAt.IsZero() || claims.Role != "" || !claims.AccessExpiresAt.IsZero()
	if !ValidPlatformRole(claims.PlatformRole) || claims.PlatformRole != "" && (claims.Kind != KindBrowser || claims.SupportActor != "") {
		return false
	}
	switch claims.Kind {
	case KindBrowser:
		return claims.Subject != "" && claims.Email != "" && claims.ProviderOrganization != "" && claims.ProviderSession != "" && len(claims.Binding) == 64 && len(claims.CSRF) == 64 && !claims.SessionCreatedAt.IsZero() && claims.SessionExpiresAt.After(claims.SessionCreatedAt) && validRole(claims.Role) && !claims.AccessExpiresAt.IsZero()
	case KindMachine:
		return !browser
	case KindService:
		return !browser || claims.Subject != "" && claims.Email != "" && claims.ProviderOrganization == "" && claims.Binding == "" && claims.CSRF == "" && claims.SupportActor == ""
	default:
		return false
	}
}

func validRole(role string) bool {
	switch role {
	case "owner", "admin", "member", "reporter", "viewer":
		return true
	default:
		return false
	}
}

func (v *Verifier) remember(id string, expires, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = make(map[string]time.Time)
	}
	if _, ok := v.seen[id]; ok {
		return false
	}
	if len(v.seen) >= maxReplayCache {
		for key, expiry := range v.seen {
			if !expiry.After(now) {
				delete(v.seen, key)
			}
		}
		if len(v.seen) >= maxReplayCache {
			return false
		}
	}
	v.seen[id] = expires.Add(clockSkew)
	return true
}

func ParsePrivateKey(value string) (ed25519.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("entry assertion key must be a base64 Ed25519 seed")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func ParsePublicKey(value string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("entry assertion public key must be a base64 Ed25519 public key")
	}
	return ed25519.PublicKey(key), nil
}

func EncodePublicKey(key ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key)
}

func CSRFToken(sessionHash, organization string) string {
	sum := sha256.Sum256([]byte("detent-shared-csrf:" + sessionHash + ":" + organization))
	return hex.EncodeToString(sum[:])
}

func AuthorizationBinding(sessionHash, organization, providerSession string) string {
	sum := sha256.Sum256([]byte("detent-shared-authorization:" + sessionHash + ":" + organization + ":" + providerSession))
	return hex.EncodeToString(sum[:])
}

func CanonicalPath(u *url.URL) bool {
	if u == nil || u.RawPath != "" || u.Opaque != "" || !strings.HasPrefix(u.Path, "/") || strings.ContainsAny(u.Path, "\\\x00%") || strings.Contains(u.Path, "//") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	for _, segment := range parts {
		if segment == "." || segment == ".." {
			return false
		}
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	workBoard := len(parts) == 5 && parts[0] == "api" && parts[1] == "v2" && parts[2] == "organizations" && parts[4] == "work-board"
	for key, values := range query {
		if len(values) <= 1 || repeatableQueryKeys[key] || workBoard && (key == "project" || key == "item") {
			continue
		}
		if (key == "phase" || key == "input_digest") && nativeWorkItemPhasesRoute(parts) {
			continue
		}
		return false
	}
	return true
}

func nativeWorkItemPhasesRoute(parts []string) bool {
	if len(parts) == 11 && parts[0] == "organizations" && parts[1] == parts[5] {
		parts = parts[2:]
	}
	return len(parts) == 9 && parts[0] == "api" && parts[1] == "v2" && parts[2] == "organizations" &&
		parts[4] == "projects" && parts[6] == "work-items" && parts[8] == "phases"
}

var repeatableQueryKeys = map[string]bool{"state": true, "label": true, "assignee": true, "priority": true}

func PublicKeyOf(key ed25519.PrivateKey) string {
	if len(key) != ed25519.PrivateKeySize {
		return ""
	}
	return EncodePublicKey(ed25519.PublicKey(key[ed25519.SeedSize:]))
}

func ValidPlatformRole(role string) bool {
	switch role {
	case "", "admin", "support", "billing", "viewer":
		return true
	default:
		return false
	}
}
