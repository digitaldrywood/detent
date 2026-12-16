package cli

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	hubclientapi "github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const connectivityControlURLEnv = "DETENT_CONNECTIVITY_CONTROL_URL"

type doctorHubConnectivityDiagnostic struct {
	URL                string                              `json:"url"`
	Reachable          bool                                `json:"reachable"`
	StatusCode         int                                 `json:"status_code,omitempty"`
	RequestID          string                              `json:"request_id,omitempty"`
	Phase              string                              `json:"phase,omitempty"`
	Classification     string                              `json:"classification,omitempty"`
	DNSMS              int64                               `json:"dns_ms,omitempty"`
	ConnectMS          int64                               `json:"connect_ms,omitempty"`
	TLSMS              int64                               `json:"tls_ms,omitempty"`
	WriteRequestMS     int64                               `json:"write_request_ms,omitempty"`
	FirstByteMS        int64                               `json:"first_byte_ms,omitempty"`
	TotalMS            int64                               `json:"total_ms"`
	RecentFailureCount int                                 `json:"recent_failure_count,omitempty"`
	LongestStallMS     int64                               `json:"longest_stall_ms,omitempty"`
	PhaseCounts        *runnerauth.ConnectivityPhaseCounts `json:"phase_counts,omitempty"`
}

func runnerConnectivityProbeConfig(lookupEnv func(string) string) hubclientapi.ConnectivityProbeConfig {
	controlURL := hubclientapi.DefaultConnectivityControlURL
	if lookupEnv != nil {
		if raw := strings.TrimSpace(lookupEnv(connectivityControlURLEnv)); raw != "" {
			controlURL = raw
		}
	}
	return hubclientapi.ConnectivityProbeConfig{
		ControlURL: controlURL,
	}
}

func checkDoctorHubConnectivity(ctx context.Context, cfg globalconfig.Config, deps doctorDeps) doctorCheck {
	if !cfg.Client.Configured() {
		return doctorCheck{Name: "Hub connectivity", Status: doctorOK, Detail: "no Hub URL configured"}
	}
	var result hubclientapi.ConnectivityProbeResult
	var summary *runnerauth.ConnectivitySummary
	if deps.hubConnectivityProbe != nil {
		result, summary = deps.hubConnectivityProbe(ctx, cfg)
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		probeCfg := runnerConnectivityProbeConfig(deps.lookupEnv)
		probeCfg.Timeout = 4 * time.Second
		client, err := hubclientapi.New(hubclientapi.Config{
			URL:               cfg.Client.URL,
			TokenSource:       func() string { return "doctor-probe" },
			HTTPClient:        &http.Client{Timeout: 4 * time.Second},
			ConnectivityProbe: probeCfg,
		})
		if err != nil {
			return doctorCheck{
				Name:   "Hub connectivity",
				Status: doctorFail,
				Detail: fmt.Sprintf("invalid Hub URL configuration: %v", err),
				Hint:   "Check client.hub_url in global.yaml.",
			}
		}
		result = client.ProbeConnectivity(probeCtx)
		summary = client.ConnectivitySummary()
	}

	diag := &doctorHubConnectivityDiagnostic{
		URL:            cfg.Client.URL,
		Reachable:      result.Reachable,
		StatusCode:     result.StatusCode,
		RequestID:      result.Timings.RequestID,
		Phase:          result.Timings.Phase,
		Classification: result.Classification,
		DNSMS:          result.Timings.DNS.Milliseconds(),
		ConnectMS:      result.Timings.Connect.Milliseconds(),
		TLSMS:          result.Timings.TLS.Milliseconds(),
		WriteRequestMS: result.Timings.WriteRequest.Milliseconds(),
		FirstByteMS:    result.Timings.FirstByte.Milliseconds(),
		TotalMS:        result.Timings.Total.Milliseconds(),
	}
	if summary != nil && !summary.Empty() {
		diag.RecentFailureCount = summary.RecentFailureCount
		diag.LongestStallMS = summary.LongestStallMS
		counts := summary.PhaseCounts
		diag.PhaseCounts = &counts
		if diag.Classification == "" {
			diag.Classification = summary.LastClassification
		}
		if diag.Phase == "" {
			diag.Phase = summary.LastFailurePhase
		}
		if diag.RequestID == "" {
			diag.RequestID = summary.LastRequestID
		}
	}

	if !result.Reachable {
		classification := diag.Classification
		if classification == "" {
			classification = runnerauth.ConnectivityClassificationUnknown
		}
		detail := fmt.Sprintf(
			"Hub unreachable after %dms at phase=%s (classification=%s",
			diag.TotalMS,
			diag.Phase,
			classification,
		)
		if diag.RequestID != "" {
			detail += ", request_id=" + diag.RequestID
		}
		detail += ")"
		if summary != nil && summary.RecentFailureCount > 0 {
			detail += " | " + formatConnectivitySummaryDetail(summary)
		}
		return doctorCheck{
			Name:            "Hub connectivity",
			Status:          doctorFail,
			Detail:          detail,
			Hint:            connectivityClassificationHint(classification),
			HubConnectivity: diag,
		}
	}

	detail := fmt.Sprintf(
		"Hub reachable in %dms (dns=%dms connect=%dms tls=%dms first_byte=%dms",
		diag.TotalMS,
		diag.DNSMS,
		diag.ConnectMS,
		diag.TLSMS,
		diag.FirstByteMS,
	)
	if diag.RequestID != "" {
		detail += ", request_id=" + diag.RequestID
	}
	detail += ")"
	status := doctorOK
	hint := ""
	if summary != nil && summary.RecentFailureCount > 0 {
		status = doctorWarn
		detail += " | " + formatConnectivitySummaryDetail(summary)
		hint = connectivityClassificationHint(summary.LastClassification)
	}
	return doctorCheck{
		Name:            "Hub connectivity",
		Status:          status,
		Detail:          detail,
		Hint:            hint,
		HubConnectivity: diag,
	}
}

