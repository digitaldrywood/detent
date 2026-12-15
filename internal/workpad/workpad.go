package workpad

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	SourceStructured   = "structured"
	SourceProse        = "prose"
	SourceProseSection = "prose_section"
	SourceProsePhrase  = "prose_phrase"

	StatusInProgress = "in_progress"
	StatusBlocked    = "blocked"
	StatusComplete   = "complete"

	FieldCompletionKind                  = "completion_kind"
	FieldCompletionEvidence              = "completion_evidence"
	FieldCompletionAttempt               = "completion_work_attempt_id"
	FieldCompletionGeneration            = "completion_generation"
	FieldCompletionCleanlinessResolution = "completion_cleanliness_resolution"
	CompletionOperational                = "operational"
	CompletionNoChange                   = "no_change_needed"
	FieldCompletionVerifiedSHA           = "completion_verified_sha"

	BlockerOwnerOrchestrator = "orchestrator"
	BlockerOwnerHuman        = "human"
	BlockerOwnerInstance     = "instance"

	PredicateIssueState        = "issue_state"
	PredicatePullRequestState  = "pull_request_state"
	PredicateCheckPresence     = "check_presence"
	PredicateBudgetCapacity    = "budget_capacity"
	PredicateConfigFingerprint = "config_fingerprint"
)

var symbolicRefPattern = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:[A-Za-z0-9][A-Za-z0-9._/-]*$`)

var refPattern = regexp.MustCompile(`^(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+|prj_[a-z0-9]+))?#([1-9][0-9]*)$`)

type ReviewDisposition struct {
	ThreadID    string `json:"thread_id" yaml:"thread_id"`
	Disposition string `json:"disposition" yaml:"disposition"`
	Evidence    string `json:"evidence" yaml:"evidence"`
}

type DecisionOption struct {
	Label       string `json:"label" yaml:"label"`
	Consequence string `json:"consequence" yaml:"consequence"`
	TargetState string `json:"target_state" yaml:"target_state"`
	Recommended bool   `json:"recommended,omitempty" yaml:"recommended,omitempty"`
}

type DecisionRequest struct {
	Summary       string           `json:"summary" yaml:"summary"`
	Question      string           `json:"question" yaml:"question"`
	Options       []DecisionOption `json:"options" yaml:"options"`
	CustomAllowed bool             `json:"custom_allowed" yaml:"custom_allowed"`
}

const (
	MaxDecisionSummaryBytes     = 512
	MaxDecisionQuestionBytes    = 1024
	MaxDecisionOptionLabelBytes = 256
	MaxDecisionConsequenceBytes = 512
	MinDecisionOptions          = 2
	MaxDecisionOptions          = 4
)

type Signal struct {
	ExplicitHumanBlocker bool                `json:"-" yaml:"-"`
	ReviewDispositions   []ReviewDisposition `json:"review_dispositions,omitempty" yaml:"review_dispositions,omitempty"`
	// UnknownKeys records ignored YAML field paths for diagnostics only.
	UnknownKeys     []string          `json:"unknown_keys,omitempty" yaml:"unknown_keys,omitempty"`
	Source          string            `json:"source,omitempty" yaml:"source,omitempty"`
	CommentURL      string            `json:"comment_url,omitempty" yaml:"comment_url,omitempty"`
	Status          string            `json:"status,omitempty" yaml:"status,omitempty"`
	ReasonCode      string            `json:"reason_code,omitempty" yaml:"reason_code,omitempty"`
	Blockers        []Blocker         `json:"blockers,omitempty" yaml:"blockers,omitempty"`
	HumanAction     string            `json:"human_action,omitempty" yaml:"human_action,omitempty"`
	DecisionRequest *DecisionRequest  `json:"decision_request,omitempty" yaml:"decision_request,omitempty"`
	RecordedAt      *time.Time        `json:"recorded_at,omitempty" yaml:"recorded_at,omitempty"`
	Fields          map[string]string `json:"fields,omitempty" yaml:"fields,omitempty"`
	Invalid         *Invalid          `json:"invalid,omitempty" yaml:"invalid,omitempty"`
}

type Blocker struct {
	Ref             string     `json:"ref,omitempty" yaml:"ref,omitempty"`
	Identifier      string     `json:"identifier,omitempty" yaml:"identifier,omitempty"`
	Reason          string     `json:"reason,omitempty" yaml:"reason,omitempty"`
	Owner           string     `json:"owner,omitempty" yaml:"owner,omitempty"`
	Predicate       *Predicate `json:"predicate,omitempty" yaml:"predicate,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty" yaml:"expires_at,omitempty"`
	RecheckInterval string     `json:"recheck_interval,omitempty" yaml:"recheck_interval,omitempty"`
	Unverifiable    bool       `json:"unverifiable,omitempty" yaml:"unverifiable,omitempty"`
}

