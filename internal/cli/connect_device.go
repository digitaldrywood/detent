package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
)

var errConnectDeviceExpired = errors.New("the sign-in code expired. Run detent connect --remote again")

const maxConnectDeviceLifetime = 30 * time.Minute

func connectOAuthDeviceLogin(ctx context.Context, client *http.Client, baseURL, runnerName, isolationTier, isolationNote string, now func() time.Time, newTimer func(time.Duration) *time.Timer, randN func(int64) int64, out io.Writer) (oauth.TokenResponse, error) {
	base, err := url.Parse(baseURL)
	if err != nil || !validConnectDeviceURL(base) {
		return oauth.TokenResponse{}, errors.New("remote sign-in requires an HTTPS Detent Cloud URL")
	}
	deviceClient := *client
	deviceClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client = &deviceClient

	metadata, err := discoverConnectDevice(ctx, client, baseURL)
	if err != nil {
		return oauth.TokenResponse{}, err
	}
	for _, endpoint := range []string{metadata.Authorization, metadata.Token} {
		parsed, err := url.Parse(endpoint)
		if err != nil || !validConnectDeviceURL(parsed) || parsed.Scheme != base.Scheme || parsed.Host != base.Host {
			return oauth.TokenResponse{}, errors.New("invalid device sign-in endpoint from Detent Cloud")
		}
	}
	registered, err := registerConnectOAuthClient(ctx, client, baseURL, runnerName, "http://127.0.0.1/callback", oauth.DeviceGrantType)
	if err != nil {
		return oauth.TokenResponse{}, err
	}
	form := url.Values{
		"client_id":                        {registered.ID},
		"resource":                         {baseURL + "/cli"},
		"scope":                            {oauth.ScopeCLI},
		"runner_scope":                     {"choose"},
		oauth.RunnerNameEditParameter:      {"true"},
		oauth.RunnerIsolationTierParameter: {isolationTier},
	}
	if isolationNote != "" {
		form.Set(oauth.RunnerIsolationNoteParameter, isolationNote)
	}
	var device oauth.DeviceAuthorization
	status, err := connectDeviceRequest(ctx, client, metadata.Authorization, form, &device, nil)
	if err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("start remote sign-in: %w", err)
	}
	if status != http.StatusOK {
		return oauth.TokenResponse{}, fmt.Errorf("start remote sign-in: HTTP %d", status)
	}
	if device.DeviceCode == "" || device.UserCode == "" || device.ExpiresIn <= 0 || device.ExpiresIn > int(maxConnectDeviceLifetime/time.Second) || device.Interval < 0 {
		return oauth.TokenResponse{}, errors.New("invalid device sign-in response from Detent Cloud")
	}
	verificationLinks := []string{device.VerificationURI}
	if device.VerificationURIComplete != "" {
		verificationLinks = append(verificationLinks, device.VerificationURIComplete)
	}
	for _, verification := range verificationLinks {
		parsed, err := url.Parse(verification)
		if err != nil || !validConnectDeviceURL(parsed) || parsed.Scheme != base.Scheme || parsed.Host != base.Host {
			return oauth.TokenResponse{}, errors.New("invalid verification link from Detent Cloud")
		}
	}
	if now == nil {
		now = time.Now
	}
	if newTimer == nil {
		newTimer = time.NewTimer
	}
	if randN == nil {
		randN = rand.Int64N
	}
	lifetime := time.Duration(device.ExpiresIn) * time.Second
	deadline := now().Add(lifetime)
	pollCtx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()
	if err := printConnectDeviceInstructions(out, device); err != nil {
		return oauth.TokenResponse{}, fmt.Errorf("print device sign-in instructions: %w", err)
	}
	form = url.Values{"grant_type": {oauth.DeviceGrantType}, "client_id": {registered.ID}, "device_code": {device.DeviceCode}}
	interval := time.Duration(min(device.Interval, device.ExpiresIn)) * time.Second
	if interval == 0 {
		interval = oauth.DevicePollInterval
	}
	for {
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return oauth.TokenResponse{}, errConnectDeviceExpired
		}
		delay := interval + time.Duration(1+randN(int64(interval/5)))
		timer := newTimer(min(remaining, delay))
		select {
		case <-timer.C:
		case <-pollCtx.Done():
		}
		timer.Stop()
		if err := ctx.Err(); err != nil {
			return oauth.TokenResponse{}, err
		}
		if pollCtx.Err() != nil || delay >= remaining || !deadline.After(now()) {
			return oauth.TokenResponse{}, errConnectDeviceExpired
		}
		var response oauth.TokenResponse
		var problem struct {
			Error string `json:"error"`
		}
		status, err := connectDeviceRequest(pollCtx, client, metadata.Token, form, &response, &problem)
		if err != nil {
			if ctx.Err() != nil {
				return oauth.TokenResponse{}, ctx.Err()
			}
			if pollCtx.Err() != nil {
				return oauth.TokenResponse{}, errConnectDeviceExpired
			}
			var networkError net.Error
			if errors.As(err, &networkError) && networkError.Timeout() {
				interval = min(2*interval, lifetime)
				continue
			}
			return oauth.TokenResponse{}, fmt.Errorf("poll device approval: %w", err)
		}
		if status == http.StatusOK {
			if response.AccessToken == "" {
				return oauth.TokenResponse{}, errors.New("missing access token in the Detent Cloud response")
			}
			if response.RunnerScope == "" {
				return oauth.TokenResponse{}, errors.New("missing approved project scope in the Detent Cloud response. Run detent connect --remote again")
			}
			return response, nil
		}
		switch problem.Error {
		case "authorization_pending":
		case "slow_down":
			interval += oauth.DevicePollInterval
		case "access_denied":
			return oauth.TokenResponse{}, errors.New("sign-in was denied in the browser")
		case "expired_token":
			return oauth.TokenResponse{}, errConnectDeviceExpired
		default:
			return oauth.TokenResponse{}, fmt.Errorf("poll device approval: HTTP %d", status)
		}
	}
}

