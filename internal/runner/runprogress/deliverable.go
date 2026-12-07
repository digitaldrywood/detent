package runprogress

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type DeliverableCommandError struct {
	OperationClass string
	Operation      string
	Arguments      string
	ItemID         string
	Command        string
	Status         string
	ExitCode       *int
	Message        string
	Body           string
	ApprovalDenied bool
	TargetRef      *DeliverableTargetRefEvidence
}

type DeliverableTargetRefEvidence struct {
	Remote                     string `json:"remote"`
	Ref                        string `json:"ref"`
	InitialRemoteHeadSHA       string `json:"initial_remote_head_sha,omitempty"`
	PostCommandLocalHeadSHA    string `json:"post_command_local_head_sha,omitempty"`
	PostCommandRemoteHeadSHA   string `json:"post_command_remote_head_sha,omitempty"`
	FinalLocalHeadSHA          string `json:"final_local_head_sha,omitempty"`
	FinalRemoteHeadSHA         string `json:"final_remote_head_sha,omitempty"`
	InitialRemoteRefExists     bool   `json:"initial_remote_ref_exists"`
	PostCommandRemoteRefExists bool   `json:"post_command_remote_ref_exists"`
	FinalRemoteRefExists       bool   `json:"final_remote_ref_exists"`
	InitialObserved            bool   `json:"initial_observed"`
	PostCommandObserved        bool   `json:"post_command_observed"`
	FinalObserved              bool   `json:"final_observed"`
	AdvancedToLocalHead        bool   `json:"advanced_to_local_head"`
	CheckError                 string `json:"check_error,omitempty"`
}

type DeliverableCommandEvidence struct {
	ItemID         string                        `json:"item_id,omitempty"`
	OperationClass string                        `json:"operation_class"`
	Operation      string                        `json:"operation"`
	Command        string                        `json:"command,omitempty"`
	Status         string                        `json:"status,omitempty"`
	ExitCode       *int                          `json:"exit_code,omitempty"`
	Outcome        string                        `json:"outcome"`
	ApprovalDenied bool                          `json:"approval_denied,omitempty"`
	TargetRef      *DeliverableTargetRefEvidence `json:"target_ref,omitempty"`
}

func (e *DeliverableCommandError) Error() string {
	if e == nil {
		return "deliverable command failed: no error detail returned"
	}
	operation := strings.TrimSpace(e.Operation)
	if operation == "" {
		operation = "unknown"
	}
	parts := []string{"deliverable command failed (" + operation + ")"}
	if status := strings.TrimSpace(e.Status); status != "" {
		parts = append(parts, "status="+status)
	}
	if arguments := strings.TrimSpace(e.Arguments); arguments != "" && !strings.EqualFold(arguments, "null") {
		parts = append(parts, "arguments="+arguments)
	}
	if e.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("exit_code=%d", *e.ExitCode))
	}
	if message := strings.TrimSpace(e.Message); message != "" && !strings.EqualFold(message, "null") {
		parts = append(parts, "message="+message)
	}
	if body := strings.TrimSpace(e.Body); body != "" && !strings.EqualFold(body, "null") && body != strings.TrimSpace(e.Message) {
		parts = append(parts, "response="+body)
	}
	if len(parts) == 1 {
		parts = append(parts, "detail=no error detail returned")
	}
	return strings.Join(parts, ": ")
}

func (e *DeliverableCommandError) BackendErrorBody() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Body)
}

func (e *DeliverableCommandError) BackendErrorMessage() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Message)
}

func PullRequestDeliverableFailure(err error) (*DeliverableCommandError, bool) {
	errorsFound, onlyDeliverableErrors := DeliverableCommandErrors(err)
	if !onlyDeliverableErrors || len(errorsFound) == 0 {
		return nil, false
	}
	for _, deliverableErr := range errorsFound {
		if deliverableErr == nil || deliverableErr.OperationClass != "pull_request" {
			return nil, false
		}
	}
	return errorsFound[0], true
}