type Predicate struct {
	Type        string   `json:"type,omitempty" yaml:"type,omitempty"`
	Ref         string   `json:"ref,omitempty" yaml:"ref,omitempty"`
	Identifier  string   `json:"identifier,omitempty" yaml:"identifier,omitempty"`
	States      []string `json:"states,omitempty" yaml:"states,omitempty"`
	Check       string   `json:"check,omitempty" yaml:"check,omitempty"`
	Present     *bool    `json:"present,omitempty" yaml:"present,omitempty"`
	Scope       string   `json:"scope,omitempty" yaml:"scope,omitempty"`
	Resource    string   `json:"resource,omitempty" yaml:"resource,omitempty"`
	Condition   string   `json:"condition,omitempty" yaml:"condition,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty" yaml:"fingerprint,omitempty"`
}

type Invalid struct {
	// BlockerRefsOnly permits promotion to evaluate the remaining valid blockers.
	BlockerRefsOnly bool   `json:"blocker_refs_only,omitempty" yaml:"blocker_refs_only,omitempty"`
	Hash            string `json:"hash,omitempty" yaml:"hash,omitempty"`
	Message         string `json:"message,omitempty" yaml:"message,omitempty"`
	Content         string `json:"content,omitempty" yaml:"content,omitempty"`
}

type statusBlockYAML struct {
	ReviewDispositions []ReviewDisposition  `yaml:"review_dispositions"`
	Unknown            map[string]yaml.Node `yaml:",inline"`
	Schema             int                  `yaml:"schema"`
	Status             string               `yaml:"status"`
	ReasonCode         string               `yaml:"reason_code"`
	Blockers           []blockerYAML        `yaml:"blockers"`
	HumanAction        *string              `yaml:"human_action"`
	DecisionRequest    *decisionRequestYAML `yaml:"decision_request"`
	Fields             map[string]string    `yaml:"fields"`
}

type decisionRequestYAML struct {
	Unknown       map[string]yaml.Node `yaml:",inline"`
	Summary       string               `yaml:"summary"`
	Question      string               `yaml:"question"`
	Options       []decisionOptionYAML `yaml:"options"`
	CustomAllowed *bool                `yaml:"custom_allowed"`
}

type decisionOptionYAML struct {
	Unknown     map[string]yaml.Node `yaml:",inline"`
	Label       string               `yaml:"label"`
	Consequence string               `yaml:"consequence"`
	TargetState string               `yaml:"target_state"`
	Recommended bool                 `yaml:"recommended"`
}

type completionAuthorizationYAML struct {
	Schema         int    `yaml:"schema"`
	CompletionKind string `yaml:"completion_kind"`
}

type blockerYAML struct {
	Unknown         map[string]yaml.Node `yaml:",inline"`
	Ref             string               `yaml:"ref"`
	Reason          string               `yaml:"reason"`
	Owner           string               `yaml:"owner"`
	Predicate       *predicateYAML       `yaml:"predicate"`
	ExpiresAt       string               `yaml:"expires_at"`
	RecheckInterval string               `yaml:"recheck_interval"`
}

type predicateYAML struct {
	Unknown     map[string]yaml.Node `yaml:",inline"`
	Type        string               `yaml:"type"`
	Kind        string               `yaml:"kind"`
	Ref         string               `yaml:"ref"`
	State       string               `yaml:"state"`
	States      []string             `yaml:"states"`
	Check       string               `yaml:"check"`
	Present     *bool                `yaml:"present"`
	Scope       string               `yaml:"scope"`
	Resource    string               `yaml:"resource"`
	Condition   string               `yaml:"condition"`
	Fingerprint string               `yaml:"fingerprint"`
}

func SignalFromComment(body string, commentURL string, repo string) (*Signal, bool) {
	content, ok := LastStatusBlock(body)
	if !ok {
		return nil, false
	}

	block, err := ParseStatusBlock(content, repo)
	if err != nil {
		refsOnly := block != nil
		if block == nil {
			block = &Signal{Source: SourceStructured}
		}
		block.CommentURL = strings.TrimSpace(commentURL)
		block.Invalid = &Invalid{Hash: ContentHash(content), Message: err.Error(), Content: content, BlockerRefsOnly: refsOnly}
		return block, true
	}
	block.CommentURL = strings.TrimSpace(commentURL)
	return block, true
}

// SignalFromWorkpad reads a structured receipt only inside the canonical
// Workpad section. Issue bodies can contain protocol examples in other sections.
func SignalFromWorkpad(body, url, repo string) (*Signal, bool) {
	lines := strings.Split(body, "\n")
	start, level := -1, 0
	inFence := false
	for index, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		n := len(line) - len(strings.TrimLeft(line, "#"))
		if n == 0 || n > 6 || len(line) == n || line[n] != ' ' {
			continue
		}
		if start >= 0 && n <= level {
			return SignalFromComment(strings.Join(lines[start:index], "\n"), url, repo)
		}
		if strings.EqualFold(strings.TrimSpace(strings.TrimRight(line[n:], "#")), "Codex Workpad") {
			start, level = index+1, n
		}
	}
	if start < 0 {
		return nil, false
	}
	return SignalFromComment(strings.Join(lines[start:], "\n"), url, repo)
}

