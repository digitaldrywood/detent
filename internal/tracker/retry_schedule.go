package tracker

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"strings"
	"time"
)

const (
	DefaultFailureRetryBaseDelay = 10 * time.Second
	DefaultMaxRetryBackoff       = 5 * time.Minute
	IssueWideRetryRunnerID       = "*"
)

func FailureRetryDelay(attempt int, base, ceiling time.Duration) time.Duration {
	if base <= 0 {
		base = DefaultFailureRetryBaseDelay
	}
	if ceiling <= 0 {
		ceiling = DefaultMaxRetryBackoff
	}
	if attempt < 1 {
		attempt = 1
	}
	delay := base
	for range attempt - 1 {
		if delay >= ceiling || delay > ceiling/2 {
			return ceiling
		}
		delay *= 2
	}
	return min(delay, ceiling)
}

func JitteredFailureRetryDelay(delay time.Duration, jitter func(maxOffset time.Duration) time.Duration) time.Duration {
	if delay <= 0 {
		return delay
	}
	maxOffset := delay / 8
	if maxOffset <= 0 {
		return delay
	}
	if jitter != nil {
		offset := jitter(maxOffset)
		if offset < 0 {
			offset = 0
		}
		if offset > maxOffset {
			offset = maxOffset
		}
		return delay - offset
	}
	offset, err := rand.Int(rand.Reader, big.NewInt(int64(maxOffset)+1))
	if err == nil {
		return delay - time.Duration(offset.Int64())
	}
	return delay
}

func PreProviderFailureSignature(failure *NativeTerminalFailure) string {
	if failure == nil || strings.TrimSpace(failure.Stage) != "pre_provider" {
		return ""
	}
	class := strings.ToLower(strings.TrimSpace(failure.ErrorClass))
	if class == "lease_released" {
		return ""
	}
	if class != "" {
		sig := "pre_provider:" + class
		if len(sig) > 256 {
			sig = sig[:256]
		}
		return sig
	}
	msg := strings.TrimSpace(failure.Error)
	if msg == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(msg))
	return "pre_provider:error:" + hex.EncodeToString(sum[:16])
}

func isInstanceScopedFailure(failure *NativeTerminalFailure) bool {
	if failure == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(failure.Attribution), "instance") {
		return true
	}
	if failure.Decision != nil && strings.EqualFold(strings.TrimSpace(failure.Decision.Outcome), "instance") {
		return true
	}
	return failure.InfrastructureDecision() != nil
}

func MachineFailureRetryTarget(failure *NativeTerminalFailure, runnerID string) (string, string) {
	if failure == nil {
		return "", ""
	}
	stage := strings.ToLower(strings.TrimSpace(failure.Stage))
	class := strings.ToLower(strings.TrimSpace(failure.ErrorClass))
	if class == "lease_released" || class == "lane_revoked" || class == "cancelled" {
		return "", ""
	}
	if stage == "pre_provider" {
		runnerID = strings.TrimSpace(runnerID)
		if runnerID == "" {
			return "", ""
		}
		sig := PreProviderFailureSignature(failure)
		if sig == "" {
			return "", ""
		}
		return sig, runnerID
	}
	prefix := stage
	if prefix == "" {
		prefix = "attempt"
	}
	detail := class
	if detail == "" {
		detail = strings.ToLower(strings.TrimSpace(failure.ProviderCode))
	}
	if detail == "" {
		msg := strings.TrimSpace(failure.Error)
		if msg != "" {
			sum := sha256.Sum256([]byte(msg))
			detail = "error:" + hex.EncodeToString(sum[:16])
		} else if stage != "" {
			detail = "failed"
		} else {
			return "", ""
		}
	}
	sig := prefix + ":" + detail
	if len(sig) > 256 {
		sig = sig[:256]
	}
	if isInstanceScopedFailure(failure) {
		runnerID = strings.TrimSpace(runnerID)
		if runnerID == "" {
			return "", ""
		}
		return sig, runnerID
	}
	return sig, IssueWideRetryRunnerID
}
