package cloudentry

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/web/templates"
)

const (
	devicePath                     = "/oauth/device"
	deviceUserCodeAlphabet         = "BCDFGHJKLMNPQRSTVWXZ"
	invalidDeviceCode              = "This code is no longer valid. Check the code in your terminal or run detent connect --remote for a new one."
	deviceAuthorizeIPRatePerMinute = 15
	deviceAuthorizeIPBurst         = 15
	deviceAuthorizeRatePerMinute   = 600
	deviceAuthorizeBurst           = 200
	oauthDeviceCleanupBatchSize    = 32
	oauthDeviceCleanupMaxBatches   = 16
)

func generateDeviceUserCode() (string, error) {
	var code [8]byte
	size := big.NewInt(int64(len(deviceUserCodeAlphabet)))
	for i := range code {
		index, err := rand.Int(rand.Reader, size)
		if err != nil {
			return "", err
		}
		code[i] = deviceUserCodeAlphabet[index.Int64()]
	}
	return string(code[:]), nil
}

func normalizeDeviceUserCode(raw string) string {
	var code [8]byte
	var n int
	for _, char := range raw {
		if unicode.IsSpace(char) || unicode.IsPunct(char) {
			continue
		}
		char = unicode.ToUpper(char)
		if n == len(code) || !strings.ContainsRune(deviceUserCodeAlphabet, char) {
			return ""
		}
		code[n] = byte(char)
		n++
	}
	if n != len(code) {
		return ""
	}
	return string(code[:])
}

func formatDeviceUserCode(code string) string {
	return code[:4] + "-" + code[4:]
}

func deviceEntryPath(userCode string) string {
	if code := normalizeDeviceUserCode(userCode); code != "" {
		return devicePath + "?" + url.Values{"user_code": {formatDeviceUserCode(code)}}.Encode()
	}
	return devicePath
}

func oauthNoStore(c echo.Context) {
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Response().Header().Set("Pragma", "no-cache")
}

func (s *Service) oauthDeviceAuthorize(c echo.Context) error {
	oauthNoStore(c)
	form, status := s.oauthEndpointForm(c)
	if status != 0 {
		code := "invalid_request"
		if status == http.StatusRequestTimeout {
			code = "request_timeout"
		}
		return oauthError(c, status, code)
	}
	client, err := s.oauthDeviceClient(c, form)
	if err != nil {
		return oauthAuthorityError(c, err, http.StatusBadRequest, "invalid_client")
	}
	if form.Get("resource") != s.config.PublicURL+"/cli" {
		return oauthError(c, http.StatusBadRequest, "invalid_target")
	}
	if !s.validOAuthScope(form.Get("resource"), form.Get("scope")) {
		return oauthError(c, http.StatusBadRequest, "invalid_scope")
	}
	runnerScope := form.Get("runner_scope")
	if runnerScope != "" && runnerScope != "choose" {
		return oauthError(c, http.StatusBadRequest, "invalid_request")
	}
	runnerIsolationTier := form.Get(oauth.RunnerIsolationTierParameter)
	if runnerIsolationTier != "" && (runnerScope != "choose" || !validOAuthRunnerIsolationTier(runnerIsolationTier)) {
		return oauthError(c, http.StatusBadRequest, "invalid_request")
	}
	runnerIsolationNote := form.Get(oauth.RunnerIsolationNoteParameter)
	if runnerIsolationNote != "" && (runnerScope != "choose" || !validOAuthRunnerIsolationNote(runnerIsolationNote)) {
		return oauthError(c, http.StatusBadRequest, "invalid_request")
	}
	ctx := c.Request().Context()
	now := s.config.Now()
	if allowed, remaining := s.deviceAuthorizeLimiter.Allow("device-authorize", now); !allowed {
		c.Response().Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
		c.Response().Header().Set("Retry-After", "60")
		return oauthError(c, http.StatusTooManyRequests, "rate_limited")
	}
	db := s.auth.store.db

	for range 4 {
		userCode, err := generateDeviceUserCode()
		if err != nil {
			return oauthError(c, http.StatusServiceUnavailable, "server_error")
		}
		deviceCode := rand.Text()
		result, err := db.ExecContext(ctx, `INSERT INTO platform.oauth_device_requests
			(device_hash,user_code,client_id,runner_choice,expires_at,next_poll_at,poll_interval_seconds,runner_name_edit,runner_isolation_tier,runner_isolation_note)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`,
			apikey.HashToken(deviceCode), userCode, client, runnerScope == "choose", now.Add(oauth.DeviceLifetime), now.Add(oauth.DevicePollInterval), int(oauth.DevicePollInterval/time.Second), runnerScope == "choose" && form.Get(oauth.RunnerNameEditParameter) == "true", runnerIsolationTier, runnerIsolationNote)
		if err != nil {
			return oauthError(c, http.StatusServiceUnavailable, "server_error")
		}
		count, err := result.RowsAffected()
		if err != nil {
			return oauthError(c, http.StatusServiceUnavailable, "server_error")
		}
		if count == 1 {
			formatted := formatDeviceUserCode(userCode)
			return c.JSON(http.StatusOK, oauth.DeviceAuthorization{
				DeviceCode: deviceCode, UserCode: formatted, VerificationURI: s.config.PublicURL + devicePath,
				VerificationURIComplete: s.config.PublicURL + deviceEntryPath(formatted),
				ExpiresIn:               int(oauth.DeviceLifetime / time.Second),
				Interval:                int(oauth.DevicePollInterval / time.Second),
			})
		}
	}
	return oauthError(c, http.StatusServiceUnavailable, "server_error")
}