func DeliverableCommandErrors(err error) ([]*DeliverableCommandError, bool) {
	if err == nil {
		return nil, true
	}
	var result []*DeliverableCommandError
	var visit func(error) bool
	visit = func(current error) bool {
		if current == nil {
			return true
		}
		if joined, ok := current.(interface{ Unwrap() []error }); ok {
			for _, nested := range joined.Unwrap() {
				if !visit(nested) {
					return false
				}
			}
			return true
		}
		if wrapped := errors.Unwrap(current); wrapped != nil {
			return visit(wrapped)
		}
		var deliverableErr *DeliverableCommandError
		if errors.As(current, &deliverableErr) {
			result = append(result, deliverableErr)
			return true
		}
		return false
	}
	return result, visit(err)
}

type deliverableToolInvocation struct {
	class          string
	command        string
	tool           string
	output         string
	approvalDenied bool
}

func infrastructureApprovalDecline(detail string) bool {
	var reason string
	for field := range strings.FieldsSeq(detail) {
		if value, ok := strings.CutPrefix(field, "reason="); ok {
			reason = strings.TrimSpace(value)
			break
		}
	}
	switch reason {
	case "invalid_request",
		"unsupported_server",
		"unsupported_mode",
		"invalid_metadata",
		"unsupported_approval_kind",
		"unsupported_schema",
		"missing_correlation",
		"ambiguous_correlation",
		"tool_not_allowlisted":
		return true
	default:
		return false
	}
}

func deliverableToolKey(update Update) string {
	if itemID := strings.TrimSpace(update.ItemID); itemID != "" {
		return itemID
	}
	return strings.TrimSpace(update.TurnID) + "\x00" + strings.TrimSpace(update.Tool)
}

func deliverableOperationClass(tool string, command string, deliverableRecoveryBranch string) string {
	lowerTool := strings.ToLower(strings.TrimSpace(tool))
	lowerCommand := strings.ToLower(strings.TrimSpace(command))
	if GitPushCommand(lowerCommand) {
		return "push"
	}
	if pullRequestLookupCommand(lowerTool, lowerCommand, deliverableRecoveryBranch) {
		return "pull_request_lookup"
	}
	if pullRequestCommand(lowerCommand) ||
		(strings.Contains(lowerTool, "pull_request") &&
			(strings.Contains(lowerTool, "create") || strings.Contains(lowerTool, "update") || strings.Contains(lowerTool, "edit"))) {
		return "pull_request"
	}
	return ""
}

func newDeliverableToolInvocation(tool string, command string, deliverableRecoveryBranch string) deliverableToolInvocation {
	command = strings.TrimSpace(command)
	return deliverableToolInvocation{
		class:   deliverableOperationClass(tool, command, deliverableRecoveryBranch),
		command: command,
		tool:    strings.TrimSpace(tool),
	}
}

func pullRequestLookupCommand(tool string, arguments string, branch string) bool {
	branch = strings.ToLower(strings.TrimSpace(branch))
	if branch == "" || !strings.Contains(arguments, branch) {
		return false
	}
	if strings.Contains(tool, "list_pull_requests") {
		return true
	}
	return strings.Contains(tool, "search_issues") && (strings.Contains(arguments, "is:pr") || strings.Contains(arguments, "pull_request"))
}

func PullRequestLookupAdopts(update Update, branch string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return false
	}
	for _, raw := range []string{update.Delta, update.BackendErrorBody, update.BackendErrorMessage} {
		var payload any
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &payload) == nil && pullRequestPayloadMatchesHead(payload, branch) {
			return true
		}
	}
	return false
}

func pullRequestPayloadMatchesHead(payload any, branch string) bool {
	switch value := payload.(type) {
	case []any:
		for _, item := range value {
			if pullRequestPayloadMatchesHead(item, branch) {
				return true
			}
		}
	case map[string]any:
		if pullRequestObjectMatchesHead(value, branch) {
			return true
		}
		for _, nested := range value {
			if pullRequestPayloadMatchesHead(nested, branch) {
				return true
			}
		}
	}
	return false
}

func pullRequestObjectMatchesHead(value map[string]any, branch string) bool {
	if !pullRequestObject(value) {
		return false
	}
	for _, key := range []string{"head_ref_name", "headRefName", "head_branch", "headBranch", "source_branch", "sourceBranch"} {
		if stringValue(value[key]) == branch {
			return true
		}
	}
	switch head := value["head"].(type) {
	case string:
		return strings.TrimSpace(head) == branch
	case map[string]any:
		for _, key := range []string{"ref", "name", "branch"} {
			if stringValue(head[key]) == branch {
				return true
			}
		}
	}
	return false
}

