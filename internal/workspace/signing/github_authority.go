package signing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const (
	DefaultGitHubHost        = "github.com"
	DefaultGitHubHTTPTimeout = 30 * time.Second
	SetupSigningCommand      = "detent hub runner setup-signing"
	GitHubSigningAuthCommand = "gh auth refresh --hostname github.com --scopes read:ssh_signing_key,write:ssh_signing_key"
)

var (
	ErrInsufficientSigningPermissions  = errors.New("GitHub authority lacks user signing-key permissions")
	ErrSigningKeyAuthorityUnavailable  = errors.New("GitHub signing-key authority is unavailable")
	ErrSigningKeyWriteUncertain        = errors.New("GitHub signing-key write outcome is uncertain")
	ErrSigningKeyAccountMismatch       = errors.New("GitHub signing-key account does not match owned account")
	ErrSigningKeyNotFound              = errors.New("GitHub signing key not found")
	ErrSigningKeyAlreadyRegistered     = errors.New("GitHub signing key already registered")
	ErrSigningKeyNotOwned              = errors.New("GitHub signing key is already registered without prior Detent ownership")
	ErrManagedSigningRollbackUncertain = errors.New("managed signing key rollback outcome is uncertain")
)

type InsufficientPermissionsError struct {
	Host    string
	Command string
	Cause   error
}

func (e *InsufficientPermissionsError) Error() string {
	cmd := e.Command
	if cmd == "" {
		cmd = SetupSigningCommand
	}
	return fmt.Sprintf("%s; run %s", ErrInsufficientSigningPermissions.Error(), cmd)
}

func (e *InsufficientPermissionsError) Unwrap() error {
	if e.Cause != nil {
		return errors.Join(ErrInsufficientSigningPermissions, e.Cause)
	}
	return ErrInsufficientSigningPermissions
}

type GitHubUser struct {
	ID    int64
	Login string
	Name  string
	Email string
}

type GitHubSigningKey struct {
	ID    int64  `json:"id"`
	Key   string `json:"key"`
	Title string `json:"title"`
}

type SigningKeyAuthority interface {
	Host() string
	AuthenticatedUser(ctx context.Context) (GitHubUser, error)
	ListSigningKeys(ctx context.Context) ([]GitHubSigningKey, error)
	CreateSigningKey(ctx context.Context, title, publicKey string) (GitHubSigningKey, error)
	DeleteSigningKey(ctx context.Context, keyID int64) error
}

type GitHubAuthorityOptions struct {
	Host       string
	BaseURL    string
	Token      func(context.Context) (string, error)
	HTTPClient *http.Client
}

type GitHubAuthority struct {
	host       string
	hostErr    error
	baseURL    string
	token      func(context.Context) (string, error)
	client     *http.Client
	boundToken string
}

func NewGitHubAuthority(opts GitHubAuthorityOptions) *GitHubAuthority {
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = DefaultGitHubHost
	}
	hostErr := runnerauth.ValidateGitHubHost(host)
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" && hostErr == nil {
		if strings.EqualFold(host, DefaultGitHubHost) {
			baseURL = "https://api.github.com"
		} else {
			baseURL = "https://" + host + "/api/v3"
		}
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: DefaultGitHubHTTPTimeout}
	}
	return &GitHubAuthority{
		host:    host,
		hostErr: hostErr,
		baseURL: baseURL,
		token:   opts.Token,
		client:  client,
	}
}

func (a *GitHubAuthority) Host() string {
	return a.host
}

func (a *GitHubAuthority) setupCommand() string {
	if a.hostErr == nil && a.host != "" && !strings.EqualFold(a.host, DefaultGitHubHost) {
		return SetupSigningCommand + " --hostname " + a.host
	}
	return SetupSigningCommand
}

func (a *GitHubAuthority) BindCredential(ctx context.Context) (SigningKeyAuthority, error) {
	tok, err := a.resolveToken(ctx)
	if err != nil {
		return nil, err
	}
	return &GitHubAuthority{
		host:       a.host,
		hostErr:    a.hostErr,
		baseURL:    a.baseURL,
		client:     a.client,
		boundToken: tok,
	}, nil
}