func (s *Service) cleanupExpiredOAuthDevices(ctx context.Context) {
	cutoff := s.config.Now().Add(-oauth.DeviceLifetime)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for range oauthDeviceCleanupMaxBatches {
		if ctx.Err() != nil {
			return
		}
		result, err := s.auth.store.db.ExecContext(ctx, `WITH candidates AS MATERIALIZED (
			SELECT device_hash FROM platform.oauth_device_requests WHERE expires_at<=$1 ORDER BY expires_at,device_hash LIMIT $2
		), locked AS (
			SELECT request.device_hash FROM candidates JOIN platform.oauth_device_requests AS request USING (device_hash)
			FOR UPDATE OF request SKIP LOCKED
		)
		DELETE FROM platform.oauth_device_requests USING locked WHERE oauth_device_requests.device_hash=locked.device_hash`, cutoff, oauthDeviceCleanupBatchSize)
		if err != nil {
			s.config.Logger.WarnContext(ctx, "clean up expired OAuth device requests", "error", err)
			return
		}
		deleted, err := result.RowsAffected()
		if err != nil || deleted < oauthDeviceCleanupBatchSize {
			return
		}
	}
}

func (s *Service) oauthDeviceClient(c echo.Context, form url.Values) (string, error) {
	client := form.Get("client_id")
	if client == "" || form.Get("client_secret") != "" || c.Request().Header.Get("Authorization") != "" {
		return "", ErrNoSession
	}
	registration, err := s.oauthRegistration(c.Request().Context(), client)
	if err != nil {
		return "", err
	}
	if registration.AuthMethod != "none" {
		return "", ErrNoSession
	}
	return client, nil
}

type deviceBrowserTicket struct {
	ID          string `json:"i"`
	DeviceHash  string `json:"d"`
	SessionHash string `json:"s"`
	Confirmed   bool   `json:"c,omitempty"`
}

func (s *Service) oauthDevicePage(c echo.Context) error {
	oauthNoStore(c)
	session, err := s.accountKeySession(c)
	rawCode := c.QueryParam("user_code")
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return s.oauthConsentError(c, http.StatusServiceUnavailable)
		}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?"+url.Values{"return": {deviceEntryPath(rawCode)}}.Encode())
	}
	var code string
	if normalized := normalizeDeviceUserCode(rawCode); normalized != "" {
		code = formatDeviceUserCode(normalized)
	}
	return s.renderOAuthDeviceEntry(c, http.StatusOK, session, code, "")
}