func pullRequestObject(value map[string]any) bool {
	for _, key := range []string{"url", "html_url", "htmlUrl"} {
		if strings.Contains(strings.ToLower(stringValue(value[key])), "/pull/") {
			return true
		}
	}
	if strings.EqualFold(stringValue(value["type"]), "pull_request") || strings.EqualFold(stringValue(value["kind"]), "pull_request") {
		return true
	}
	_, ok := value["pull_request"]
	return ok
}

func stringValue(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

func deliverableInvocationOperation(invocation deliverableToolInvocation) string {
	tool := strings.TrimSpace(invocation.tool)
	lowerTool := strings.ToLower(tool)
	if strings.Contains(lowerTool, "pull_request") || strings.Contains(lowerTool, "search_issues") || strings.Contains(lowerTool, "list_pull_requests") {
		return tool
	}
	lowerCommand := strings.ToLower(invocation.command)
	for _, operation := range []string{"gh pr create", "gh pr edit", "gh pr ready", "git push"} {
		if strings.Contains(lowerCommand, operation) {
			return operation
		}
	}
	if tool != "" {
		return tool
	}
	return "unknown"
}

func MeaningfulDeliverableDetail(value string) string {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "null") {
		return ""
	}
	return value
}

func TruncateDeliverableDetail(value string) string {
	value = MeaningfulDeliverableDetail(value)
	if len(value) > 4096 {
		return value[len(value)-4096:]
	}
	return value
}

func appendDeliverableDetail(current string, delta string) string {
	return TruncateDeliverableDetail(current + delta)
}

func deliverableInvocationArguments(invocation deliverableToolInvocation) string {
	command := strings.TrimSpace(invocation.command)
	if json.Valid([]byte(command)) {
		return TruncateDeliverableDetail(command)
	}
	return deliverableInvocationOperation(invocation)
}

func gitPushChanged(update Update, command string, streamedOutput string) bool {
	if gitPushCommandCount(command) != 1 {
		return true
	}
	output := strings.ToLower(strings.Join([]string{streamedOutput, update.Delta, update.BackendErrorMessage, update.BackendErrorBody}, " "))
	return !strings.Contains(output, "everything up-to-date") && !strings.Contains(output, "everything up to date")
}

func GitPushCommand(command string) bool {
	return gitPushCommandCount(command) > 0
}

func gitPushCommandCount(command string) int {
	return len(gitPushCommandIndexes(command))
}

func gitPushCommandIndexes(command string) []int {
	fields := strings.Fields(command)
	indexes := make([]int, 0, 1)
	for index, field := range fields {
		field = strings.Trim(field, "'\";()")
		if field != "git" {
			continue
		}
		for candidateIndex, candidate := range fields[index+1:] {
			candidate = strings.Trim(candidate, "'\";()")
			if candidate == "push" {
				indexes = append(indexes, index+candidateIndex+1)
				break
			}
			if candidate == "git" || strings.ContainsAny(candidate, "|&") {
				break
			}
		}
	}
	return indexes
}

func pullRequestCommand(command string) bool {
	for _, operation := range []string{"gh pr create", "gh pr edit", "gh pr ready"} {
		if strings.Contains(command, operation) {
			return true
		}
	}
	return strings.Contains(command, "gh api") &&
		strings.Contains(command, "/pulls") &&
		(strings.Contains(command, "--method post") || strings.Contains(command, "--method patch") ||
			strings.Contains(command, "-x post") || strings.Contains(command, "-x patch"))
}

func deliverableToolStatusSucceeded(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "success", "succeeded":
		return true
	default:
		return false
	}
}

func deliverableToolStatusFailed(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "error", "cancelled", "canceled", "timed_out":
		return true
	default:
		return false
	}
}