const MaxFinalSummaryBytes = 8 << 10

func PlainSummary(body string) string {
	_, _, start := lastStatusBlock(body)
	if start >= 0 {
		body = body[:start]
	}
	return strings.TrimSpace(body)
}

func FinalSummary(body string) string {
	body = PlainSummary(body)
	if len(body) > MaxFinalSummaryBytes {
		body = body[:MaxFinalSummaryBytes-len("…")]
		for !utf8.ValidString(body) {
			body = body[:len(body)-1]
		}
		body += "…"
	}
	return body
}

func BlockedDetail(summary, humanAction string) string {
	if signal, ok := SignalFromComment(summary, "", ""); ok && signal.Invalid == nil && signal.Status == StatusBlocked && strings.TrimSpace(signal.HumanAction) != "" {
		return summary
	}
	return QuestionDetail(summary, humanAction)
}

func BlockedDecisionDetail(humanAction string, req *DecisionRequest) string {
	if req == nil {
		return BlockedDetail("", humanAction)
	}
	action := strings.TrimSpace(humanAction)
	if action == "" {
		action = strings.TrimSpace(req.Question)
	}
	type canonicalBlock struct {
		Schema          int              `yaml:"schema"`
		Status          string           `yaml:"status"`
		Blockers        []Blocker        `yaml:"blockers"`
		HumanAction     string           `yaml:"human_action"`
		DecisionRequest *DecisionRequest `yaml:"decision_request"`
	}
	encoded, err := yaml.Marshal(canonicalBlock{
		Schema:          1,
		Status:          StatusBlocked,
		Blockers:        []Blocker{},
		HumanAction:     action,
		DecisionRequest: req,
	})
	if err != nil {
		return BlockedDetail("", action)
	}
	return "```detent-status\n" + strings.TrimSpace(string(encoded)) + "\n```"
}

func QuestionDetail(summary, humanAction string) string {
	status := fmt.Sprintf("```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: %q\n```", humanAction)
	summary = FinalSummary(summary)
	room := MaxFinalSummaryBytes - len(status) - len("\n\n")
	if summary == "" || room <= len("…") {
		return status
	}
	if len(summary) > room {
		summary = summary[:room-len("…")]
		for !utf8.ValidString(summary) {
			summary = summary[:len(summary)-1]
		}
		summary += "…"
	}
	return summary + "\n\n" + status
}

func IsSymbolicRef(ref string) bool {
	return symbolicRefPattern.MatchString(ref)
}

func LastStatusBlock(body string) (string, bool) {
	content, found, _ := lastStatusBlock(body)
	return content, found
}

func lastStatusBlock(body string) (string, bool, int) {
	var last string
	lastStart, start, offset := -1, -1, 0
	found := false
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	lines := []string{}

	for _, line := range strings.SplitAfter(body, "\n") {
		lineOffset := offset
		offset += len(line)
		line = strings.TrimSuffix(line, "\n")
		trimmed := strings.TrimSpace(line)
		if !inFence {
			char, length, ok := statusFenceOpening(trimmed)
			if !ok {
				continue
			}
			inFence = true
			start = lineOffset
			fenceChar = char
			fenceLen = length
			lines = lines[:0]
			continue
		}
		if statusFenceClosing(trimmed, fenceChar, fenceLen) {
			last = strings.Join(lines, "\n")
			found = true
			lastStart = start
			inFence = false
			continue
		}
		lines = append(lines, line)
	}

	if inFence {
		lastStart = start
	}
	return last, found, lastStart
}

func CompletionAuthorizationFromIssueBody(body string) (string, bool, error) {
	content, found := lastCompletionAuthorizationBlock(body)
	if !found {
		return "", false, nil
	}

	var raw completionAuthorizationYAML
	decoder := yaml.NewDecoder(strings.NewReader(content))
	decoder.KnownFields(true)
	if err := decoder.Decode(&raw); err != nil {
		return "", true, fmt.Errorf("parse detent-completion YAML: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return "", true, errors.New("parse detent-completion YAML: multiple YAML documents are not supported")
	} else if !errors.Is(err, io.EOF) {
		return "", true, errors.New("parse detent-completion YAML: multiple YAML documents are not supported")
	}
	if raw.Schema != 1 {
		return "", true, errors.New("detent-completion schema must be 1")
	}
	kind := normalizeToken(raw.CompletionKind)
	if kind != CompletionOperational {
		return "", true, fmt.Errorf("completion_kind %q must be operational", strings.TrimSpace(raw.CompletionKind))
	}
	return kind, true, nil
}

func OperationalCompletionAuthorized(body string) bool {
	kind, found, err := CompletionAuthorizationFromIssueBody(body)
	return err == nil && found && kind == CompletionOperational
}

func lastCompletionAuthorizationBlock(body string) (string, bool) {
	var last string
	found := false
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	lines := []string{}

	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			char, length, ok := namedFenceOpening(trimmed, "detent-completion")
			if !ok {
				continue
			}
			inFence = true
			fenceChar = char
			fenceLen = length
			lines = lines[:0]
			continue
		}
		if statusFenceClosing(trimmed, fenceChar, fenceLen) {
			last = strings.Join(lines, "\n")
			found = true
			inFence = false
			continue
		}
		lines = append(lines, line)
	}

	return last, found
}

