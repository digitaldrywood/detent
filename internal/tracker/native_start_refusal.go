package tracker

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	StartRefusalStageAdmission        = "admission"
	StartRefusalStageDispatch         = "dispatch"
	StartRefusalStageProviderStart    = "provider_start"
	StartRefusalStageWorkAttemptStart = "work_attempt_start"
	StartRefusalStageStartTransition  = "start_transition"
	StartRefusalStageWorkspace        = "workspace"
)

const MaxStartRefusalSignatureBytes = 128

var validStartRefusalStages = []string{
	StartRefusalStageAdmission,
	StartRefusalStageDispatch,
	StartRefusalStageProviderStart,
	StartRefusalStageWorkAttemptStart,
	StartRefusalStageStartTransition,
	StartRefusalStageWorkspace,
}

type NativePreStartRefusal struct {
	Stage     string    `json:"stage"`
	Signature string    `json:"signature"`
	RefusedAt time.Time `json:"refused_at,omitempty"`
}

type NativeStartRefusalReceipt struct {
	Reservation LeaseID          `json:"reservation"`
	RunnerID    string           `json:"runner_id"`
	WorkItemID  NativeWorkItemID `json:"work_item_id"`
	Generation  FencingToken     `json:"generation,string"`
	Stage       string           `json:"stage"`
	Signature   string           `json:"signature"`
	RefusedAt   time.Time        `json:"refused_at"`
	EvidenceID  string           `json:"evidence_id"`
}

func NormalizeStartRefusal(refusal NativePreStartRefusal) (NativePreStartRefusal, error) {
	stage := strings.ToLower(strings.TrimSpace(refusal.Stage))
	if !slices.Contains(validStartRefusalStages, stage) {
		return NativePreStartRefusal{}, errors.New("pre-start refusal stage is invalid")
	}
	signature, err := NormalizeStartRefusalSignature(refusal.Signature)
	if err != nil {
		return NativePreStartRefusal{}, err
	}
	refusedAt := refusal.RefusedAt
	if !refusedAt.IsZero() {
		refusedAt = refusedAt.UTC()
	}
	return NativePreStartRefusal{
		Stage:     stage,
		Signature: signature,
		RefusedAt: refusedAt,
	}, nil
}

func NormalizeStartRefusalSignature(value string) (string, error) {
	signature := strings.ToLower(strings.TrimSpace(value))
	if signature == "" || len(signature) > MaxStartRefusalSignatureBytes {
		return "", errors.New("pre-start refusal signature is invalid")
	}
	for i := 0; i < len(signature); i++ {
		c := signature[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !alnum {
			return "", errors.New("pre-start refusal signature is invalid")
		}
		if !alnum && c != '_' && c != '.' && c != ':' && c != '-' {
			return "", errors.New("pre-start refusal signature is invalid")
		}
	}
	return signature, nil
}

func StartRefusalEvidenceID(org OrganizationID, project ProjectID, lease LeaseID, generation FencingToken) string {
	return fmt.Sprintf("dispatch_refusal:%s:%s:%s:%d", org, project, lease, generation)
}
