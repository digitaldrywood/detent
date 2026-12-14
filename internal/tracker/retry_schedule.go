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
