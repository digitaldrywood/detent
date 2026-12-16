package cloudentry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
)

func TestOAuthDeviceRequestCleanup(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	f := newEntryFixture(t, func(cfg *Config) { cfg.Now = func() time.Time { return now } })
	terminal := harness.NewBrowser(t, f.service.Handler())
	client := harness.RegisterOAuth(t, terminal, "Example Computer", "none")
	start := func() string {
		t.Helper()
		form := url.Values{"client_id": {client.ID}, "resource": {testPublicURL + "/cli"}, "scope": {oauth.ScopeCLI}}
		response := terminal.Do(http.MethodPost, "/oauth/device_authorization", form, nil)
		var device oauth.DeviceAuthorization
		if err := json.Unmarshal([]byte(response.Body), &device); response.StatusCode != http.StatusOK || err != nil || device.DeviceCode == "" {
			t.Fatalf("start device authorization: status=%d decode=%v", response.StatusCode, err)
		}
		return apikey.HashToken(device.DeviceCode)
	}
	ctx := t.Context()
	cutoff := now.Add(-oauth.DeviceLifetime)
	expired := start()
	if _, err := f.database.ExecContext(ctx, `UPDATE platform.oauth_device_requests SET expires_at=$1 WHERE device_hash=$2`, cutoff.Add(-time.Second), expired); err != nil {
		t.Fatal(err)
	}
	live := start()
	assertRows := func(wantExpired, wantFirst int) {
		t.Helper()
		var expiredCount, firstCount, liveCount int
		if err := f.database.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE expires_at<=$1),
			count(*) FILTER (WHERE device_hash=$2), count(*) FILTER (WHERE device_hash=$3 AND expires_at>$1)
			FROM platform.oauth_device_requests`, cutoff, expired, live).Scan(&expiredCount, &firstCount, &liveCount); err != nil {
			t.Fatal(err)
		}
		if expiredCount != wantExpired || firstCount != wantFirst || liveCount != 1 {
			t.Fatalf("expired rows=%d, first request rows=%d, live request rows=%d; want %d, %d, 1", expiredCount, firstCount, liveCount, wantExpired, wantFirst)
		}
	}
	assertRows(1, 1)
	maxPerTick := oauthDeviceCleanupBatchSize * oauthDeviceCleanupMaxBatches
	if _, err := f.database.ExecContext(ctx, `INSERT INTO platform.oauth_device_requests
		(device_hash,user_code,client_id,runner_choice,expires_at,next_poll_at,poll_interval_seconds)
		SELECT 'expired-' || n, 'expired-' || n, $1, false, $2, $2, 5 FROM generate_series(1, $3) AS n`, client.ID, cutoff, maxPerTick); err != nil {
		t.Fatal(err)
	}
	f.service.cleanupExpiredOAuthDevices(entryBackground(ctx))
	assertRows(1, 0)
}

func TestOAuthDeviceAuthorizationAggregateBound(t *testing.T) {
	t.Parallel()

	t.Run("per-IP isolation and post-validation global accounting", func(t *testing.T) {
		t.Parallel()
		now := time.Now().UTC().Truncate(time.Second)
		f := newEntryFixture(t, func(cfg *Config) { cfg.Now = func() time.Time { return now } })
		handler := f.service.Handler()
		client := harness.RegisterOAuth(t, harness.NewBrowser(t, handler), "Example Computer", "none")

		postFromIP := func(ip string, form url.Values) *httptest.ResponseRecorder {
			t.Helper()
			r := httptest.NewRequest(http.MethodPost, testPublicURL+"/oauth/device_authorization", strings.NewReader(form.Encode()))
			r.RemoteAddr = ip + ":1234"
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec
		}
		validForm := url.Values{"client_id": {client.ID}, "resource": {testPublicURL + "/cli"}, "scope": {oauth.ScopeCLI}}

		invalidForm := url.Values{"client_id": {"unknown-client"}, "resource": {testPublicURL + "/cli"}, "scope": {oauth.ScopeCLI}}
		for i := 1; i <= deviceAuthorizeBurst+20; i++ {
			ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
			rec := postFromIP(ip, invalidForm)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("invalid request %d status=%d body=%s, want 400", i, rec.Code, rec.Body.String())
			}
		}

		for i := range deviceAuthorizeIPBurst {
			if rec := postFromIP("203.0.113.10", validForm); rec.Code != http.StatusOK {
				t.Fatalf("single-IP request %d status=%d body=%s, want 200", i, rec.Code, rec.Body.String())
			}
		}
		if rec := postFromIP("203.0.113.10", validForm); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("single-IP overflow status=%d body=%s, want 429", rec.Code, rec.Body.String())
		}
		if rec := postFromIP("203.0.113.11", validForm); rec.Code != http.StatusOK {
			t.Fatalf("legitimate second-IP request status=%d body=%s, want 200", rec.Code, rec.Body.String())
		}
	})

	t.Run("aggregate rate bound against cleanup throughput", func(t *testing.T) {
		t.Parallel()
		now := time.Now().UTC().Truncate(time.Second)
		f := newEntryFixture(t, func(cfg *Config) { cfg.Now = func() time.Time { return now } })
		handler := f.service.Handler()
		client := harness.RegisterOAuth(t, harness.NewBrowser(t, handler), "Example Computer", "none")
		ctx := t.Context()

		startFromIP := func(ipIndex int) *httptest.ResponseRecorder {
			t.Helper()
			form := url.Values{"client_id": {client.ID}, "resource": {testPublicURL + "/cli"}, "scope": {oauth.ScopeCLI}}
			r := httptest.NewRequest(http.MethodPost, testPublicURL+"/oauth/device_authorization", strings.NewReader(form.Encode()))
			r.RemoteAddr = fmt.Sprintf("192.0.%d.%d:1234", (ipIndex/250)+1, (ipIndex%250)+1)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec
		}

		nextIP := 1
		allowed := 0
		throttled := 0
		burstAttempts := deviceAuthorizeBurst + 10
		for range burstAttempts {
			rec := startFromIP(nextIP)
			nextIP++
			switch rec.Code {
			case http.StatusOK:
				allowed++
			case http.StatusTooManyRequests:
				var problem struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil || problem.Error != "rate_limited" || rec.Header().Get("Retry-After") != "60" || rec.Header().Get("X-RateLimit-Remaining") != "0" {
					t.Fatalf("throttled response=%d body=%s headers=%v", rec.Code, rec.Body.String(), rec.Header())
				}
				throttled++
			default:
				t.Fatalf("unexpected status=%d body=%s", rec.Code, rec.Body.String())
			}
		}
		if allowed != deviceAuthorizeBurst || throttled != burstAttempts-deviceAuthorizeBurst {
			t.Fatalf("initial burst allowed=%d throttled=%d, want %d and %d", allowed, throttled, deviceAuthorizeBurst, burstAttempts-deviceAuthorizeBurst)
		}

		maxPerTick := deviceAuthorizeRatePerMinute / 12
		for tick := range 3 {
			now = now.Add(5 * time.Second)
			tickAllowed := 0
			for range maxPerTick + 10 {
				rec := startFromIP(nextIP)
				nextIP++
				if rec.Code == http.StatusOK {
					tickAllowed++
				} else if rec.Code != http.StatusTooManyRequests {
					t.Fatalf("tick %d unexpected status=%d body=%s", tick, rec.Code, rec.Body.String())
				}
			}
			if tickAllowed > maxPerTick {
				t.Fatalf("tick %d admitted %d rows in 5s, exceeds bounded rate %d", tick, tickAllowed, maxPerTick)
			}
		}

		now = now.Add(2*oauth.DeviceLifetime + time.Second)
		f.service.cleanupExpiredOAuthDevices(entryBackground(ctx))
		var expiredCount int
		if err := f.database.QueryRowContext(ctx, `SELECT count(*) FROM platform.oauth_device_requests WHERE expires_at<=$1`, now.Add(-oauth.DeviceLifetime)).Scan(&expiredCount); err != nil {
			t.Fatal(err)
		}
		if expiredCount != 0 {
			t.Fatalf("cleanup left %d expired rows accumulated, want 0", expiredCount)
		}
	})
}

func TestDeviceUserCodeFormat(t *testing.T) {
	t.Parallel()
	code, err := generateDeviceUserCode()
	if err != nil {
		t.Fatal(err)
	}
	formatted := formatDeviceUserCode(code)
	if !regexp.MustCompile("^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$").MatchString(formatted) || normalizeDeviceUserCode(formatted) != code {
		t.Fatalf("generated device user code has the wrong format: %q", formatted)
	}
}

func TestNormalizeDeviceUserCode(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, input, want string
	}{
		{"formatted", "WDJB-MJHT", "WDJBMJHT"},
		{"lowercase", "wdjb-mjht", "WDJBMJHT"},
		{"no separator", "wdjbmjht", "WDJBMJHT"},
		{"extra separators", " wd jb—mj.ht ", "WDJBMJHT"},
		{"too short", "WDJB-MJH", ""},
		{"too long", "WDJB-MJHT-W", ""},
		{"outside alphabet", "WDJB-MJH0", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := normalizeDeviceUserCode(test.input); got != test.want {
				t.Errorf("normalized %q to %q, want %q", test.input, got, test.want)
			}
		})
	}
}
