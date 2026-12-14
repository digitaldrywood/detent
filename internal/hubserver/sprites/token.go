package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrValidation = errors.New("sprites rejected the token or could not validate its organization")

var ErrTokenRejected = errors.New("sprites rejected the organization token; replace it through the Sprites connector")
var ErrBilling = errors.New("the Fly organization needs Sprites billing enabled; open the Sprites account page, enable billing, then retry")

func ResponseError(status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrTokenRejected
	case http.StatusPaymentRequired:
		return ErrBilling
	default:
		return ErrValidation
	}
}

func validationHTTPClient(configured *http.Client) http.Client {
	client := http.Client{Timeout: 15 * time.Second}
	if configured != nil {
		client = *configured
	}
	if client.Timeout <= 0 || client.Timeout > 15*time.Second {
		client.Timeout = 15 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func printableNonSpaceASCII(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	for _, b := range raw {
		if b <= ' ' || b >= 127 {
			return false
		}
	}
	return true
}

// ValidateToken uses only fixed Fly/Sprites origins. Redirects are refused
// and neither provider bodies nor transport errors are returned or logged.
func ValidateToken(ctx context.Context, configured *http.Client, token []byte) (string, error) {
	slug, resolved, _, err := ResolveToken(ctx, configured, token)
	clear(resolved)
	return slug, err
}

// ResolveToken validates either a 4-part Sprites organization token
// (org-slug/org-id/token-id/token-value) or a Fly.io organization token
// (FlyV1 fm2_... / fm2_...), exchanging Fly organization tokens into a
// Sprites API token bound to that single organization. When a token was
// newly minted, rollback revokes it if persistence fails.
func ResolveToken(ctx context.Context, configured *http.Client, token []byte) (string, []byte, func(context.Context), error) {
	if len(token) == 0 || len(token) > 8192 {
		return "", nil, nil, ErrValidation
	}
	if macaroon, ok := extractFlyOrganizationMacaroon(token); ok {
		return resolveFlyOrganizationToken(ctx, configured, macaroon)
	}
	if !printableNonSpaceASCII(token) {
		return "", nil, nil, ErrValidation
	}
	parts := strings.Split(string(token), "/")
	if len(parts) != 4 {
		return "", nil, nil, ErrValidation
	}
	for _, part := range parts {
		if part == "" {
			return "", nil, nil, ErrValidation
		}
	}
	slug := strings.Clone(parts[0])
	if !ValidSlug(slug) {
		return "", nil, nil, ErrValidation
	}
	if err := verifySpritesBearerToken(ctx, configured, slug, token); err != nil {
		return "", nil, nil, err
	}
	return slug, bytes.Clone(token), nil, nil
}

func extractFlyOrganizationMacaroon(token []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(token)
	if after, ok := bytes.CutPrefix(trimmed, []byte("FlyV1 ")); ok {
		trimmed = bytes.TrimSpace(after)
	}
	if !bytes.HasPrefix(trimmed, []byte("fm2_")) || !printableNonSpaceASCII(trimmed) {
		return nil, false
	}
	return trimmed, true
}

func resolveFlyOrganizationToken(ctx context.Context, configured *http.Client, macaroon []byte) (string, []byte, func(context.Context), error) {
	client := validationHTTPClient(configured)

	orgReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.fly.io/api/v1/organizations?admin=false", nil)
	if err != nil {
		return "", nil, nil, ErrValidation
	}
	orgReq.Header.Set("Authorization", "FlyV1 "+string(macaroon))
	defer orgReq.Header.Del("Authorization")
	orgResp, err := client.Do(orgReq)
	if err != nil {
		return "", nil, nil, ErrValidation
	}
	defer func() { _ = orgResp.Body.Close() }()
	if orgResp.StatusCode != http.StatusOK {
		return "", nil, nil, ResponseError(orgResp.StatusCode)
	}
	var orgList struct {
		Organizations []struct {
			Slug string `json:"slug"`
		} `json:"organizations"`
	}
	orgDec := json.NewDecoder(io.LimitReader(orgResp.Body, 1<<20))
	if err := orgDec.Decode(&orgList); err != nil || len(orgList.Organizations) != 1 {
		return "", nil, nil, ErrValidation
	}
	var orgExtra any
	if err := orgDec.Decode(&orgExtra); !errors.Is(err, io.EOF) {
		return "", nil, nil, ErrValidation
	}
	slug := strings.Clone(orgList.Organizations[0].Slug)
	if !ValidSlug(slug) {
		return "", nil, nil, ErrValidation
	}

	mintEndpoint := "https://api.sprites.dev/v1/organizations/" + url.PathEscape(slug) + "/tokens"
	mintReq, err := http.NewRequestWithContext(ctx, http.MethodPost, mintEndpoint, strings.NewReader(`{"description":"detent"}`))
	if err != nil {
		return "", nil, nil, ErrValidation
	}
	mintReq.Header.Set("Authorization", "FlyV1 "+string(macaroon))
	mintReq.Header.Set("Content-Type", "application/json")
	defer mintReq.Header.Del("Authorization")
	mintResp, err := client.Do(mintReq)
	if err != nil {
		return "", nil, nil, ErrValidation
	}
	defer func() { _ = mintResp.Body.Close() }()
	if mintResp.StatusCode != http.StatusOK && mintResp.StatusCode != http.StatusCreated {
		return "", nil, nil, ResponseError(mintResp.StatusCode)
	}
	var mintedResp struct {
		Token string `json:"token"`
	}
	mintDec := json.NewDecoder(io.LimitReader(mintResp.Body, 1<<20))
	if err := mintDec.Decode(&mintedResp); err != nil || len(mintedResp.Token) == 0 || len(mintedResp.Token) > 8192 {
		return "", nil, nil, ErrValidation
	}
	var mintExtra any
	if err := mintDec.Decode(&mintExtra); !errors.Is(err, io.EOF) {
		return "", nil, nil, ErrValidation
	}
	minted := []byte(mintedResp.Token)
	macaroonCopy := bytes.Clone(macaroon)
	mintedCopy := bytes.Clone(minted)
	revoke := func(revokeCtx context.Context) {
		defer clear(macaroonCopy)
		defer clear(mintedCopy)
		bounded, cancel := context.WithTimeout(context.WithoutCancel(revokeCtx), 10*time.Second)
		defer cancel()
		revokeMintedToken(bounded, configured, slug, macaroonCopy, mintedCopy)
	}
	if !printableNonSpaceASCII(minted) {
		clear(minted)
		revoke(ctx)
		return "", nil, nil, ErrValidation
	}
	if err := verifySpritesBearerToken(ctx, configured, slug, minted); err != nil {
		clear(minted)
		revoke(ctx)
		return "", nil, nil, err
	}
	return slug, minted, revoke, nil
}

func revokeMintedToken(ctx context.Context, configured *http.Client, slug string, macaroon, minted []byte) {
	body, err := json.Marshal(map[string]string{"token": string(minted)})
	if err != nil {
		return
	}
	defer clear(body)
	endpoint := "https://api.sprites.dev/v1/organizations/" + url.PathEscape(slug) + "/tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "FlyV1 "+string(macaroon))
	req.Header.Set("Content-Type", "application/json")
	defer req.Header.Del("Authorization")
	client := validationHTTPClient(configured)
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
		_ = resp.Body.Close()
		return
	}
	_ = resp.Body.Close()
}

func verifySpritesBearerToken(ctx context.Context, configured *http.Client, slug string, token []byte) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.sprites.dev/v1/sprites", nil)
	if err != nil {
		return ErrValidation
	}
	request.Header.Set("Authorization", "Bearer "+string(token))
	defer request.Header.Del("Authorization")
	client := validationHTTPClient(configured)
	response, err := client.Do(request)
	if err != nil {
		return ErrValidation
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return ResponseError(response.StatusCode)
	}
	var result struct {
		Sprites []struct {
			OrganizationSlug string `json:"org_slug"`
			Organization     string `json:"organization"`
		} `json:"sprites"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	if err := decoder.Decode(&result); err != nil || result.Sprites == nil {
		return ErrValidation
	}
	for _, sprite := range result.Sprites {
		if sprite.OrganizationSlug == "" && sprite.Organization == "" || sprite.OrganizationSlug != "" && sprite.OrganizationSlug != slug || sprite.Organization != "" && sprite.Organization != slug {
			return ErrValidation
		}
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return ErrValidation
	}
	return nil
}

func ValidSlug(slug string) bool {
	if len(slug) == 0 || len(slug) > 63 || slug[0] == '-' || slug[len(slug)-1] == '-' {
		return false
	}
	for _, c := range slug {
		if c != '-' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
