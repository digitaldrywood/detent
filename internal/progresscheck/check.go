package progresscheck

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
)

const (
	CompleteStep   = "complete"
	MaxDuration    = 3 * time.Minute
	MaxAttempts    = 12
	MaxReceipts    = 24
	MaxComments    = 24
	MaxInputBytes  = 64 << 10
	MaxOutputBytes = 8 << 10
)

type Outcome string

const (
	Progressing  Outcome = "progressing"
	Reroute      Outcome = "reroute"
	SystemDefect Outcome = "system_defect"
)

type Attempt struct {
	LandingRefusal      string `json:"landing_refusal,omitempty"`
	FinalizationChanged *bool  `json:"finalization_changed,omitempty"`
	WorkProduct         bool   `json:"work_product,omitempty"`
	Disposition         string `json:"disposition,omitempty"`
	ReasonCode          string `json:"reason_code,omitempty"`
	RefusalKind         string `json:"refusal_kind,omitempty"`
	RefusalBaseSHA      string `json:"refusal_base_sha,omitempty"`
	RefusalHeadSHA      string `json:"refusal_head_sha,omitempty"`
	ID                  string `json:"id"`
	Step                string `json:"step"`
	Outcome             string `json:"outcome"`
	Error               string `json:"error"`
	FailureClass        string `json:"failure_class"`
	Attribution         string `json:"attribution"`
	Instance            string `json:"instance"`
	InstanceVersion     string `json:"instance_version,omitempty"`
	SourceSHA           string `json:"source_sha"`
	BaseSHA             string `json:"base_sha"`
	CheckpointSHA       string `json:"checkpoint_sha"`
}

type Receipt struct {
	ID      string `json:"id"`
	Step    string `json:"step"`
	Outcome string `json:"outcome"`
	BaseSHA string `json:"base_sha"`
	HeadSHA string `json:"head_sha"`
	Detail  string `json:"detail,omitempty"`
}

type StartRefusal struct {
	ID         string `json:"id"`
	Stage      string `json:"stage"`
	Signature  string `json:"signature"`
	Instance   string `json:"instance,omitempty"`
	Generation int64  `json:"generation,omitempty"`
}

type Comment struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Human    bool   `json:"human"`
	Body     string `json:"body"`
}

type Request struct {
	Terminal         *TerminalEvidence `json:"terminal,omitempty"`
	EmptyDelta       bool              `json:"empty_delta,omitempty"`
	ProjectID        string            `json:"project_id"`
	IssueID          string            `json:"issue_id"`
	PolicyID         string            `json:"policy_id"`
	EvidenceRevision string            `json:"evidence_revision"`
	SourceSHA        string            `json:"source_sha"`
	BaseSHA          string            `json:"base_sha"`
	Instance         string            `json:"instance"`
	InstanceVersion  string            `json:"instance_version,omitempty"`
	Attempts         []Attempt         `json:"attempts"`
	StartRefusals    []StartRefusal    `json:"start_refusals,omitempty"`
	Receipts         []Receipt         `json:"receipts"`
	Comments         []Comment         `json:"comments"`
	AvailableSteps   []string          `json:"available_steps"`
	Context          string            `json:"context,omitempty"`
}

type EvidenceReference struct {
	ID            string               `json:"id"`
	AttemptID     string               `json:"attempt_id,omitempty"`
	SourceSHA     string               `json:"source_sha,omitempty"`
	SourceReceipt *gate.PipelineTiming `json:"source_receipt,omitempty"`
}

type Decision struct {
	Succeeded         *bool               `json:"succeeded,omitempty"`
	Advancement       string              `json:"advancement,omitempty"`
	Disposition       string              `json:"disposition,omitempty"`
	RetrievedEvidence []EvidenceReference `json:"retrieved_evidence,omitempty"`
	Diagnosis         string              `json:"diagnosis,omitempty"`
	Instruction       string              `json:"instruction,omitempty"`
	Convergence       string              `json:"convergence,omitempty"`
	Outcome           Outcome             `json:"outcome"`
	Step              string              `json:"step,omitempty"`
	Reason            string              `json:"reason"`
	Evidence          []string            `json:"evidence"`
	DefectKey         string              `json:"defect_key,omitempty"`
	DefectTitle       string              `json:"defect_title,omitempty"`
	DefectBody        string              `json:"defect_body,omitempty"`
}

