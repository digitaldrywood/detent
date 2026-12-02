package progresscheck

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const (
	ToolLoopWindow      = 64
	toolLoopSteerAt     = 3
	toolLoopStopAt      = 6
	maxFingerprintBytes = 1 << 20
)

type ToolExperiment struct {
	Tool         string
	Arguments    json.RawMessage
	WorkspaceDir string
	Status       string
	ExitCode     *int
	Result       json.RawMessage
}

func (e ToolExperiment) Fingerprint() string {
	if e.Tool == "" || e.Status == "" || len(e.Arguments)+len(e.Result) > maxFingerprintBytes {
		return ""
	}
	var ok bool
	if e.Arguments, ok = canonicalToolJSON(e.Arguments); !ok {
		return ""
	}
	if e.Result, ok = canonicalToolJSON(e.Result); !ok {
		return ""
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func canonicalToolJSON(raw json.RawMessage) (json.RawMessage, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	encoded, err := json.Marshal(value)
	return encoded, err == nil
}

type ToolLoopAction string

const (
	ToolLoopSteer ToolLoopAction = "steer"
	ToolLoopStop  ToolLoopAction = "stop"
)

type ToolLoopEvidence struct {
	Action      ToolLoopAction `json:"action"`
	Fingerprint string         `json:"fingerprint"`
	Period      int            `json:"period"`
	Repeats     int            `json:"repeats"`
}

type NoProgressError struct {
	Evidence ToolLoopEvidence
}

func (e *NoProgressError) Error() string {
	return fmt.Sprintf("provider stopped after %d unchanged repetitions of a %d-call tool sequence", e.Evidence.Repeats, e.Evidence.Period)
}

type toolDecision struct {
	fingerprint string
	sequence    uint64
}

type toolSteer struct {
	fingerprint  string
	period       int
	sentAt       uint64
	acknowledged uint64
}

type ToolLoop struct {
	history []toolDecision
	steer   toolSteer
}

func (l *ToolLoop) Observe(sequence uint64, fingerprint string) ToolLoopEvidence {
	if sequence == 0 || len(l.history) > 0 && sequence <= l.history[len(l.history)-1].sequence {
		return ToolLoopEvidence{}
	}
	if period := l.steer.period; period != 0 && l.history[len(l.history)-period].fingerprint != fingerprint {
		l.steer = toolSteer{}
	}
	if len(l.history) == ToolLoopWindow {
		if l.steer.acknowledged == 0 && l.steer.sentAt == l.history[0].sequence {
			l.steer = toolSteer{}
		}
		copy(l.history, l.history[1:])
		l.history = l.history[:ToolLoopWindow-1]
	}
	l.history = append(l.history, toolDecision{fingerprint: fingerprint, sequence: sequence})
	return l.Evidence()
}

func (l *ToolLoop) Evidence() ToolLoopEvidence {
	if period := l.steer.period; period != 0 {
		repeats := l.repeatedSuffix(period)
		if repeats >= toolLoopStopAt && l.steer.acknowledged != 0 && l.history[len(l.history)-toolLoopSteerAt*period].sequence > l.steer.acknowledged {
			return ToolLoopEvidence{Action: ToolLoopStop, Fingerprint: l.steer.fingerprint, Period: period, Repeats: repeats}
		}
		return ToolLoopEvidence{}
	}
	for period := 1; period <= 4; period++ {
		if repeats := l.repeatedSuffix(period); repeats >= toolLoopSteerAt {
			return ToolLoopEvidence{Action: ToolLoopSteer, Fingerprint: l.cycleKey(period), Period: period, Repeats: repeats}
		}
	}
	return ToolLoopEvidence{}
}

func (l *ToolLoop) SteerSent(evidence ToolLoopEvidence) {
	l.steer = toolSteer{fingerprint: evidence.Fingerprint, period: evidence.Period, sentAt: l.history[len(l.history)-1].sequence}
}

func (l *ToolLoop) Acknowledge(fingerprint string, lastStarted uint64) {
	if l.steer.fingerprint == fingerprint {
		l.steer.acknowledged = lastStarted
	}
}

func (l *ToolLoop) repeatedSuffix(period int) int {
	end := len(l.history)
	if end < period {
		return 0
	}
	cycle := l.history[end-period:]
	for _, decision := range cycle {
		if decision.fingerprint == "" {
			return 0
		}
	}
	for start := end - period; start >= 0; start -= period {
		if !slices.EqualFunc(cycle, l.history[start:start+period], func(a, b toolDecision) bool {
			return a.fingerprint == b.fingerprint
		}) {
			return (end - start - period) / period
		}
	}
	return end / period
}

func (l *ToolLoop) cycleKey(period int) string {
	cycle := l.history[len(l.history)-period:]
	var key string
	for start := range cycle {
		var rotation strings.Builder
		for offset := range cycle {
			rotation.WriteString(cycle[(start+offset)%period].fingerprint)
			rotation.WriteByte(0)
		}
		candidate := rotation.String()
		if key == "" || candidate < key {
			key = candidate
		}
	}
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}