type signingKeyAuthorityBinder interface {
	BindCredential(context.Context) (SigningKeyAuthority, error)
}

func bindSigningKeyAuthority(ctx context.Context, authority SigningKeyAuthority) (SigningKeyAuthority, error) {
	if authority == nil {
		return nil, ErrSigningKeyAuthorityUnavailable
	}
	if binder, ok := authority.(signingKeyAuthorityBinder); ok {
		return binder.BindCredential(ctx)
	}
	return authority, nil
}

func (a *GitHubAuthority) resolveToken(ctx context.Context) (string, error) {
	if a == nil {
		return "", ErrSigningKeyAuthorityUnavailable
	}
	if a.hostErr != nil {
		return "", a.hostErr
	}
	if a.boundToken != "" {
		return a.boundToken, nil
	}
	if a.token == nil {
		return "", ErrSigningKeyAuthorityUnavailable
	}
	tok, err := a.token(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve GitHub signing authority token: %w", errors.Join(ErrSigningKeyAuthorityUnavailable, err))
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", ErrSigningKeyAuthorityUnavailable
	}
	if strings.HasPrefix(tok, "ghs_") || strings.HasPrefix(tok, "v1.") {
		return "", &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
	}
	return tok, nil
}

type githubResponse struct {
	statusCode int
	header     http.Header
	body       []byte
}