func (s *Service) renderOAuthDeviceEntry(c echo.Context, status int, session accountSession, code, message string) error {
	return s.render(c, status, templates.HostedPageData{
		Mode: "oauth-device", Title: "Enter the code from your terminal", Email: session.Email,
		CSRF: cloudassert.CSRFToken(session.CSRFSecret, ""), DeviceUserCode: code, Error: message,
	})
}

func (s *Service) oauthDeviceCodeEntry(c echo.Context) error {
	oauthNoStore(c)
	session, err := s.oauthDevicePostSession(c)
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	if err := parseForm(c); err != nil {
		if isRequestBodyTooLarge(err) {
			return s.oauthConsentError(c, http.StatusRequestEntityTooLarge)
		}
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	now := s.config.Now()
	if allowed, _ := s.deviceCodeLimiter.Allow("device-account:"+session.Subject, now); !allowed {
		c.Response().Header().Set("Retry-After", "60")
		return s.renderOAuthDeviceEntry(c, http.StatusTooManyRequests, session, "", "Too many attempts. Try again in a minute.")
	}
	code := normalizeDeviceUserCode(c.FormValue("user_code"))
	if code == "" {
		return s.renderOAuthDeviceEntry(c, http.StatusBadRequest, session, "", invalidDeviceCode)
	}
	ctx := c.Request().Context()
	var hash string
	err = s.auth.store.reader.QueryRowContext(ctx, `SELECT device_hash FROM platform.oauth_device_requests
		WHERE user_code=$1 AND expires_at>$2 AND grant_id IS NULL AND NOT denied`, code, now).Scan(&hash)
	if err != nil {
		return s.oauthDeviceBrowserError(c, session, err)
	}
	request, err := s.pendingOAuthDevice(ctx, hash)
	if err != nil {
		return s.oauthDeviceBrowserError(c, session, err)
	}
	ticket := deviceBrowserTicket{ID: rand.Text(), DeviceHash: hash, SessionHash: session.Hash}
	if err := s.setOAuthDeviceTicket(c, ticket, request.ExpiresAt); err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	return s.render(c, http.StatusOK, templates.HostedPageData{
		Mode: "oauth-device-confirm", Title: "Confirm this computer", Email: session.Email,
		CSRF: cloudassert.CSRFToken(session.CSRFSecret, ""), OAuthClient: request.Registration.Name,
		OAuthConsentPath: devicePath + "/confirm/" + ticket.ID, DeviceUserCode: formatDeviceUserCode(code),
	})
}

func (s *Service) pendingOAuthDevice(ctx context.Context, hash string) (oauthRequest, error) {
	request := oauthRequest{DeviceHash: hash, Resource: s.config.PublicURL + "/cli"}
	err := s.auth.store.reader.QueryRowContext(ctx, `SELECT client_id,runner_choice,expires_at,runner_name_edit,runner_isolation_tier,runner_isolation_note FROM platform.oauth_device_requests
		WHERE device_hash=$1 AND expires_at>$2 AND grant_id IS NULL AND NOT denied`, hash, s.config.Now()).
		Scan(&request.Client, &request.RunnerChoice, &request.ExpiresAt, &request.RunnerNameEdit, &request.RunnerIsolationTier, &request.RunnerIsolationNote)
	if err != nil {
		return request, err
	}
	request.Registration, err = s.oauthRegistration(ctx, request.Client)
	return request, err
}

func (s *Service) setOAuthDeviceTicket(c echo.Context, ticket deviceBrowserTicket, expires time.Time) error {
	sealed, err := s.sealOAuth("oauth-device", ticket)
	if err != nil {
		return err
	}
	s.setCookie(c, "device", sealed, expires)
	return nil
}

func (s *Service) oauthDeviceBrowserRequest(c echo.Context, session accountSession, confirmed bool) (oauthRequest, deviceBrowserTicket, error) {
	var ticket deviceBrowserTicket
	cookie, err := c.Cookie(s.cookieName("device"))
	if err != nil {
		return oauthRequest{}, ticket, ErrNoSession
	}
	if err := s.openOAuth("oauth-device", cookie.Value, &ticket); err != nil {
		return oauthRequest{}, ticket, err
	}
	if ticket.ID != c.Param("request") || ticket.SessionHash != session.Hash || ticket.Confirmed != confirmed {
		return oauthRequest{}, ticket, ErrNoSession
	}
	request, err := s.pendingOAuthDevice(c.Request().Context(), ticket.DeviceHash)
	request.ID = ticket.ID
	return request, ticket, err
}

func (s *Service) oauthDevicePostSession(c echo.Context) (accountSession, error) {
	session, err := s.accountKeySession(c)
	if err != nil {
		return session, err
	}
	if !s.csrfValid(c, session, "") {
		return session, ErrNoSession
	}
	return session, nil
}

func (s *Service) oauthDeviceConfirm(c echo.Context) error {
	oauthNoStore(c)
	session, err := s.oauthDevicePostSession(c)
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	if err := parseForm(c); err != nil {
		if isRequestBodyTooLarge(err) {
			return s.oauthConsentError(c, http.StatusRequestEntityTooLarge)
		}
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	request, ticket, err := s.oauthDeviceBrowserRequest(c, session, false)
	if err != nil {
		return s.oauthDeviceBrowserError(c, session, err)
	}
	switch c.FormValue("decision") {
	case "deny":
		return s.denyOAuthDevice(c, request, session)
	case "confirm":
		ticket.Confirmed = true
	default:
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	if err := s.setOAuthDeviceTicket(c, ticket, request.ExpiresAt); err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	return c.Redirect(http.StatusSeeOther, request.consentPath())
}

func (s *Service) oauthDeviceConsent(c echo.Context) error {
	oauthNoStore(c)
	session, err := s.accountKeySession(c)
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	request, _, err := s.oauthDeviceBrowserRequest(c, session, true)
	if err != nil {
		return s.oauthDeviceBrowserError(c, session, err)
	}
	return s.renderOAuthConsent(c, request, session, nil)
}

func (s *Service) oauthDeviceApprove(c echo.Context) error {
	oauthNoStore(c)
	session, err := s.oauthDevicePostSession(c)
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	if err := parseForm(c); err != nil {
		if isRequestBodyTooLarge(err) {
			return s.oauthConsentError(c, http.StatusRequestEntityTooLarge)
		}
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	request, _, err := s.oauthDeviceBrowserRequest(c, session, true)
	if err != nil {
		return s.oauthDeviceBrowserError(c, session, err)
	}
	if c.FormValue("decision") == "deny" {
		return s.denyOAuthDevice(c, request, session)
	}
	return s.approveOAuthConsent(c, request, session)
}

func (s *Service) denyOAuthDevice(c echo.Context, request oauthRequest, session accountSession) error {
	result, err := s.auth.store.db.ExecContext(c.Request().Context(), `UPDATE platform.oauth_device_requests SET denied=true
		WHERE device_hash=$1 AND client_id=$2 AND expires_at>$3 AND grant_id IS NULL AND NOT denied`,
		request.DeviceHash, request.Client, s.config.Now())
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	if count != 1 {
		return s.renderOAuthDeviceEntry(c, http.StatusBadRequest, session, "", invalidDeviceCode)
	}
	return s.renderOAuthDeviceResult(c, session, "Approval cancelled. Return to your terminal.")
}

func (s *Service) renderOAuthDeviceResult(c echo.Context, session accountSession, title string) error {
	s.setCookie(c, "device", "", time.Unix(1, 0))
	return s.render(c, http.StatusOK, templates.HostedPageData{Mode: "oauth-device-result", Email: session.Email, Title: title})
}

func (s *Service) oauthDeviceBrowserError(c echo.Context, session accountSession, err error) error {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSession) {
		return s.renderOAuthDeviceEntry(c, http.StatusBadRequest, session, "", invalidDeviceCode)
	}
	return s.oauthConsentError(c, http.StatusServiceUnavailable)
}

func (s *Service) oauthDeviceToken(c echo.Context, form url.Values) error {
	client, err := s.oauthDeviceClient(c, form)
	if err != nil {
		return oauthAuthorityError(c, err, http.StatusBadRequest, "invalid_client")
	}
	if form.Get("device_code") == "" {
		return oauthError(c, http.StatusBadRequest, "invalid_request")
	}
	resource := s.config.PublicURL + "/cli"
	if target := form.Get("resource"); target != "" && target != resource {
		return oauthError(c, http.StatusBadRequest, "invalid_target")
	}
	if !s.validOAuthScope(resource, form.Get("scope")) {
		return oauthError(c, http.StatusBadRequest, "invalid_scope")
	}
	ctx := c.Request().Context()
	hash := apikey.HashToken(form.Get("device_code"))
	grant, problem, err := s.pollOAuthDevice(ctx, hash, client)
	if err != nil {
		return oauthError(c, http.StatusServiceUnavailable, "server_error")
	}
	if problem != "" {
		return oauthError(c, http.StatusBadRequest, problem)
	}
	response, err := s.issueOAuthToken(ctx, client, grant, hash, resource, form)
	if errors.Is(err, platformstore.ErrOAuthDeviceExpired) {
		return oauthError(c, http.StatusBadRequest, "expired_token")
	}
	if err != nil {
		if !errors.Is(err, tenantauth.ErrUnavailable) && (errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSession)) {
			return oauthError(c, http.StatusBadRequest, "invalid_grant")
		}
		return oauthError(c, http.StatusServiceUnavailable, "server_error")
	}
	return c.JSON(http.StatusOK, response)
}

func (s *Service) pollOAuthDevice(ctx context.Context, hash, client string) (_ string, _ string, resultErr error) {
	now := s.config.Now()
	tx, err := s.auth.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.cleanup(ctx, &resultErr)
	var grant, problem string
	err = tx.QueryRowContext(ctx, `WITH device AS MATERIALIZED (
		SELECT device_hash, grant_id, denied, expires_at, consumed_at, next_poll_at, poll_interval_seconds
		FROM platform.oauth_device_requests WHERE device_hash=$1 AND client_id=$2 FOR UPDATE
	), polled AS (
		UPDATE platform.oauth_device_requests AS request
		SET poll_interval_seconds=device.poll_interval_seconds + CASE WHEN device.next_poll_at>$3 THEN 5 ELSE 0 END,
			next_poll_at=$3::timestamptz + make_interval(secs => device.poll_interval_seconds + CASE WHEN device.next_poll_at>$3 THEN 5 ELSE 0 END)
		FROM device WHERE request.device_hash=device.device_hash AND device.consumed_at IS NULL
			AND device.expires_at>$3 AND NOT device.denied AND (device.grant_id IS NULL OR device.next_poll_at>$3)
		RETURNING request.device_hash
	)
	SELECT COALESCE(device.grant_id,''), CASE
		WHEN device.consumed_at IS NOT NULL THEN 'invalid_grant'
		WHEN device.expires_at<=$3 THEN 'expired_token'
		WHEN device.denied THEN 'access_denied'
		WHEN polled.device_hash IS NOT NULL AND device.next_poll_at>$3 THEN 'slow_down'
		WHEN polled.device_hash IS NOT NULL THEN 'authorization_pending'
		ELSE '' END
	FROM device LEFT JOIN polled USING (device_hash)`, hash, client, now).Scan(&grant, &problem)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "invalid_grant", nil
	}
	if err != nil {
		return "", "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", "", err
	}
	return grant, problem, nil
}