// ParseStatusBlock returns a partial signal alongside the error only when all
// validation failures are malformed blocker refs. Callers must still reject the
// error unless they explicitly support informational refs.
func ParseStatusBlock(content string, repo string) (*Signal, error) {
	var raw statusBlockYAML
	decoder := yaml.NewDecoder(strings.NewReader(content))
	if err := decoder.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse detent-status YAML: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		return nil, errors.New("parse detent-status YAML: multiple YAML documents are not supported")
	} else if !errors.Is(err, io.EOF) {
		return nil, errors.New("parse detent-status YAML: multiple YAML documents are not supported")
	}

	unknownKeys := make([]string, 0, len(raw.Unknown))
	for key := range raw.Unknown {
		unknownKeys = append(unknownKeys, key)
	}
	problems := []string{}
	refProblems := 0
	if raw.Schema != 1 {
		problems = append(problems, "schema must be 1")
	}
	raw.Status = strings.TrimSpace(raw.Status)
	switch raw.Status {
	case CompletionNoChange, "no change needed":
		raw.Status = StatusComplete
		if raw.Fields == nil {
			raw.Fields = make(map[string]string)
		}
		raw.Fields[FieldCompletionKind] = CompletionNoChange
	case StatusInProgress, StatusBlocked, StatusComplete:
	default:
		if raw.Status == "" {
			problems = append(problems, "status must be one of in_progress, blocked, complete, no_change_needed")
		} else {
			problems = append(problems, fmt.Sprintf("status %q must be one of in_progress, blocked, complete, no_change_needed", raw.Status))
		}
	}

	humanAction := ""
	if raw.HumanAction != nil {
		humanAction = strings.TrimSpace(*raw.HumanAction)
	}
	var decisionRequest *DecisionRequest
	if raw.DecisionRequest != nil {
		for key := range raw.DecisionRequest.Unknown {
			unknownKeys = append(unknownKeys, "decision_request."+key)
		}
		var decisionProblems []string
		decisionRequest, decisionProblems = parseDecisionRequest(raw.DecisionRequest, &unknownKeys)
		problems = append(problems, decisionProblems...)
		if raw.Status != StatusBlocked {
			problems = append(problems, "decision_request is only valid when status is blocked")
		}
		if humanAction == "" && decisionRequest != nil {
			humanAction = decisionRequest.Question
		}
	}
	reasonCode := normalizeReasonCode(raw.ReasonCode)
	blockers := make([]Blocker, 0, len(raw.Blockers))
	explicitHumanBlocker := false
	for index, blocker := range raw.Blockers {
		for key := range blocker.Unknown {
			unknownKeys = append(unknownKeys, fmt.Sprintf("blockers[%d].%s", index, key))
		}
		if blocker.Predicate != nil {
			for key := range blocker.Predicate.Unknown {
				unknownKeys = append(unknownKeys, fmt.Sprintf("blockers[%d].predicate.%s", index, key))
			}
		}
		ref := strings.TrimSpace(blocker.Ref)
		reason := strings.TrimSpace(blocker.Reason)
		owner := normalizeToken(blocker.Owner)
		if owner != "" && owner != BlockerOwnerOrchestrator && owner != BlockerOwnerHuman && owner != BlockerOwnerInstance {
			problems = append(problems, fmt.Sprintf("blockers[%d].owner %q must be orchestrator, human, or instance", index, strings.TrimSpace(blocker.Owner)))
		}
		predicate, predicateProblems, predicateRefProblems := normalizePredicate(blocker.Predicate, ref, repo)
		refProblems += predicateRefProblems
		for _, problem := range predicateProblems {
			problems = append(problems, fmt.Sprintf("blockers[%d].%s", index, problem))
		}
		identifier := ""
		if ref != "" && !IsSymbolicRef(ref) {
			parsed, err := ParseRef(ref, repo)
			if err != nil {
				problems = append(problems, fmt.Sprintf("blockers[%d].ref %q must be #N or owner/repo#N", index, ref))
				refProblems++
			} else {
				identifier = parsed
			}
		}
		symbolic := IsSymbolicRef(ref) || predicate != nil && IsSymbolicRef(predicate.Ref)
		if symbolic {
			if ref == "" {
				ref = predicate.Ref
			}
			identifier = ""
			predicate = nil
			owner = BlockerOwnerInstance
		}
		if predicate == nil && ref != "" && !symbolic {
			predicate = &Predicate{Type: PredicateIssueState, Ref: ref, Identifier: identifier}
		}
		if owner == "" {
			owner = BlockerOwnerHuman
			if predicate != nil {
				owner = BlockerOwnerOrchestrator
			}
		}
		expiresAt, expiryProblem := parseExpiry(blocker.ExpiresAt)
		if expiryProblem != "" {
			problems = append(problems, fmt.Sprintf("blockers[%d].expires_at %s", index, expiryProblem))
		}
		recheckInterval, intervalProblem := parseRecheckInterval(blocker.RecheckInterval, predicate != nil)
		if intervalProblem != "" {
			problems = append(problems, fmt.Sprintf("blockers[%d].recheck_interval %s", index, intervalProblem))
		}
		if predicate == nil && reason == "" && !symbolic {
			problems = append(problems, fmt.Sprintf("blockers[%d] requires a ref, predicate, or reason", index))
		}
		explicitHumanBlocker = explicitHumanBlocker || owner == BlockerOwnerHuman && strings.EqualFold(strings.TrimSpace(blocker.Owner), BlockerOwnerHuman)
		blockers = append(blockers, Blocker{
			Ref:             ref,
			Identifier:      identifier,
			Reason:          reason,
			Owner:           owner,
			Predicate:       predicate,
			ExpiresAt:       expiresAt,
			RecheckInterval: recheckInterval,
			Unverifiable:    predicate == nil,
		})
	}
	if raw.Status == StatusBlocked && len(blockers) == 0 && humanAction == "" && reasonCode == "" {
		problems = append(problems, "status blocked requires at least one blocker ref, human_action, or reason_code")
	}
	if raw.Status != StatusBlocked && reasonCode != "" {
		problems = append(problems, "reason_code is only valid when status is blocked")
	}
	fields := make(map[string]string, len(raw.Fields))
	fieldNames := make([]string, 0, len(raw.Fields))
	for name := range raw.Fields {
		fieldNames = append(fieldNames, name)
	}
	sort.Strings(fieldNames)
	for _, name := range fieldNames {
		value := strings.TrimSpace(raw.Fields[name])
		name = strings.TrimSpace(name)
		if name == "" {
			problems = append(problems, "fields must not contain a blank field name")
			continue
		}
		if value == "" {
			problems = append(problems, fmt.Sprintf("fields[%q] must not be blank", name))
			continue
		}
		fields[name] = value
	}
	if len(fields) == 0 {
		fields = nil
	}
	if len(problems) > refProblems {
		return nil, errors.New(strings.Join(problems, "; "))
	}

	seenThreads := make(map[string]bool)
	if len(raw.ReviewDispositions) > 100 {
		return nil, errors.New("review_dispositions must contain at most 100 threads")
	}
	for i := range raw.ReviewDispositions {
		d := &raw.ReviewDispositions[i]
		d.ThreadID = strings.TrimSpace(d.ThreadID)
		d.Evidence = strings.TrimSpace(d.Evidence)
		if d.ThreadID == "" || len(d.ThreadID) > 256 || seenThreads[d.ThreadID] || d.Disposition != "fixed" && d.Disposition != "dismissed" || d.Evidence == "" || len(d.Evidence) > 8192 {
			return nil, errors.New("review_dispositions require unique thread IDs, fixed or dismissed decisions and evidence of at most 8192 bytes")
		}
		seenThreads[d.ThreadID] = true
	}
	sort.Strings(unknownKeys)
	signal := &Signal{
		ExplicitHumanBlocker: explicitHumanBlocker,
		ReviewDispositions:   raw.ReviewDispositions,
		UnknownKeys:          unknownKeys,
		Source:               SourceStructured,
		Status:               raw.Status,
		ReasonCode:           reasonCode,
		Blockers:             blockers,
		HumanAction:          humanAction,
		DecisionRequest:      decisionRequest,
		Fields:               fields,
	}
	if refProblems > 0 {
		return signal, errors.New(strings.Join(problems, "; "))
	}
	return signal, nil
}

