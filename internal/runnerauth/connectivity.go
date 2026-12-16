package runnerauth

import (
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	ConnectivityClassificationHub          = "hub"
	ConnectivityClassificationRouteToHub   = "route_to_hub"
	ConnectivityClassificationLocalNetwork = "local_network"
	ConnectivityClassificationUnknown      = "unknown"
)

const (
	ConnectivityPhaseDNS           = "dns"
	ConnectivityPhaseConnect       = "connect"
	ConnectivityPhaseTLS           = "tls"
	ConnectivityPhaseWriteRequest  = "write_request"
	ConnectivityPhaseWaitFirstByte = "wait_first_byte"
	ConnectivityPhaseReadBody      = "read_body"
	ConnectivityPhaseUnknown       = "unknown"
)

type ConnectivityPhaseCounts struct {
	DNS           int `json:"dns"`
	Connect       int `json:"connect"`
	TLS           int `json:"tls"`
	WriteRequest  int `json:"write_request"`
	WaitFirstByte int `json:"wait_first_byte"`
	ReadBody      int `json:"read_body"`
	Unknown       int `json:"unknown"`
}

func (c ConnectivityPhaseCounts) Valid() bool {
	return c.DNS >= 0 && c.Connect >= 0 && c.TLS >= 0 && c.WriteRequest >= 0 && c.WaitFirstByte >= 0 && c.ReadBody >= 0 && c.Unknown >= 0
}

func (c ConnectivityPhaseCounts) Total() int {
	return c.DNS + c.Connect + c.TLS + c.WriteRequest + c.WaitFirstByte + c.ReadBody + c.Unknown
}

func (c *ConnectivityPhaseCounts) Increment(phase string) {
	switch phase {
	case ConnectivityPhaseDNS:
		c.DNS++
	case ConnectivityPhaseConnect:
		c.Connect++
	case ConnectivityPhaseTLS:
		c.TLS++
	case ConnectivityPhaseWriteRequest:
		c.WriteRequest++
	case ConnectivityPhaseWaitFirstByte:
		c.WaitFirstByte++
	case ConnectivityPhaseReadBody:
		c.ReadBody++
	default:
		c.Unknown++
	}
}

type ConnectivitySummary struct {
	RecentFailureCount int                     `json:"recent_failure_count"`
	LongestStallMS     int64                   `json:"longest_stall_ms"`
	LastClassification string                  `json:"last_classification,omitempty"`
	LastFailurePhase   string                  `json:"last_failure_phase,omitempty"`
	LastFailureAt      time.Time               `json:"last_failure_at,omitempty"`
	LastRequestID      string                  `json:"last_request_id,omitempty"`
	PhaseCounts        ConnectivityPhaseCounts `json:"phase_counts"`
}

func (s ConnectivitySummary) Empty() bool {
	return s.RecentFailureCount == 0 && s.LongestStallMS == 0 && s.LastClassification == "" && s.LastFailurePhase == "" && s.LastFailureAt.IsZero() && s.LastRequestID == "" && s.PhaseCounts.Total() == 0
}

func (s ConnectivitySummary) Validate() error {
	if s.RecentFailureCount < 0 || s.RecentFailureCount > 100000 {
		return errors.New("connectivity recent failure count is out of range")
	}
	if s.LongestStallMS < 0 || s.LongestStallMS > int64(24*time.Hour/time.Millisecond) {
		return errors.New("connectivity longest stall is out of range")
	}
	if !s.PhaseCounts.Valid() {
		return errors.New("connectivity phase counts must be nonnegative")
	}
	if s.LastClassification != "" && !slices.Contains([]string{
		ConnectivityClassificationHub,
		ConnectivityClassificationRouteToHub,
		ConnectivityClassificationLocalNetwork,
		ConnectivityClassificationUnknown,
	}, s.LastClassification) {
		return errors.New("connectivity classification is invalid")
	}
	if s.LastFailurePhase != "" && !slices.Contains([]string{
		ConnectivityPhaseDNS,
		ConnectivityPhaseConnect,
		ConnectivityPhaseTLS,
		ConnectivityPhaseWriteRequest,
		ConnectivityPhaseWaitFirstByte,
		ConnectivityPhaseReadBody,
		ConnectivityPhaseUnknown,
	}, s.LastFailurePhase) {
		return errors.New("connectivity failure phase is invalid")
	}
	if len(s.LastRequestID) > 64 || strings.ContainsAny(s.LastRequestID, "\x00\r\n") {
		return errors.New("connectivity request id is invalid")
	}
	return nil
}

func IsHubConnectivityFailureMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" || strings.Contains(lower, "hub request failed with status ") {
		return false
	}
	for _, needle := range []string{
		"hub request timed out",
		"hub request failed after ",
		"client.timeout exceeded",
		"i/o timeout",
		"tls handshake timeout",
		"connection reset by peer",
		"connection refused",
		"no such host",
		"unexpected eof",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func IsHubConnectivityError(err error) bool {
	if err == nil {
		return false
	}
	return IsHubConnectivityFailureMessage(err.Error())
}
