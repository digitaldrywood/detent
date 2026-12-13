package cloudentry

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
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
	if _, err := f.database.ExecContext(ctx, `INSERT INTO platform.oauth_device_requests
		(device_hash,user_code,client_id,runner_choice,expires_at,next_poll_at,poll_interval_seconds)
		SELECT 'expired-' || n, 'expired-' || n, $1, false, $2, $2, 5 FROM generate_series(1, 32) AS n`, client.ID, cutoff); err != nil {
		t.Fatal(err)
	}
	f.service.cleanupExpiredOAuthDevices(entryBackground(ctx))
	assertRows(1, 0)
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