type DefectLink struct {
	OrganizationID string `json:"organization_id,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
	IssueID        string `json:"issue_id,omitempty"`
	URL            string `json:"url,omitempty"`
	Title          string `json:"title,omitempty"`
	Status         string `json:"status,omitempty"`
}

type Record struct {
	AttemptID        string `json:"attempt_id,omitempty"`
	NextStep         string `json:"next_step,omitempty"`
	Disposition      string `json:"disposition,omitempty"`
	RequestID        string
	ProjectID        string
	IssueID          string
	EvidenceRevision string
	Decision         Decision
	CommentID        string
	DefectIssueID    string
	Defect           *DefectLink `json:"defect,omitempty"`
}

func (request Request) NeedsCheck() bool {
	if _, ids := unresolvedRepeatedStartRefusal(request.StartRefusals); len(ids) >= 2 {
		return true
	}
	if len(request.Attempts) == 0 {
		return false
	}
	last := request.Attempts[len(request.Attempts)-1]
	if Failed(last.Outcome) {
		return true
	}
	if last.Outcome == "cancelled" {
		key, ok := last.SetupRefusalKey()
		if !ok {
			return false
		}
		_, ids := unresolvedRepeatedSetupRefusal(request.Attempts, request.Receipts, request.SourceSHA, key)
		return len(ids) >= 2
	}
	if last.Outcome != "success" {
		return true
	}
	if last.Disposition == "blocked" && last.ReasonCode == "source_recovery_required" {
		return true
	}
	if last.FinalizationChanged != nil && !*last.FinalizationChanged {
		return true
	}
	if last.FinalizationChanged == nil && !last.WorkProduct && (last.Step == "code" || last.Step == "rework" || last.Step == "implement") {
		return true
	}
	if last.LandingRefusal == "nothing_to_land" || last.RefusalKind == "nothing_to_land" {
		return true
	}
	if _, ids := unresolvedRepeatedSetupRefusal(request.Attempts, request.Receipts, request.SourceSHA, ""); len(ids) >= 2 {
		return true
	}
	if last.RefusalKind == "" || last.RefusalBaseSHA == "" || last.RefusalHeadSHA == "" || len(request.Attempts) < 2 {
		return false
	}
	previous := request.Attempts[len(request.Attempts)-2]
	return last.RefusalKind == previous.RefusalKind && last.RefusalBaseSHA == previous.RefusalBaseSHA && last.RefusalHeadSHA == previous.RefusalHeadSHA
}

func (a Attempt) IsFailureEvidence() bool {
	if Failed(a.Outcome) {
		return true
	}
	_, ok := a.SetupRefusalKey()
	return ok
}

func (a Attempt) SetupRefusalKey() (string, bool) {
	if a.Outcome == "success" {
		return "", false
	}
	if a.FailureClass == "lease_released" {
		reason := leaseReleaseReason(a.Error)
		if isOrdinaryReleaseReason(reason) {
			return "", false
		}
		if a.Step != "" && !isPreStartOrReviewSetupStep(a.Step) {
			return "", false
		}
		step := a.Step
		if step == "" {
			step = "pre_provider"
		}
		return step + "|lease_released|" + reason, true
	}
	if !Failed(a.Outcome) && a.Outcome != "cancelled" {
		return "", false
	}
	if a.FailureClass == "" || !isPreStartOrReviewSetupFailure(a.Step, a.FailureClass) {
		return "", false
	}
	step := a.Step
	if step == "" {
		step = a.FailureClass
	}
	return step + "|" + a.FailureClass + "|" + normalizeRefusalText(a.Error), true
}

func leaseReleaseReason(errText string) string {
	lower := strings.ToLower(strings.TrimSpace(errText))
	const marker = "release reason: "
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(lower[idx+len(marker):])
}

func isOrdinaryReleaseReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "", "completed", "cancelled", "canceled", "failed", "interrupted", "operator_stopped", "operator_stop", "released", "orchestrator_release", "waiting", "lost", "checkpointed", "dispatch_deferred", "shutdown", "verified recovery source", "source recapture verified":
		return true
	default:
		return false
	}
}

func (r StartRefusal) Key() (string, bool) {
	stage := strings.ToLower(strings.TrimSpace(r.Stage))
	signature := strings.ToLower(strings.TrimSpace(r.Signature))
	if stage == "" || signature == "" || isOrdinaryReleaseReason(signature) {
		return "", false
	}
	return stage + "|start_refusal|" + signature, true
}

func unresolvedRepeatedStartRefusal(refusals []StartRefusal) (string, []string) {
	seenIDs := make(map[string]bool, len(refusals))
	counts := make(map[string][]string)
	var order []string
	for _, refusal := range refusals {
		if refusal.ID == "" || seenIDs[refusal.ID] {
			continue
		}
		seenIDs[refusal.ID] = true
		key, ok := refusal.Key()
		if !ok {
			continue
		}
		if len(counts[key]) == 0 {
			order = append(order, key)
		}
		counts[key] = append(counts[key], refusal.ID)
	}
	for i := len(order) - 1; i >= 0; i-- {
		key := order[i]
		if ids := counts[key]; len(ids) >= 2 {
			return key, ids
		}
	}
	return "", nil
}

func isPreStartOrReviewSetupStep(step string) bool {
	switch step {
	case "pre_provider", "workspace_preparation", "checkpoint_recovery":
		return true
	default:
		return reviewSetupFamily(step) != ""
	}
}

func reviewSetupFamily(step string) string {
	switch step {
	case "review", "review_publication", "implementation_review":
		return "review"
	case "validator", "validator_publication", "acceptance":
		return "validator"
	case "security_audit", "security_audit_publication":
		return "security_audit"
	default:
		return ""
	}
}

func isPreStartOrReviewSetupFailure(step, class string) bool {
	if isPreStartOrReviewSetupStep(step) {
		return true
	}
	switch class {
	case "workspace_hook", "workspace_disk_full", "workspace_shared_memory_exhausted",
		"workspace_file_descriptors_exhausted", "workspace_port_unavailable",
		"source_recovery", "issue_configuration", "backend_startup", "protocol",
		"provider_refusal", "review", "review_publication", "validator",
		"validator_publication", "security_audit", "security_audit_publication",
		"checkpoint_recovery":
		return true
	default:
		return false
	}
}

func normalizeRefusalText(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

func reviewCompletedSteps(receipts []Receipt, head string) map[string]bool {
	completed := make(map[string]bool)
	for _, receipt := range receipts {
		if receipt.HeadSHA != "" && head != "" && receipt.HeadSHA != head {
			continue
		}
		switch receipt.Outcome {
		case "approved", "pass", "passed":
		default:
			continue
		}
		switch receipt.Step {
		case "review":
			completed["review"] = true
			completed["review_publication"] = true
		case "implementation_review":
			completed["implementation_review"] = true
			completed["review"] = true
			completed["review_publication"] = true
		case "validator":
			completed["validator"] = true
			completed["validator_publication"] = true
			completed["acceptance"] = true
		case "security_audit":
			completed["security_audit"] = true
			completed["security_audit_publication"] = true
		}
	}
	return completed
}

func unresolvedRepeatedSetupRefusal(attempts []Attempt, receipts []Receipt, currentHead, wantKey string) (string, []string) {
	if currentHead == "" {
		for i := len(attempts) - 1; i >= 0; i-- {
			if attempts[i].SourceSHA != "" {
				currentHead = attempts[i].SourceSHA
				break
			}
		}
	}
	completed := reviewCompletedSteps(receipts, currentHead)
	seenIDs := make(map[string]bool, len(attempts))
	counts := make(map[string][]string)
	var order []string
	activeHead := ""
	for _, attempt := range attempts {
		if attempt.ID == "" || seenIDs[attempt.ID] {
			continue
		}
		seenIDs[attempt.ID] = true
		if attempt.SourceSHA != "" {
			if activeHead != "" && attempt.SourceSHA != activeHead {
				clear(counts)
				order = order[:0]
			}
			activeHead = attempt.SourceSHA
		}
		if attempt.Outcome == "success" {
			successFamily := reviewSetupFamily(attempt.Step)
			for key := range counts {
				step, _, _ := strings.Cut(key, "|")
				keyFamily := reviewSetupFamily(step)
				if keyFamily == "" || keyFamily == successFamily {
					delete(counts, key)
				}
			}
			continue
		}
		key, ok := attempt.SetupRefusalKey()
		if !ok {
			continue
		}
		if completed[attempt.Step] {
			continue
		}
		if len(counts[key]) == 0 {
			order = append(order, key)
		}
		counts[key] = append(counts[key], attempt.ID)
	}
	if wantKey != "" {
		if ids := counts[wantKey]; len(ids) >= 2 {
			return wantKey, ids
		}
		return "", nil
	}
	for i := len(order) - 1; i >= 0; i-- {
		key := order[i]
		if ids := counts[key]; len(ids) >= 2 {
			return key, ids
		}
	}
	return "", nil
}

func Failed(outcome string) bool {
	switch outcome {
	case "failed", "timed_out", "abandoned":
		return true
	default:
		return false
	}
}

func (request Request) ID() (string, error) {
	encoded, err := encodeRequest(request)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func (record Record) Validate(request Request) error {
	id, err := request.ID()
	if err != nil {
		return err
	}
	return validateRecord(request, id, record)
}

func (record Record) ValidatePublication(request Request) error {
	id, err := request.ID()
	if err != nil {
		return err
	}
	if err := validateRecordBinding(request, id, record); err != nil {
		return err
	}
	for _, reference := range record.Decision.RetrievedEvidence {
		if reference.SourceSHA != "" && reference.SourceReceipt == nil {
			return errors.New("progress source citation requires its retrieved receipt")
		}
	}
	return validateDecision(request, record.Decision)
}

func validateRecord(request Request, id string, record Record) error {
	if err := validateRecordBinding(request, id, record); err != nil {
		return err
	}
	return validateDecisionVersion(request, record.Decision, record.Decision.Legacy())
}

func validateRecordBinding(request Request, id string, record Record) error {
	if record.RequestID != id || record.ProjectID != request.ProjectID || record.IssueID != request.IssueID || record.EvidenceRevision != request.EvidenceRevision {
		return errors.New("progress decision binding differs")
	}
	if record.CommentID == "" {
		return errors.New("progress decision publication receipts missing")
	}
	return nil
}

func encodeRequest(request Request) ([]byte, error) {
	if request.ProjectID == "" || request.IssueID == "" || request.PolicyID == "" || request.EvidenceRevision == "" {
		return nil, errors.New("progress request requires project, issue, policy and evidence revision")
	}
	if (len(request.Attempts) == 0 && len(request.StartRefusals) == 0) || len(request.Attempts) > MaxAttempts || len(request.StartRefusals) > MaxReceipts || len(request.Receipts) > MaxReceipts || len(request.Comments) > MaxComments || len(request.AvailableSteps) == 0 || len(request.AvailableSteps) > MaxReceipts {
		return nil, errors.New("progress request evidence count outside bounds")
	}
	ids := make(map[string]bool)
	for _, attempt := range request.Attempts {
		if attempt.ID == "" || ids[attempt.ID] {
			return nil, errors.New("progress attempts require unique evidence IDs")
		}
		ids[attempt.ID] = true
		switch attempt.Outcome {
		case "success", "failed", "timed_out", "abandoned", "cancelled":
		default:
			return nil, errors.New("progress request contains nonterminal attempt")
		}
	}
	for _, refusal := range request.StartRefusals {
		if refusal.ID == "" || ids[refusal.ID] {
			return nil, errors.New("progress start refusals require unique evidence IDs")
		}
		if strings.TrimSpace(refusal.Stage) == "" || strings.TrimSpace(refusal.Signature) == "" {
			return nil, errors.New("progress start refusals require stage and signature")
		}
		ids[refusal.ID] = true
	}
	for _, receipt := range request.Receipts {
		if receipt.ID == "" || ids[receipt.ID] {
			return nil, errors.New("progress receipts require unique evidence IDs")
		}
		ids[receipt.ID] = true
	}
	for _, comment := range request.Comments {
		if comment.ID == "" || ids[comment.ID] {
			return nil, errors.New("progress comments require unique evidence IDs")
		}
		ids[comment.ID] = true
	}

	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode progress evidence: %w", err)
	}
	if len(encoded) > MaxInputBytes {
		return nil, errors.New("progress request evidence exceeds byte bound")
	}
	return encoded, nil
}

func (decision Decision) Legacy() bool {
	return decision.Diagnosis == "" && decision.Instruction == "" && decision.Convergence == ""
}

func validateDecision(request Request, decision Decision) error {
	return validateDecisionVersion(request, decision, false)
}

func validateDecisionVersion(request Request, decision Decision, legacy bool) error {
	encoded, err := json.Marshal(decision)
	if err != nil || len(encoded) > MaxOutputBytes || strings.TrimSpace(decision.Reason) == "" || len(decision.Evidence) == 0 || len(decision.Evidence) > MaxReceipts {
		return errors.New("progress decision requires bounded reasoning and evidence")
	}
	known := request.evidenceIDs()
	if len(decision.RetrievedEvidence) > MaxReceipts {
		return errors.New("progress retrieved evidence count outside bounds")
	}
	retrieved := make(map[string]bool)
	for _, reference := range decision.RetrievedEvidence {
		id := reference.ID
		if len(reference.AttemptID) > 256 || id == "" || len(id) > 256 || retrieved[id] || !slices.Contains(decision.Evidence, id) {
			return errors.New("progress retrieved evidence requires unique bounded cited IDs")
		}
		if reference.SourceSHA != "" && (reference.SourceSHA != request.SourceSHA || reference.AttemptID != "") {
			return errors.New("progress source citation differs from pinned source")
		}
		if receipt := reference.SourceReceipt; receipt != nil {
			if reference.SourceSHA == "" || receipt.HeadSHA != reference.SourceSHA || receipt.TreeSHA == "" || receipt.ReceiptID != id || receipt.ID() != id || receipt.Command == "" || len(receipt.Command) > 4096 || receipt.ExitCode == nil || *receipt.ExitCode != 0 || receipt.StartedAt.IsZero() || receipt.FinishedAt.Before(receipt.StartedAt) {
				return errors.New("progress source citation has invalid receipt identity")
			}
		}
		retrieved[id], known[id] = true, true
	}
	for _, evidence := range decision.Evidence {
		if evidence == "" || !known[evidence] {
			return errors.New("progress decision cites unavailable evidence")
		}
	}
	if !legacy && strings.TrimSpace(decision.Diagnosis) == "" {
		return errors.New("progress decision requires a diagnosis of the failure and its cause")
	}
	cited := false
	for _, id := range decision.Evidence {
		cited = cited || strings.Contains(decision.Diagnosis, id)
	}
	if !legacy && !cited {
		return errors.New("progress diagnosis must cite its evidence")
	}
	if decision.Outcome != SystemDefect && (decision.DefectKey != "" || decision.DefectTitle != "" || decision.DefectBody != "") {
		return errors.New("progress decision has unrelated defect fields")
	}
	switch decision.Outcome {
	case Progressing:
		if !legacy && strings.TrimSpace(decision.Convergence) == "" {
			return errors.New("progressing decision requires evidence of convergence")
		}
	case Reroute:
		if decision.Step == CompleteStep {
			if !request.EmptyDelta || len(request.Attempts) == 0 || request.Attempts[len(request.Attempts)-1].LandingRefusal != "nothing_to_land" {
				return errors.New("completion requires an empty landing refusal")
			}
			allowed := false
			for _, step := range request.AvailableSteps {
				allowed = allowed || step == CompleteStep
			}
			if !allowed {
				return errors.New("completion requires current review and audit gates")
			}
			acceptanceEvidence := false
			for _, id := range decision.Evidence {
				for _, comment := range request.Comments {
					acceptanceEvidence = acceptanceEvidence || comment.ID == id
				}
				for _, receipt := range request.Receipts {
					acceptanceEvidence = acceptanceEvidence || receipt.ID == id && receipt.Step != "landing" && receipt.Step != "source"
				}
			}
			if !acceptanceEvidence {
				return errors.New("completion requires acceptance evidence beyond the empty delta")
			}
		}
		if !legacy && strings.TrimSpace(decision.Instruction) == "" {
			return errors.New("reroute decision requires an actionable instruction")
		}
		for _, step := range request.AvailableSteps {
			if step != "" && decision.Step == step {
				return nil
			}
		}
		return errors.New("progress decision names unavailable step")
	case SystemDefect:
		if decision.Step != "" || strings.TrimSpace(decision.DefectKey) == "" || strings.TrimSpace(decision.DefectTitle) == "" || strings.TrimSpace(decision.DefectBody) == "" {
			return errors.New("system defect decision requires filing evidence")
		}
	default:
		return errors.New("unknown progress decision")
	}
	return nil
}

func (request Request) evidenceIDs() map[string]bool {
	known := make(map[string]bool)
	for _, attempt := range request.Attempts {
		known[attempt.ID] = true
	}
	for _, refusal := range request.StartRefusals {
		known[refusal.ID] = true
	}
	for _, receipt := range request.Receipts {
		known[receipt.ID] = true
	}
	for _, comment := range request.Comments {
		known[comment.ID] = true
	}
	return known
}
