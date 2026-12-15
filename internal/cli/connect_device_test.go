package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"

	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
)

func TestConnectDevicePollCancellation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		wantPolls int
	}{
		{name: "waiting on timer"},
		{name: "request in flight", wantPolls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const baseURL = "https://cloud.example.test"
				ctx, cancel := context.WithCancel(t.Context())
				releasePoll := make(chan struct{})
				var polls int
				client := &http.Client{Transport: connectDeviceTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch r.URL.Path {
					case "/.well-known/oauth-authorization-server":
						_ = json.NewEncoder(w).Encode(map[string]string{
							"device_authorization_endpoint": baseURL + "/oauth/device_authorization",
							"token_endpoint":                baseURL + "/oauth/token",
						})
					case "/oauth/register":
						w.WriteHeader(http.StatusCreated)
						_ = json.NewEncoder(w).Encode(oauth.Client{ID: "example-client"})
					case "/oauth/device_authorization":
						_ = json.NewEncoder(w).Encode(oauth.DeviceAuthorization{
							DeviceCode: "example-device-secret", UserCode: "WDJB-MJHT", VerificationURI: baseURL + "/oauth/device", ExpiresIn: 600, Interval: 5,
						})
					case "/oauth/token":
						polls++
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-releasePoll:
							w.WriteHeader(http.StatusInternalServerError)
						}
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				})}
				var timer *time.Timer
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, err = connectOAuthDeviceLogin(ctx, client, baseURL, "example-host", "sandbox", "", time.Now, func(delay time.Duration) *time.Timer {
						timer = time.NewTimer(delay)
						return timer
					}, func(int64) int64 { return 0 }, io.Discard)
				}()
				defer func() {
					cancel()
					close(releasePoll)
					<-done
				}()
				synctest.Wait()
				if timer == nil || polls != 0 {
					t.Fatalf("sign-in did not wait for its first poll: polls=%d, error=%v", polls, err)
				}
				if test.wantPolls == 1 {
					timer.Reset(0)
					synctest.Wait()
				}
				select {
				case <-done:
					t.Fatalf("sign-in returned before cancellation: %v", err)
				default:
				}
				if polls != test.wantPolls {
					t.Fatalf("polls before cancellation = %d, want %d", polls, test.wantPolls)
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
					if err != context.Canceled || polls != test.wantPolls {
						t.Errorf("after cancellation: error=%v, polls=%d, want context.Canceled and %d polls", err, polls, test.wantPolls)
					}
				default:
					t.Fatal("sign-in is still waiting after cancellation")
				}
			})
		})
	}
}

