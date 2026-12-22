package healthnotify

import "time"

type Failure struct {
	EventID       string     `json:"event_id"`
	Identity      string     `json:"identity"`
	Scope         string     `json:"scope"`
	ProjectID     string     `json:"project_id,omitempty"`
	Transition    string     `json:"transition"`
	Attempts      int        `json:"attempts"`
	MaxAttempts   int        `json:"max_attempts"`
	LastError     string     `json:"last_error"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	FailedAt      *time.Time `json:"failed_at,omitempty"`
}