func printConnectDeviceInstructions(out io.Writer, device oauth.DeviceAuthorization) error {
	instructions := fmt.Sprintf("\nOpen this link in your browser:\n%s\n\nEnter this code: %s\n", device.VerificationURI, device.UserCode)
	if device.VerificationURIComplete != "" {
		instructions += fmt.Sprintf("\nLink with the code filled in:\n%s\n", device.VerificationURIComplete)
	}
	amount, unit := device.ExpiresIn, "second"
	if amount%60 == 0 {
		amount, unit = amount/60, "minute"
	}
	if amount != 1 {
		unit += "s"
	}
	_, err := fmt.Fprintf(out, "%s\nThis code expires in %d %s. Keep this command running while you approve.\n\nWaiting for approval...\n", instructions, amount, unit)
	return err
}

type connectDeviceMetadata struct {
	Authorization string `json:"device_authorization_endpoint"`
	Token         string `json:"token_endpoint"`
}

func discoverConnectDevice(ctx context.Context, client *http.Client, baseURL string) (connectDeviceMetadata, error) {
	var metadata connectDeviceMetadata
	status, err := connectDeviceRequest(ctx, client, baseURL+"/.well-known/oauth-authorization-server", nil, &metadata, nil)
	if status == http.StatusNotFound || status == http.StatusOK && err == nil && metadata.Authorization == "" {
		return metadata, errors.New("this server does not support remote sign-in. Use detent connect with a browser on this computer")
	}
	if err != nil {
		return metadata, fmt.Errorf("discover device sign-in: %w", err)
	}
	if status != http.StatusOK {
		return metadata, fmt.Errorf("discover device sign-in: HTTP %d", status)
	}
	return metadata, nil
}

func validConnectDeviceURL(target *url.URL) bool {
	if target.Host == "" || target.User != nil || target.Fragment != "" || target.Opaque != "" {
		return false
	}
	switch target.Scheme {
	case "https":
		return true
	case "http":
		host := target.Hostname()
		ip := net.ParseIP(host)
		return host == "localhost" || ip != nil && ip.IsLoopback()
	default:
		return false
	}
}

func connectDeviceRequest(ctx context.Context, client *http.Client, endpoint string, form url.Values, response, problem any) (int, error) {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, err
	}
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	result, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = result.Body.Close() }()
	var decode any
	if result.StatusCode == http.StatusOK {
		decode = response
	} else {
		decode = problem
	}
	if decode == nil {
		return result.StatusCode, nil
	}
	err = json.NewDecoder(io.LimitReader(result.Body, 64<<10)).Decode(decode)
	return result.StatusCode, err
}