func parseDecisionRequest(raw *decisionRequestYAML, unknownKeys *[]string) (*DecisionRequest, []string) {
	problems := []string{}
	summary := strings.TrimSpace(raw.Summary)
	if summary == "" {
		problems = append(problems, "decision_request.summary is required")
	} else if len(summary) > MaxDecisionSummaryBytes {
		problems = append(problems, fmt.Sprintf("decision_request.summary exceeds %d bytes", MaxDecisionSummaryBytes))
	}
	question := strings.TrimSpace(raw.Question)
	if question == "" {
		problems = append(problems, "decision_request.question is required")
	} else if len(question) > MaxDecisionQuestionBytes {
		problems = append(problems, fmt.Sprintf("decision_request.question exceeds %d bytes", MaxDecisionQuestionBytes))
	}
	if len(raw.Options) < MinDecisionOptions || len(raw.Options) > MaxDecisionOptions {
		problems = append(problems, fmt.Sprintf("decision_request.options must contain between %d and %d options", MinDecisionOptions, MaxDecisionOptions))
	}
	options := make([]DecisionOption, 0, len(raw.Options))
	recommendedCount := 0
	for i, opt := range raw.Options {
		for key := range opt.Unknown {
			*unknownKeys = append(*unknownKeys, fmt.Sprintf("decision_request.options[%d].%s", i, key))
		}
		label := strings.TrimSpace(opt.Label)
		if label == "" {
			problems = append(problems, fmt.Sprintf("decision_request.options[%d].label is required", i))
		} else if len(label) > MaxDecisionOptionLabelBytes {
			problems = append(problems, fmt.Sprintf("decision_request.options[%d].label exceeds %d bytes", i, MaxDecisionOptionLabelBytes))
		}
		consequence := strings.TrimSpace(opt.Consequence)
		if consequence == "" {
			problems = append(problems, fmt.Sprintf("decision_request.options[%d].consequence is required", i))
		} else if len(consequence) > MaxDecisionConsequenceBytes {
			problems = append(problems, fmt.Sprintf("decision_request.options[%d].consequence exceeds %d bytes", i, MaxDecisionConsequenceBytes))
		}
		targetState, ok := normalizeDecisionTargetState(opt.TargetState)
		if !ok {
			problems = append(problems, fmt.Sprintf("decision_request.options[%d].target_state %q must be Todo or Rework", i, strings.TrimSpace(opt.TargetState)))
		}
		if opt.Recommended {
			recommendedCount++
		}
		options = append(options, DecisionOption{
			Label:       label,
			Consequence: consequence,
			TargetState: targetState,
			Recommended: opt.Recommended,
		})
	}
	if len(raw.Options) >= MinDecisionOptions && len(raw.Options) <= MaxDecisionOptions && recommendedCount != 1 {
		problems = append(problems, "decision_request.options must mark exactly one option as recommended")
	}
	customAllowed := true
	if raw.CustomAllowed != nil {
		customAllowed = *raw.CustomAllowed
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return &DecisionRequest{
		Summary:       summary,
		Question:      question,
		Options:       options,
		CustomAllowed: customAllowed,
	}, nil
}

func normalizeDecisionTargetState(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "todo":
		return "Todo", true
	case "rework":
		return "Rework", true
	default:
		return "", false
	}
}