func cloneIntPointer(value *int) *int {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

type TargetRefObservation struct {
	Remote             string
	RemoteRef          string
	LocalHeadSHA       string
	RemoteHeadSHA      string
	RemoteBranchExists bool
	Supported          bool
	Observed           bool
	Err                string
}

func BuildTargetRefEvidence(branch string, initial TargetRefObservation, postCommand TargetRefObservation) *DeliverableTargetRefEvidence {
	evidence := &DeliverableTargetRefEvidence{
		Remote:              "origin",
		Ref:                 "refs/heads/" + strings.TrimSpace(branch),
		InitialObserved:     initial.Observed,
		PostCommandObserved: postCommand.Observed,
	}
	if initial.Observed {
		evidence.Remote = firstNonBlank(initial.Remote, evidence.Remote)
		evidence.Ref = firstNonBlank(initial.RemoteRef, evidence.Ref)
		evidence.InitialRemoteHeadSHA = strings.TrimSpace(initial.RemoteHeadSHA)
		evidence.InitialRemoteRefExists = initial.RemoteBranchExists
	}
	if postCommand.Observed {
		evidence.Remote = firstNonBlank(postCommand.Remote, evidence.Remote)
		evidence.Ref = firstNonBlank(postCommand.RemoteRef, evidence.Ref)
		evidence.PostCommandLocalHeadSHA = strings.TrimSpace(postCommand.LocalHeadSHA)
		evidence.PostCommandRemoteHeadSHA = strings.TrimSpace(postCommand.RemoteHeadSHA)
		evidence.PostCommandRemoteRefExists = postCommand.RemoteBranchExists
	}
	errorsFound := make([]string, 0, 2)
	if initial.Err != "" {
		errorsFound = append(errorsFound, "initial: "+initial.Err)
	} else if !initial.Supported {
		errorsFound = append(errorsFound, "initial: workspace backend does not provide deliverable state")
	}
	if postCommand.Err != "" {
		errorsFound = append(errorsFound, "post-command: "+postCommand.Err)
	} else if !postCommand.Supported {
		errorsFound = append(errorsFound, "post-command: workspace backend does not provide deliverable state")
	}
	evidence.CheckError = strings.Join(errorsFound, "; ")
	evidence.AdvancedToLocalHead = evidence.InitialObserved &&
		evidence.PostCommandObserved &&
		evidence.PostCommandRemoteRefExists &&
		evidence.PostCommandLocalHeadSHA != "" &&
		evidence.PostCommandRemoteHeadSHA == evidence.PostCommandLocalHeadSHA &&
		(!evidence.InitialRemoteRefExists || evidence.InitialRemoteHeadSHA != evidence.PostCommandRemoteHeadSHA)
	return evidence
}

func FinalizeTargetRefEvidence(evidence *DeliverableTargetRefEvidence, finalState TargetRefObservation) *DeliverableTargetRefEvidence {
	evidence = CloneTargetRefEvidence(evidence)
	if evidence == nil {
		evidence = &DeliverableTargetRefEvidence{}
	}
	evidence.FinalObserved = finalState.Observed
	if finalState.Observed {
		evidence.FinalLocalHeadSHA = strings.TrimSpace(finalState.LocalHeadSHA)
		evidence.FinalRemoteHeadSHA = strings.TrimSpace(finalState.RemoteHeadSHA)
		evidence.FinalRemoteRefExists = finalState.RemoteBranchExists
	}
	finalError := ""
	if finalState.Err != "" {
		finalError = "final: " + finalState.Err
	} else if !finalState.Supported {
		finalError = "final: workspace backend does not provide deliverable state"
	}
	evidence.CheckError = strings.Join(nonBlankStrings(evidence.CheckError, finalError), "; ")
	evidence.AdvancedToLocalHead = evidence.AdvancedToLocalHead &&
		evidence.FinalObserved &&
		evidence.FinalRemoteRefExists &&
		evidence.FinalLocalHeadSHA == evidence.PostCommandRemoteHeadSHA &&
		evidence.FinalRemoteHeadSHA == evidence.PostCommandRemoteHeadSHA
	return evidence
}

func CloneTargetRefEvidence(evidence *DeliverableTargetRefEvidence) *DeliverableTargetRefEvidence {
	if evidence == nil {
		return nil
	}
	clone := *evidence
	return &clone
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func nonBlankStrings(values ...string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}