func (a *GitHubAuthority) do(ctx context.Context, method, path string, payload any) (githubResponse, error) {
	tok, err := a.resolveToken(ctx)
	if err != nil {
		return githubResponse{}, err
	}
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return githubResponse{}, fmt.Errorf("encode GitHub request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, body)
	if err != nil {
		return githubResponse{}, fmt.Errorf("build GitHub request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	req.Header.Del("Authorization")
	if err != nil {
		return githubResponse{}, fmt.Errorf("execute GitHub request: %w", err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	result := githubResponse{
		statusCode: resp.StatusCode,
		header:     resp.Header.Clone(),
		body:       data,
	}
	if readErr != nil {
		return result, fmt.Errorf("read GitHub response: %w", readErr)
	}
	return result, nil
}

func oauthScopes(header string) []string {
	var scopes []string
	for part := range strings.SplitSeq(header, ",") {
		trimmed := strings.ToLower(strings.TrimSpace(part))
		if trimmed != "" {
			scopes = append(scopes, trimmed)
		}
	}
	return scopes
}

func hasScope(scopes []string, candidates ...string) bool {
	for _, s := range scopes {
		for _, want := range candidates {
			if s == want {
				return true
			}
		}
	}
	return false
}

func (a *GitHubAuthority) checkOAuthScopes(header http.Header, requireWrite bool) error {
	raw := strings.TrimSpace(header.Get("X-OAuth-Scopes"))
	if raw == "" {
		return nil
	}
	scopes := oauthScopes(raw)
	if requireWrite {
		if !hasScope(scopes, "write:ssh_signing_key", "admin:ssh_signing_key") {
			return &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
		}
		return nil
	}
	if !hasScope(scopes, "read:ssh_signing_key", "write:ssh_signing_key", "admin:ssh_signing_key") {
		return &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
	}
	return nil
}

func (a *GitHubAuthority) AuthenticatedUser(ctx context.Context) (GitHubUser, error) {
	resp, err := a.do(ctx, http.MethodGet, "/user", nil)
	if err != nil {
		if errors.Is(err, ErrInsufficientSigningPermissions) || errors.Is(err, ErrSigningKeyAuthorityUnavailable) {
			return GitHubUser{}, err
		}
		return GitHubUser{}, fmt.Errorf("query GitHub user: %w", errors.Join(ErrSigningKeyAuthorityUnavailable, err))
	}
	switch resp.statusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return GitHubUser{}, fmt.Errorf("GitHub user authentication rejected: %w", ErrSigningKeyAuthorityUnavailable)
	case http.StatusForbidden:
		return GitHubUser{}, &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
	default:
		return GitHubUser{}, fmt.Errorf("GitHub user request returned status %d: %w", resp.statusCode, ErrSigningKeyAuthorityUnavailable)
	}
	if err := a.checkOAuthScopes(resp.header, true); err != nil {
		return GitHubUser{}, err
	}
	var payload struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := json.Unmarshal(resp.body, &payload); err != nil {
		return GitHubUser{}, fmt.Errorf("decode GitHub user: %w", ErrSigningKeyAuthorityUnavailable)
	}
	login := strings.TrimSpace(payload.Login)
	if login == "" {
		return GitHubUser{}, fmt.Errorf("GitHub user login missing: %w", ErrSigningKeyAuthorityUnavailable)
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		name = login
	}
	email := strings.TrimSpace(payload.Email)
	if email == "" {
		email = a.resolvePrimaryEmail(ctx, payload.ID, login)
	}
	return GitHubUser{ID: payload.ID, Login: login, Name: name, Email: email}, nil
}

func (a *GitHubAuthority) resolvePrimaryEmail(ctx context.Context, id int64, login string) string {
	resp, err := a.do(ctx, http.MethodGet, "/user/emails", nil)
	if err == nil && resp.statusCode == http.StatusOK {
		var emails []struct {
			Email    string `json:"email"`
			Primary  bool   `json:"primary"`
			Verified bool   `json:"verified"`
		}
		if json.Unmarshal(resp.body, &emails) == nil {
			for _, candidate := range emails {
				if candidate.Primary && candidate.Verified && strings.TrimSpace(candidate.Email) != "" {
					return strings.TrimSpace(candidate.Email)
				}
			}
			for _, candidate := range emails {
				if candidate.Verified && strings.TrimSpace(candidate.Email) != "" {
					return strings.TrimSpace(candidate.Email)
				}
			}
		}
	}
	if id > 0 {
		return fmt.Sprintf("%d+%s@users.noreply.%s", id, login, a.host)
	}
	return fmt.Sprintf("%s@users.noreply.%s", login, a.host)
}

const (
	signingKeysPerPage = 100
	maxSigningKeyPages = 100
)

func (a *GitHubAuthority) ListSigningKeys(ctx context.Context) ([]GitHubSigningKey, error) {
	path := fmt.Sprintf("/user/ssh_signing_keys?per_page=%d&page=1", signingKeysPerPage)
	var allKeys []GitHubSigningKey
	for page := 1; page <= maxSigningKeyPages; page++ {
		resp, err := a.do(ctx, http.MethodGet, path, nil)
		if err != nil {
			if errors.Is(err, ErrInsufficientSigningPermissions) || errors.Is(err, ErrSigningKeyAuthorityUnavailable) {
				return nil, err
			}
			return nil, fmt.Errorf("list GitHub signing keys: %w", errors.Join(ErrSigningKeyAuthorityUnavailable, err))
		}
		switch resp.statusCode {
		case http.StatusOK:
		case http.StatusUnauthorized:
			return nil, fmt.Errorf("GitHub signing key list unauthorized: %w", ErrSigningKeyAuthorityUnavailable)
		case http.StatusForbidden, http.StatusNotFound:
			return nil, &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
		default:
			return nil, fmt.Errorf("GitHub signing key list returned status %d: %w", resp.statusCode, ErrSigningKeyAuthorityUnavailable)
		}
		if err := a.checkOAuthScopes(resp.header, false); err != nil {
			return nil, err
		}
		var keys []GitHubSigningKey
		if err := json.Unmarshal(resp.body, &keys); err != nil {
			return nil, fmt.Errorf("decode GitHub signing keys: %w", ErrSigningKeyAuthorityUnavailable)
		}
		allKeys = append(allKeys, keys...)
		linkHeader := strings.TrimSpace(resp.header.Get("Link"))
		if nextPath, ok := nextLinkPath(linkHeader, a.baseURL); ok {
			path = nextPath
			continue
		}
		if linkHeader == "" && len(keys) == signingKeysPerPage {
			path = fmt.Sprintf("/user/ssh_signing_keys?per_page=%d&page=%d", signingKeysPerPage, page+1)
			continue
		}
		return allKeys, nil
	}
	return nil, fmt.Errorf("GitHub signing key list exceeded pagination limit: %w", ErrSigningKeyAuthorityUnavailable)
}

func nextLinkPath(linkHeader, baseURL string) (string, bool) {
	if linkHeader == "" {
		return "", false
	}
	for part := range strings.SplitSeq(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.IndexByte(part, '<')
		end := strings.IndexByte(part, '>')
		if start < 0 || end <= start+1 {
			continue
		}
		target := strings.TrimSpace(part[start+1 : end])
		if strings.HasPrefix(target, baseURL) {
			rel := strings.TrimPrefix(target, baseURL)
			if strings.HasPrefix(rel, "/") {
				return rel, true
			}
		}
		if strings.HasPrefix(target, "/") {
			return target, true
		}
	}
	return "", false
}

func (a *GitHubAuthority) CreateSigningKey(ctx context.Context, title, publicKey string) (GitHubSigningKey, error) {
	payload := struct {
		Title string `json:"title"`
		Key   string `json:"key"`
	}{
		Title: strings.TrimSpace(title),
		Key:   normalizePublicKey(publicKey),
	}
	resp, err := a.do(ctx, http.MethodPost, "/user/ssh_signing_keys", payload)
	if err != nil {
		if errors.Is(err, ErrInsufficientSigningPermissions) || errors.Is(err, ErrSigningKeyAuthorityUnavailable) {
			return GitHubSigningKey{}, err
		}
		return GitHubSigningKey{}, fmt.Errorf("create GitHub signing key: %w", errors.Join(ErrSigningKeyWriteUncertain, err))
	}
	switch resp.statusCode {
	case http.StatusCreated:
		var created GitHubSigningKey
		if err := json.Unmarshal(resp.body, &created); err != nil || created.ID <= 0 {
			return GitHubSigningKey{}, fmt.Errorf("decode created GitHub signing key: %w", ErrSigningKeyWriteUncertain)
		}
		return created, nil
	case http.StatusUnauthorized:
		return GitHubSigningKey{}, fmt.Errorf("GitHub signing key create unauthorized: %w", ErrSigningKeyAuthorityUnavailable)
	case http.StatusForbidden, http.StatusNotFound:
		return GitHubSigningKey{}, &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
	case http.StatusUnprocessableEntity:
		return GitHubSigningKey{}, ErrSigningKeyAlreadyRegistered
	case http.StatusBadRequest:
		return GitHubSigningKey{}, fmt.Errorf("GitHub signing key create rejected with status %d", resp.statusCode)
	default:
		return GitHubSigningKey{}, fmt.Errorf("GitHub signing key create returned status %d: %w", resp.statusCode, ErrSigningKeyWriteUncertain)
	}
}

func (a *GitHubAuthority) DeleteSigningKey(ctx context.Context, keyID int64) error {
	if keyID <= 0 {
		return errors.New("GitHub signing key ID must be positive")
	}
	resp, err := a.do(ctx, http.MethodDelete, "/user/ssh_signing_keys/"+strconv.FormatInt(keyID, 10), nil)
	if err != nil {
		if errors.Is(err, ErrInsufficientSigningPermissions) || errors.Is(err, ErrSigningKeyAuthorityUnavailable) {
			return err
		}
		return fmt.Errorf("delete GitHub signing key %d: %w", keyID, errors.Join(ErrSigningKeyWriteUncertain, err))
	}
	switch resp.statusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return ErrSigningKeyNotFound
	case http.StatusUnauthorized:
		return fmt.Errorf("GitHub signing key delete unauthorized: %w", ErrSigningKeyAuthorityUnavailable)
	case http.StatusForbidden:
		return &InsufficientPermissionsError{Host: a.host, Command: a.setupCommand()}
	default:
		return fmt.Errorf("GitHub signing key delete returned status %d: %w", resp.statusCode, ErrSigningKeyWriteUncertain)
	}
}

func normalizePublicKey(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) >= 2 {
		return fields[0] + " " + fields[1]
	}
	return strings.TrimSpace(raw)
}