func ValidateCompletionDecision(signal *Signal) error {
	if signal == nil {
		return nil
	}
	if signal.Invalid != nil {
		return errors.New(signal.Invalid.Message)
	}
	if signal.Status == StatusBlocked && strings.TrimSpace(signal.HumanAction) != "" && signal.DecisionRequest == nil {
		return errors.New("blocked completion with human_action requires a decision_request")
	}
	return nil
}

func normalizePredicate(raw *predicateYAML, blockerRef string, repo string) (*Predicate, []string, int) {
	if raw == nil {
		return nil, nil, 0
	}
	refProblems := 0
	problems := []string{}
	predicateType := normalizePredicateType(raw.Type)
	kind := normalizePredicateType(raw.Kind)
	if predicateType == "" {
		predicateType = kind
	} else if kind != "" && kind != predicateType {
		problems = append(problems, "predicate type and kind must match")
	}
	ref := strings.TrimSpace(raw.Ref)
	inheritedRef := ref == ""
	if inheritedRef {
		ref = strings.TrimSpace(blockerRef)
	}
	identifier := ""
	if ref != "" && !IsSymbolicRef(ref) {
		parsed, err := ParseRef(ref, repo)
		if err != nil {
			problems = append(problems, fmt.Sprintf("predicate.ref %q must be #N or owner/repo#N", ref))
			if inheritedRef {
				refProblems++
			}
		} else {
			identifier = parsed
		}
	}
	states := append([]string(nil), raw.States...)
	if state := strings.TrimSpace(raw.State); state != "" {
		states = append(states, state)
	}
	for index := range states {
		states[index] = normalizeToken(states[index])
	}
	states = uniqueNonBlank(states)
	predicate := &Predicate{
		Type:        predicateType,
		Ref:         ref,
		Identifier:  identifier,
		States:      states,
		Check:       strings.TrimSpace(raw.Check),
		Present:     cloneBool(raw.Present),
		Scope:       normalizeToken(raw.Scope),
		Resource:    strings.TrimSpace(raw.Resource),
		Condition:   normalizeToken(raw.Condition),
		Fingerprint: strings.TrimSpace(raw.Fingerprint),
	}
	switch predicate.Type {
	case PredicateIssueState:
		if predicate.Identifier == "" && !IsSymbolicRef(ref) {
			problems = append(problems, "predicate.ref is required for issue_state")
			// An inherited malformed ref already explains the missing identifier.
			if inheritedRef && ref != "" {
				refProblems++
			}
		}
	case PredicatePullRequestState:
		if len(predicate.States) == 0 {
			problems = append(problems, "predicate.state or predicate.states is required for pull_request_state")
		}
	case PredicateCheckPresence:
		if predicate.Check == "" {
			problems = append(problems, "predicate.check is required for check_presence")
		}
		if predicate.Present == nil {
			problems = append(problems, "predicate.present is required for check_presence")
		}
	case PredicateBudgetCapacity:
		switch predicate.Scope {
		case "daily", "daily_budget":
			predicate.Scope = "daily_budget"
		case "issue", "issue_budget":
			predicate.Scope = "issue_budget"
		case "global", "global_capacity":
			predicate.Scope = "global_capacity"
		case "backend", "backend_capacity":
			predicate.Scope = "backend_capacity"
		default:
			problems = append(problems, "predicate.scope must be daily_budget, issue_budget, global_capacity, or backend_capacity")
		}
		if predicate.Condition == "" {
			predicate.Condition = "exhausted"
		}
		switch predicate.Condition {
		case "exhausted", "full", "unavailable":
			predicate.Condition = "exhausted"
		case "available":
		default:
			problems = append(problems, "predicate.condition must be exhausted or available")
		}
	case PredicateConfigFingerprint:
		if predicate.Fingerprint == "" {
			problems = append(problems, "predicate.fingerprint is required for config_fingerprint")
		}
	default:
		problems = append(problems, fmt.Sprintf("predicate.type %q must be issue_state, pull_request_state, check_presence, budget_capacity, or config_fingerprint", predicate.Type))
	}
	return predicate, problems, refProblems
}