func TestConnectRemoteSignIn(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		remote       bool
		ssh          bool
		interactive  bool
		yes          bool
		answer       string
		polls        []string
		delays       []time.Duration
		olderServer  bool
		editDevice   func(*oauth.DeviceAuthorization)
		wantLifetime string
		wantError    string
		approvedName string
		approvedTier string
		wantTier     string
	}{
		{name: "remote flag", remote: true, approvedName: "Build host", polls: []string{"authorization_pending", "slow_down", ""}, delays: []time.Duration{5*time.Second + 1, 6 * time.Second, 10*time.Second + 1}, wantLifetime: "10 minutes"},
		{name: "SSH answer yes", ssh: true, interactive: true, answer: "yes\n", polls: []string{""}, delays: []time.Duration{5*time.Second + 1}, wantLifetime: "10 minutes"},
		{name: "SSH answer no", ssh: true, interactive: true, answer: "no\n", delays: []time.Duration{10 * time.Minute}, wantError: "approval was not received"},
		{name: "SSH without a terminal", ssh: true, delays: []time.Duration{10 * time.Minute}, wantError: "approval was not received"},
		{name: "SSH with yes flag", ssh: true, interactive: true, yes: true, delays: []time.Duration{10 * time.Minute}, wantError: "approval was not received"},
		{name: "older server", remote: true, olderServer: true, wantError: "Use detent connect with a browser on this computer"},
		{name: "denied", remote: true, polls: []string{"access_denied"}, delays: []time.Duration{5*time.Second + 1}, wantLifetime: "10 minutes", wantError: "sign-in was denied"},
		{name: "expired", remote: true, polls: []string{"expired_token"}, delays: []time.Duration{5*time.Second + 1}, wantLifetime: "10 minutes", wantError: "sign-in code expired"},
		{name: "connection timeout", remote: true, polls: []string{"timeout", ""}, delays: []time.Duration{5*time.Second + 1, 12 * time.Second}, wantLifetime: "10 minutes"},
		{name: "minimum lifetime before default interval", remote: true, editDevice: func(d *oauth.DeviceAuthorization) {
			d.ExpiresIn, d.Interval = 1, 0
		}, delays: []time.Duration{time.Second}, wantLifetime: "1 second", wantError: "sign-in code expired"},
		{name: "maximum lifetime with optional fields omitted", remote: true, editDevice: func(d *oauth.DeviceAuthorization) {
			d.ExpiresIn, d.Interval, d.VerificationURIComplete = 1800, 0, ""
		}, polls: []string{""}, delays: []time.Duration{5*time.Second + 1}, wantLifetime: "30 minutes"},
		{name: "jitter would cross deadline", remote: true, editDevice: func(d *oauth.DeviceAuthorization) {
			d.ExpiresIn, d.Interval = 11, 5
		}, polls: []string{"authorization_pending"}, delays: []time.Duration{5*time.Second + 1, 6*time.Second - 1}, wantLifetime: "11 seconds", wantError: "sign-in code expired"},
		{name: "nonpositive lifetime", remote: true, editDevice: func(d *oauth.DeviceAuthorization) {
			d.ExpiresIn = 0
		}, wantError: "invalid device sign-in response from Detent Cloud"},
		{
			name: "remote browser approves native-trusted without CLI flag", remote: true,
			polls: []string{""}, delays: []time.Duration{5*time.Second + 1}, wantLifetime: "10 minutes",
			approvedTier: "native-trusted", wantTier: "native-trusted",
		},
		{name: "lifetime beyond maximum", remote: true, editDevice: func(d *oauth.DeviceAuthorization) {
			d.ExpiresIn = 1801
		}, wantError: "invalid device sign-in response from Detent Cloud"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			const baseURL = "https://cloud.example.test"
			verify := baseURL + "/oauth/device"
			device := oauth.DeviceAuthorization{
				DeviceCode: "example-device-secret", UserCode: "WDJB-MJHT", VerificationURI: verify,
				VerificationURIComplete: verify + "?user_code=WDJB-MJHT", ExpiresIn: 600, Interval: 5,
			}
			if test.editDevice != nil {
				test.editDevice(&device)
			}
			remote := test.remote || test.answer == "yes\n"
			var pollCount int
			var enrolled bool
			client := &http.Client{Transport: connectDeviceTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.URL.Path {
				case "/.well-known/oauth-authorization-server":
					if !remote {
						t.Error("loopback sign-in requested device metadata")
					}
					metadata := map[string]string{"token_endpoint": baseURL + "/oauth/token"}
					if !test.olderServer {
						metadata["device_authorization_endpoint"] = baseURL + "/oauth/device_authorization"
					}
					_ = json.NewEncoder(w).Encode(metadata)
				case "/oauth/register":
					var registration oauth.Client
					if err := json.NewDecoder(r.Body).Decode(&registration); err != nil {
						t.Error(err)
					}
					if registration.AuthMethod != "none" || !strings.Contains(registration.Name, "example-host") || slices.Contains(registration.GrantTypes, oauth.DeviceGrantType) != remote {
						t.Errorf("unexpected registration: %+v", registration)
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(oauth.Client{ID: "example-client"})
				case "/oauth/device_authorization":
					if r.Method != http.MethodPost || r.FormValue("client_id") != "example-client" || r.FormValue("resource") != baseURL+"/cli" ||
						r.FormValue("scope") != oauth.ScopeCLI || r.FormValue("runner_scope") != "choose" || r.FormValue("runner_name_edit") != "true" ||
						r.FormValue(oauth.RunnerIsolationTierParameter) != "sandbox" {
						t.Error("device start did not request a CLI runner grant")
					}
					_ = json.NewEncoder(w).Encode(struct {
						oauth.DeviceAuthorization
						Interval                int    `json:"interval,omitempty"`
						VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
					}{device, device.Interval, device.VerificationURIComplete})
				case "/oauth/token":
					if r.Method != http.MethodPost || r.FormValue("grant_type") != oauth.DeviceGrantType ||
						r.FormValue("client_id") != "example-client" || r.FormValue("device_code") != device.DeviceCode {
						t.Error("device poll did not use the registered client and device credential")
					}
					if pollCount >= len(test.polls) {
						t.Error("continued polling after a terminal result")
						w.WriteHeader(http.StatusInternalServerError)
						break
					}
					answer := test.polls[pollCount]
					pollCount++
					switch answer {
					case "":
						_ = json.NewEncoder(w).Encode(oauth.TokenResponse{AccessToken: "example-token", OrganizationID: "org_example", RunnerScope: "projects", RunnerProjectIDs: []string{"prj_example"}, RunnerName: test.approvedName, RunnerIsolationTier: test.approvedTier})
					case "timeout":
						return nil, os.ErrDeadlineExceeded
					default:
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(map[string]string{"error": answer})
					}
				case "/organizations/org_example/api/v2/organizations/org_example/runner-enrollments":
					var input struct {
						Scope    string   `json:"scope"`
						Projects []string `json:"project_ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Scope != "projects" || !slices.Equal(input.Projects, []string{"prj_example"}) || r.Header.Get("Authorization") != "Bearer example-token" {
						t.Error("runner enrollment did not use the approved project scope")
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]string{"token": "example-enrollment"})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
				return w.Result(), nil
			})}
			var stderr bytes.Buffer
			var delays []time.Duration
			var jitterDraws int
			now := time.Unix(20, 0)
			cmd := newConnectCommandWithDeps(connectDeps{
				goos: "darwin", httpClient: client,
				hostname:    func() (string, error) { return "example-host", nil },
				interactive: func(io.Reader) bool { return test.interactive },
				lookupEnv: func(key string) string {
					if test.ssh && key == "SSH_CONNECTION" {
						return "192.0.2.10 44200 192.0.2.11 22"
					}
					return ""
				},
				approvalNow: func() time.Time { return now },
				approvalRand: func(n int64) int64 {
					jitterDraws++
					if jitterDraws%2 == 0 {
						return n - 1
					}
					return 0
				},
				approvalTimer: func(delay time.Duration) *time.Timer {
					delays = append(delays, delay)
					now = now.Add(delay)
					return time.NewTimer(0)
				},
				register: func(_ *cobra.Command, input connectRegisterInput) error {
					enrolled = input.organization == "org_example" && input.token == "example-enrollment"
					wantName := firstNonBlankString(test.approvedName, "example-host")
					if input.name != wantName {
						t.Errorf("registered name = %q, want %q", input.name, wantName)
					}
					wantTier := firstNonBlankString(test.wantTier, "sandbox")
					if input.isolationTier != wantTier {
						t.Errorf("registered isolationTier = %q, want %q", input.isolationTier, wantTier)
					}
					return nil
				},
			})
			cmd.SetIn(strings.NewReader(test.answer))
			cmd.SetOut(io.Discard)
			cmd.SetErr(&stderr)
			args := []string{"--url", baseURL, "--no-project"}
			if test.approvedTier == "" {
				args = append(args, "--isolation-tier", "sandbox")
			}
			if test.remote {
				args = append(args, "--remote")
			}
			if test.yes {
				args = append(args, "--yes")
			}
			cmd.SetArgs(args)
			err := cmd.ExecuteContext(t.Context())
			if test.wantError == "" && (err != nil || !enrolled) {
				t.Fatalf("connect: err=%v enrolled=%t", err, enrolled)
			}
			if test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError) || enrolled) {
				t.Fatalf("connect: err=%v enrolled=%t, want %q", err, enrolled, test.wantError)
			}
			if pollCount != len(test.polls) || !slices.Equal(delays, test.delays) {
				t.Errorf("polled %d times with delays %v, want %d polls and delays %v", pollCount, delays, len(test.polls), test.delays)
			}
			asked := strings.Contains(stderr.String(), "Is your browser on a different computer than this one? [y/N]")
			if want := test.ssh && test.interactive && !test.yes; asked != want {
				t.Errorf("prompt shown: %t, want %t", asked, want)
			}
			if !remote && !strings.Contains(stderr.String(), "stop this and run detent connect --remote") {
				t.Error("loopback instructions did not name the remote option")
			}
			if test.wantLifetime != "" {
				for _, text := range []string{verify + "\n", device.UserCode, "This code expires in " + test.wantLifetime + "."} {
					if !strings.Contains(stderr.String(), text) {
						t.Errorf("device instructions missing %q", text)
					}
				}
				if device.VerificationURIComplete == "" {
					if strings.Contains(stderr.String(), "Link with the code filled in:") {
						t.Error("device instructions included an unavailable prefilled link")
					}
				} else if !strings.Contains(stderr.String(), device.VerificationURIComplete+"\n") {
					t.Error("device instructions omitted the prefilled link")
				}
				if strings.Contains(stderr.String(), device.DeviceCode) {
					t.Error("device secret was printed")
				}
			}
		})
	}
}

type connectDeviceTransport func(*http.Request) (*http.Response, error)

func (t connectDeviceTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return t(request)
}