func formatConnectivitySummaryDetail(summary *runnerauth.ConnectivitySummary) string {
	parts := []string{
		fmt.Sprintf("recent failures=%d", summary.RecentFailureCount),
		fmt.Sprintf("longest stall=%dms", summary.LongestStallMS),
	}
	if summary.LastClassification != "" {
		parts = append(parts, "classification="+summary.LastClassification)
	}
	if phases := formatConnectivityPhaseCounts(summary.PhaseCounts); phases != "" {
		parts = append(parts, "phases: "+phases)
	}
	return strings.Join(parts, ", ")
}

func formatConnectivityPhaseCounts(counts runnerauth.ConnectivityPhaseCounts) string {
	var parts []string
	add := func(name string, count int) {
		if count > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", name, count))
		}
	}
	add(runnerauth.ConnectivityPhaseDNS, counts.DNS)
	add(runnerauth.ConnectivityPhaseConnect, counts.Connect)
	add(runnerauth.ConnectivityPhaseTLS, counts.TLS)
	add(runnerauth.ConnectivityPhaseWriteRequest, counts.WriteRequest)
	add(runnerauth.ConnectivityPhaseWaitFirstByte, counts.WaitFirstByte)
	add(runnerauth.ConnectivityPhaseReadBody, counts.ReadBody)
	add(runnerauth.ConnectivityPhaseUnknown, counts.Unknown)
	return strings.Join(parts, " ")
}

func connectivityClassificationHint(classification string) string {
	switch classification {
	case runnerauth.ConnectivityClassificationLocalNetwork:
		return "Both the Hub and control host failed; check this host's local network, DNS resolver, or outbound internet access."
	case runnerauth.ConnectivityClassificationRouteToHub:
		return "The control host is reachable but the route to the Hub failed or stalled; check VPN, firewall, proxy, or ISP path to the Hub."
	case runnerauth.ConnectivityClassificationHub:
		return "The Hub accepted the connection but failed or timed out responding; inspect Hub and ingress logs using the reported request_id."
	default:
		return "Check network reachability to the Hub and inspect Hub logs using the reported request_id."
	}
}