func normalizePredicateType(value string) string {
	switch normalizeToken(value) {
	case "issue_ref", "issue_ref_state":
		return PredicateIssueState
	case "pr_state":
		return PredicatePullRequestState
	case "check_present":
		return PredicateCheckPresence
	case "budget_condition", "capacity_condition":
		return PredicateBudgetCapacity
	case "config":
		return PredicateConfigFingerprint
	default:
		return normalizeToken(value)
	}
}

func parseExpiry(value string) (*time.Time, string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, ""
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, "must be an RFC3339 timestamp"
	}
	parsed = parsed.UTC()
	return &parsed, ""
}

func parseRecheckInterval(value string, typed bool) (string, string) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" && typed {
		return "tick", ""
	}
	if value == "" || value == "tick" {
		return value, ""
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return "", "must be tick or a positive Go duration"
	}
	return duration.String(), ""
}

func normalizeToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, "-", "_")
	return strings.Join(strings.Fields(value), "_")
}

func uniqueNonBlank(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]struct{}{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func IssueDependencyRefs(signal *Signal, project string) []string {
	if signal == nil || signal.Invalid != nil || signal.Status != StatusBlocked || signal.HumanAction != "" || signal.ReasonCode != "" || len(signal.Blockers) == 0 {
		return nil
	}
	var refs []string
	for _, blocker := range signal.Blockers {
		predicate := blocker.Predicate
		if blocker.Owner != BlockerOwnerOrchestrator || blocker.Unverifiable || predicate == nil || predicate.Type != PredicateIssueState {
			return nil
		}
		for _, state := range predicate.States {
			if !strings.EqualFold(strings.TrimSpace(state), "open") {
				return nil
			}
		}
		reference := predicate.Identifier
		if reference == "" {
			reference = blocker.Ref
		}
		ref, err := ParseRef(reference, project)
		if err != nil || !strings.HasPrefix(ref, project+"#") {
			return nil
		}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs
}

func ParseRef(ref string, repo string) (string, error) {
	ref = strings.TrimSpace(ref)
	matches := refPattern.FindStringSubmatch(ref)
	if len(matches) != 3 {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	if matches[1] != "" {
		return matches[1] + "#" + matches[2], nil
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "#" + matches[2], nil
	}
	return repo + "#" + matches[2], nil
}

func Reason(signal *Signal) string {
	if signal == nil {
		return ""
	}
	parts := make([]string, 0, len(signal.Blockers)+1)
	if reasonCode := normalizeReasonCode(signal.ReasonCode); reasonCode != "" {
		parts = append(parts, reasonCode)
	}
	if humanAction := strings.TrimSpace(signal.HumanAction); humanAction != "" {
		parts = append(parts, humanAction)
	}
	for _, blocker := range signal.Blockers {
		ref := strings.TrimSpace(blocker.Identifier)
		if ref == "" {
			ref = strings.TrimSpace(blocker.Ref)
		}
		if ref == "" && blocker.Predicate != nil {
			ref = blocker.Predicate.Type
		}
		if ref == "" {
			if reason := strings.TrimSpace(blocker.Reason); reason != "" {
				parts = append(parts, reason)
			}
			continue
		}
		if reason := strings.TrimSpace(blocker.Reason); reason != "" {
			parts = append(parts, ref+": "+reason)
			continue
		}
		parts = append(parts, ref)
	}
	return strings.Join(parts, "; ")
}

func OperationalCompletion(signal *Signal) (string, bool) {
	if signal == nil || signal.Invalid != nil || signal.Source != SourceStructured ||
		strings.TrimSpace(signal.Status) != StatusComplete ||
		strings.TrimSpace(signal.HumanAction) != "" || len(signal.Blockers) > 0 {
		return "", false
	}
	if normalizeToken(signal.Fields[FieldCompletionKind]) != CompletionOperational {
		return "", false
	}
	evidence := strings.TrimSpace(signal.Fields[FieldCompletionEvidence])
	return evidence, evidence != ""
}

// MergedCompletionEvidence accepts the worker's recorded merge verification in
// place of pre-dispatch operational authorization. Acceptance results remain in
// completion_evidence; attempt identity is checked by the completion handler.
func MergedCompletionEvidence(signal *Signal) bool {
	if signal == nil {
		return false
	}
	if _, ok := OperationalCompletion(signal); !ok {
		return false
	}
	for _, field := range []string{
		"completion_merged_pr", "completion_merge_commit", "completion_branch_head",
		"completion_branch",
	} {
		if strings.TrimSpace(signal.Fields[field]) == "" {
			return false
		}
	}
	return strings.TrimSpace(signal.Fields["completion_ancestry"]) == "verified"
}

func CurrentAttemptCompletion(signal *Signal, workAttemptID int64, generation uint64) bool {
	if signal == nil || signal.Invalid != nil || signal.Source != SourceStructured ||
		strings.TrimSpace(signal.Status) != StatusComplete ||
		strings.TrimSpace(signal.HumanAction) != "" || len(signal.Blockers) > 0 ||
		workAttemptID <= 0 || generation == 0 {
		return false
	}
	return strings.TrimSpace(signal.Fields[FieldCompletionAttempt]) == strconv.FormatInt(workAttemptID, 10) &&
		strings.TrimSpace(signal.Fields[FieldCompletionGeneration]) == strconv.FormatUint(generation, 10)
}

func normalizeReasonCode(reasonCode string) string {
	reasonCode = strings.ToLower(strings.TrimSpace(reasonCode))
	reasonCode = strings.ReplaceAll(reasonCode, "-", "_")
	return strings.Join(strings.Fields(reasonCode), "_")
}

func CloneSignal(signal *Signal) *Signal {
	if signal == nil {
		return nil
	}
	cloned := *signal
	cloned.ReviewDispositions = append([]ReviewDisposition(nil), signal.ReviewDispositions...)
	cloned.UnknownKeys = append([]string(nil), signal.UnknownKeys...)
	cloned.Blockers = make([]Blocker, len(signal.Blockers))
	for index, blocker := range signal.Blockers {
		cloned.Blockers[index] = blocker
		if blocker.Predicate != nil {
			predicate := *blocker.Predicate
			predicate.States = append([]string(nil), blocker.Predicate.States...)
			predicate.Present = cloneBool(blocker.Predicate.Present)
			cloned.Blockers[index].Predicate = &predicate
		}
		if blocker.ExpiresAt != nil {
			expiresAt := *blocker.ExpiresAt
			cloned.Blockers[index].ExpiresAt = &expiresAt
		}
	}
	if signal.RecordedAt != nil {
		recordedAt := *signal.RecordedAt
		cloned.RecordedAt = &recordedAt
	}
	if signal.DecisionRequest != nil {
		dr := *signal.DecisionRequest
		dr.Options = append([]DecisionOption(nil), signal.DecisionRequest.Options...)
		cloned.DecisionRequest = &dr
	}
	if signal.Fields != nil {
		cloned.Fields = make(map[string]string, len(signal.Fields))
		for name, value := range signal.Fields {
			cloned.Fields[name] = value
		}
	}
	if signal.Invalid != nil {
		invalid := *signal.Invalid
		cloned.Invalid = &invalid
	}
	return &cloned
}

func ContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])[:16]
}

