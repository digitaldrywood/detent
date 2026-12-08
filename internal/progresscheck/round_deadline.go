package progresscheck

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/sessiontimeout"
)

var ErrRoundVerdictRejected = errors.New("round verdict publication rejected")

type RoundDeadlines struct {
	attempts int
	source   string
	recent   []string
	current  string
}

func (d *RoundDeadlines) Observe(phase string, timeout *sessiontimeout.Error) {
	if timeout != nil {
		d.current = phase + ": " + timeout.Error()
	}
}

func (d *RoundDeadlines) Evidence() string {
	return strings.TrimSpace(strings.Join(d.recent, "\n") + "\n" + d.current)
}

func (d *RoundDeadlines) Continue(ctx, sessionCtx context.Context, timeout *sessiontimeout.Error, diagnosis string, validate func(context.Context) error, retryDelay func(int) time.Duration) error {
	if timeout != nil {
		if err := d.Wait(sessionCtx, retryDelay); err != nil {
			return err
		}
	}
	if err := validate(ctx); err != nil {
		return err
	}
	d.current = ""
	d.recent = append(d.recent, diagnosis)
	if len(d.recent) > 6 {
		d.recent = d.recent[1:]
	}
	return nil
}

func (d *RoundDeadlines) WaitForSource(ctx context.Context, tree string, retryDelay func(int) time.Duration) error {
	if tree != "" {
		if d.source != "" && d.source != tree {
			d.attempts = 0
		}
		d.source = tree
	}
	return d.Wait(ctx, retryDelay)
}

func (d *RoundDeadlines) Wait(ctx context.Context, retryDelay func(int) time.Duration) error {
	d.attempts++
	timer := time.NewTimer(retryDelay(d.attempts))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return ctx.Err()
	}
}

func AwaitRoundAuthority(ctx context.Context, verify func(context.Context) error, retry func(error) error) error {
	for {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		err := verify(ctx)
		if err == nil || retry == nil {
			return err
		}
		if stop := retry(err); stop != nil {
			return errors.Join(err, stop)
		}
	}
}

func RunRound(ctx context.Context, verify func(context.Context) error, publish func(context.Context, RoundInput) error, assess func(context.Context) (RoundAssessment, RoundInput, error)) (RoundAssessment, error) {
	bounded, cancel := context.WithTimeout(ctx, MaxDuration)
	defer cancel()
	if verify != nil {
		if err := verify(bounded); err != nil {
			return RoundAssessment{}, err
		}
	}
	assessment, input, err := assess(bounded)
	if err != nil {
		return RoundAssessment{}, err
	}
	if err := publish(bounded, input); err != nil {
		return RoundAssessment{}, fmt.Errorf("publish round verdict: %w", err)
	}
	return assessment, nil
}

func ProviderRoundOutcome(err, legacyDeadline, sessionDeadline error, assessment string) string {
	var timeout *sessiontimeout.Error
	var outcome string
	switch {
	case errors.Is(err, sessionDeadline):
		outcome = "session_duration_exceeded"
	case errors.As(err, &timeout):
		outcome = string(timeout.Kind)
	case errors.Is(err, legacyDeadline):
		outcome = "turn_review_deadline"
	default:
		return ""
	}
	if assessment == "" {
		return outcome
	}
	return outcome + ": " + assessment
}
