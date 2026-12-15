package oauth

import (
	"time"
	"unicode/utf8"
)

const Scope = "detent:mcp"

const ScopeCLI = "detent:cli"

const DeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

const DeviceLifetime = 10 * time.Minute

const DevicePollInterval = 5 * time.Second

type DeviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

const AccessPrefix = "oauth_access_"

const AccessLifetime = time.Hour

const RefreshLifetime = 30 * 24 * time.Hour

type Client struct {
	ID              string   `json:"client_id"`
	Name            string   `json:"client_name"`
	RunnerName      string   `json:"runner_name,omitempty"`
	RedirectURIs    []string `json:"redirect_uris"`
	AuthMethod      string   `json:"token_endpoint_auth_method"`
	Secret          string   `json:"client_secret,omitempty"`
	SecretExpiresAt *int64   `json:"client_secret_expires_at,omitempty"`
	GrantTypes      []string `json:"grant_types"`
	ResponseTypes   []string `json:"response_types"`
}

const (
	RunnerNameEditParameter        = "runner_name_edit"
	RunnerIsolationTierParameter   = "runner_isolation_tier"
	RunnerIsolationNoteParameter   = "runner_isolation_note"
	RunnerIsolationNotePlatform    = "platform"
	RunnerIsolationNoteAntigravity = "antigravity"
	RunnerIsolationNoteOpenCode    = "opencode"
	RunnerIsolationNoteBackend     = "backend"
)

func RunnerClientName(runnerName string) string {
	const prefix = "Detent CLI ("
	const maxNameBytes = 120 - len(prefix) - 1
	if len(runnerName) > maxNameBytes {
		end := maxNameBytes
		for !utf8.RuneStart(runnerName[end]) {
			end--
		}
		runnerName = runnerName[:end]
	}
	return prefix + runnerName + ")"
}

type Registration struct {
	Name         string   `json:"n,omitempty"`
	RunnerName   string   `json:"rn,omitempty"`
	RedirectURIs []string `json:"r"`
	AuthMethod   string   `json:"a"`
	SecretHash   string   `json:"s"`
}

type Grant struct {
	ID             string  `json:"id"`
	ClientID       string  `json:"client_id"`
	ClientName     string  `json:"client_name"`
	OrganizationID string  `json:"organization_id"`
	ConnectedAt    string  `json:"connected_at"`
	LastUsedAt     *string `json:"last_used_at"`
	RevokedAt      *string `json:"revoked_at"`
}

type GrantPage struct {
	Grants     []Grant `json:"grants"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

type TokenResponse struct {
	AccessToken         string   `json:"access_token"`
	TokenType           string   `json:"token_type"`
	ExpiresIn           int      `json:"expires_in"`
	RefreshToken        string   `json:"refresh_token"`
	Scope               string   `json:"scope"`
	OrganizationID      string   `json:"organization_id,omitempty"`
	OrganizationName    string   `json:"organization_name,omitempty"`
	OrganizationURL     string   `json:"organization_url,omitempty"`
	RunnerName          string   `json:"runner_name,omitempty"`
	RunnerScope         string   `json:"runner_scope,omitempty"`
	RunnerProjectIDs    []string `json:"runner_project_ids,omitempty"`
	RunnerIsolationTier string   `json:"runner_isolation_tier,omitempty"`
}