func statusFenceOpening(line string) (byte, int, bool) {
	return namedFenceOpening(line, "detent-status")
}

func namedFenceOpening(line string, name string) (byte, int, bool) {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return 0, 0, false
	}
	char := line[0]
	length := 0
	for length < len(line) && line[length] == char {
		length++
	}
	if length < 3 {
		return 0, 0, false
	}
	fields := strings.Fields(strings.TrimSpace(line[length:]))
	if len(fields) == 0 || fields[0] != name {
		return 0, 0, false
	}
	return char, length, true
}

func statusFenceClosing(line string, char byte, length int) bool {
	if len(line) < length {
		return false
	}
	index := 0
	for index < len(line) && line[index] == char {
		index++
	}
	return index >= length && strings.TrimSpace(line[index:]) == ""
}

func NoChangeCompletion(signal *Signal) (string, string, bool) {
	if signal == nil || signal.Invalid != nil || signal.Source != SourceStructured || signal.Status != StatusComplete || signal.HumanAction != "" || len(signal.Blockers) != 0 || signal.ReasonCode != "" || signal.Fields[FieldCompletionKind] != CompletionNoChange {
		return "", "", false
	}
	sha := strings.TrimSpace(signal.Fields[FieldCompletionVerifiedSHA])
	evidence := strings.TrimSpace(signal.Fields[FieldCompletionEvidence])
	return sha, evidence, sha != "" && evidence != ""
}
