package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestValidatorReadsPublishedAttachments(t *testing.T) {
	t.Parallel()
	const encoded = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+j4c8AAAAASUVORK5CYII="
	image, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(image)
	metadata := attachment.Metadata{ID: "att_0123456789abcdef0123456789abcdef", ProjectID: "prj_example", WorkItemID: "wi_example", CommentID: "cmt_example", Name: "page.png", ContentType: "image/png", Size: int64(len(image)), SHA256: hex.EncodeToString(digest[:]), Width: 1, Height: 1}
	for _, test := range []struct {
		name        string
		corrupt     bool
		denied      bool
		text        bool
		json        bool
		offset      int64
		invalidUTF8 bool
		oversized   bool
		wrongReview bool
		textBytes   int
		truncated   bool
		splitRune   bool
	}{
		{name: "published image read across pages"},
		{name: "digest mismatch", corrupt: true},
		{name: "later read denied", denied: true},
		{name: "bootstrap installation partial recovery and full rerun text log", text: true},
		{name: "small JSON needs supported publication", text: true, json: true},
		{name: "JSON chunk still needs supported publication", text: true, json: true, offset: 16},
		{name: "text digest mismatch", text: true, corrupt: true},
		{name: "partial text read denied", text: true, denied: true},
		{name: "unread text prefix", text: true, offset: 16},
		{name: "invalid text encoding", text: true, invalidUTF8: true},
		{name: "text read exceeds requested byte bound", text: true, oversized: true},
		{name: "text receipt from another review", text: true, wrongReview: true},
		{name: "text at display bound", text: true, textBytes: operatortool.AttachmentContentBytes},
		{name: "text over display bound", text: true, textBytes: operatortool.AttachmentContentBytes + 1, truncated: true},
		{name: "display bound does not split a UTF-8 rune", text: true, truncated: true, splitRune: true},
		{name: "multi-megabyte text is bounded without observation receipt", text: true, textBytes: 2 << 20, truncated: true},
		{name: "omitted text still participates in digest verification", text: true, textBytes: 2 << 20, truncated: true, corrupt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			content := image
			metadata := metadata
			if test.text {
				content = []byte("bootstrap source_sha256=example-source-digest\npsql installed\npartial installation recovered\nfull bootstrap succeeded\nfull rerun succeeded\n")
				if test.textBytes > 0 {
					content = []byte(strings.Repeat("x", test.textBytes))
				}
				if test.splitRune {
					content = []byte(strings.Repeat("x", operatortool.AttachmentContentBytes-1) + "é")
				}
				if test.invalidUTF8 {
					content[0] = 0xff
				}
				if test.json {
					content = []byte(`{"source":"baseline-head","command":"go test -run TestExample","output":"failed"}`)
				}
				digest := sha256.Sum256(content)
				metadata.Name, metadata.ContentType = "bootstrap.log", "text/plain"
				if test.json {
					metadata.Name, metadata.ContentType = "diagnostic.json", "application/json"
				}
				metadata.Size, metadata.SHA256 = int64(len(content)), hex.EncodeToString(digest[:])
				metadata.Width, metadata.Height = 0, 0
			}
			calls := 0
			reader := &validatorAttachments{head: "review-head", tree: "review-tree"}
			if test.wrongReview {
				reader.head = "other-review-head"
			}
			reader.handle = func(_ context.Context, call AgentToolCall) (AgentToolResult, error) {
				calls++
				input, err := operatortool.DecodeAttachmentOperation(call.Name, call.Arguments)
				if err != nil {
					t.Fatal(err)
				}
				if test.denied && calls > 1 {
					return AgentToolResult{}, errors.New("attachment access denied")
				}
				end := min(int(input.Offset)+input.Length, len(content))
				if test.oversized {
					end = min(end+1, len(content))
				}
				chunk := slices.Clone(content[input.Offset:end])
				if test.corrupt && calls > 1 && (!test.truncated || end == len(content)) {
					chunk[0] ^= 1
				}
				data, err := json.Marshal(operatortool.AttachmentContentResult{Metadata: metadata, ContentBase64: base64.StdEncoding.EncodeToString(chunk), Offset: input.Offset, ReturnedBytes: len(chunk), EOF: end == len(content), MaxContentBytes: operatortool.AttachmentContentBytes})
				if err != nil {
					t.Fatal(err)
				}
				return AgentToolResult{Success: true, Content: string(data)}, nil
			}
			args, err := json.Marshal(operatortool.AttachmentOperationArguments{ProjectID: metadata.ProjectID, AttachmentID: metadata.ID, Offset: test.offset, Length: 16})
			if err != nil {
				t.Fatal(err)
			}
			result, err := reader.call(t.Context(), AgentToolCall{Name: operatortool.ReadAttachment, Arguments: args})
			if test.denied || test.corrupt || test.invalidUTF8 || test.oversized {
				if err == nil || result.ImageURL != "" || len(reader.evidence()) != 0 {
					t.Fatalf("unreadable attachment supplied evidence: err=%v reads=%v", err, reader.evidence())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.offset != 0 && !test.json {
				if calls != 1 || result.ImageURL != "" || len(reader.evidence()) != 0 {
					t.Fatal("non-zero offset read claimed visual evidence")
				}
				return
			}
			reads := reader.evidence()
			if test.json {
				var observed struct {
					Metadata        attachment.Metadata  `json:"metadata"`
					InspectionError string               `json:"inspection_error"`
					ReadReceipt     *gate.AttachmentRead `json:"read_receipt"`
				}
				if err := json.Unmarshal([]byte(result.Content), &observed); err != nil {
					t.Fatal(err)
				}
				if !result.Success || calls != 1 || len(reads) != 0 || observed.ReadReceipt != nil || result.ImageURL != "" || !reflect.DeepEqual(observed.Metadata, metadata) || len(result.Content) > 4096 || strings.Contains(result.Content, "content_base64") {
					t.Fatalf("unsupported JSON supplied inspection evidence or lost metadata: %+v", result)
				}
				for _, required := range []string{"application/json", "text/plain", "32768", "ordered", "SHA-256", "no read_receipt"} {
					if !strings.Contains(observed.InspectionError, required) {
						t.Fatalf("unsupported JSON lacks actionable guidance %q: %s", required, observed.InspectionError)
					}
				}
				return
			}
			if test.truncated {
				var observed struct {
					Metadata        attachment.Metadata  `json:"metadata"`
					Content         string               `json:"content"`
					Truncated       bool                 `json:"truncated"`
					ReadReceipt     *gate.AttachmentRead `json:"read_receipt"`
					InspectionError string               `json:"inspection_error"`
				}
				if err := json.Unmarshal([]byte(result.Content), &observed); err != nil {
					t.Fatal(err)
				}
				wantBytes := operatortool.AttachmentContentBytes
				if test.splitRune {
					wantBytes--
				}
				if !observed.Truncated || len(observed.Content) != wantBytes || observed.Content != string(content[:wantBytes]) || len(result.Content) > operatortool.AttachmentContentBytes+4096 || observed.Metadata.SHA256 != metadata.SHA256 || observed.ReadReceipt != nil || len(reads) != 0 || result.ImageURL != "" {
					t.Fatalf("truncated text was unbounded or supplied evidence: bytes=%d truncated=%v reads=%v", len(result.Content), observed.Truncated, reads)
				}
				for _, required := range []string{"32768", "text/plain", "ordered", "byte ranges", "no read_receipt"} {
					if !strings.Contains(observed.InspectionError, required) {
						t.Fatalf("truncated text lacks actionable guidance %q: %s", required, observed.InspectionError)
					}
				}
				validation := gate.ValidatorResult{HeadSHA: "review-head", AttachmentReads: reads, CriteriaEvidence: []gate.CriterionEvidence{{Criterion: "Full log inspected", Kind: gate.EvidenceAttachment, Reference: metadata.Name, ReceiptIDs: []string{"attachment:" + metadata.ID + ":" + metadata.SHA256}, HeadSHA: "review-head", TreeSHA: "review-tree", Behavior: "Claimed complete log inspection"}}}
				gate.NormalizeCriterionEvidence(&validation, []string{"Full log inspected"}, "review-tree")
				if len(validation.NotVerified) != 1 {
					t.Fatal("omitted text incorrectly accepted as fully inspected")
				}
				return
			}
			if calls != 2 || len(reads) != 1 || reads[0].SHA256 != metadata.SHA256 || reads[0].CommentID != metadata.CommentID || !strings.Contains(result.Content, reads[0].ReceiptID) {
				t.Fatalf("published attachment not supplied with source-bound read receipt: calls=%d reads=%v", calls, reads)
			}
			if test.text {
				var observed struct {
					Content string `json:"content"`
				}
				if json.Unmarshal([]byte(result.Content), &observed) != nil || observed.Content != string(content) || result.ImageURL != "" {
					t.Fatal("text log was not displayed without an image")
				}
			} else if result.ImageURL != "data:image/png;base64,"+encoded {
				t.Fatal("image was not displayed")
			}
			if strings.Contains(result.Content, "content_base64") || strings.Contains(result.Content, encoded[:16]) {
				t.Fatal("image payload duplicated into text context")
			}
			criterion, behavior := "Page is visible", "The independently viewed capture shows the required page"
			var commands []gate.CommandResult
			receiptIDs := []string{reads[0].ReceiptID}
			if test.text {
				criterion = "Exercise bootstrap including reruns after partial installation"
				behavior = "The inspected log records installation, partial recovery and a full rerun. Its source digest matches the reviewed script; this is retained execution evidence, not independent execution."
				textOnly := gate.ValidatorResult{Submitted: true, Verdict: gate.ValidatorVerdictPass, Score: 1, HeadSHA: "review-head", AttachmentReads: reads, CriteriaEvidence: []gate.CriterionEvidence{{Criterion: criterion, Kind: gate.EvidenceAttachment, Reference: metadata.Name + " sha256=" + metadata.SHA256, ReceiptIDs: []string{reads[0].ReceiptID}, HeadSHA: "review-head", TreeSHA: "review-tree", Behavior: behavior}}}
				gate.NormalizeCriterionEvidence(&textOnly, []string{criterion}, "review-tree")
				if len(textOnly.NotVerified) != 1 {
					t.Fatalf("text attachment without host command receipt was accepted: %+v", textOnly)
				}
				commands = []gate.CommandResult{{ReceiptID: "timing_host_source", Command: "git show review-head:bootstrap.sh", HeadSHA: "review-head", TreeSHA: "review-tree", ExitCode: 0}}
				receiptIDs = append(receiptIDs, "timing_host_source")
			}
			validation := gate.ValidatorResult{Submitted: true, Verdict: gate.ValidatorVerdictPass, Score: 1, HeadSHA: "review-head", Commands: commands, AttachmentReads: reads, CriteriaEvidence: []gate.CriterionEvidence{{Criterion: criterion, Kind: gate.EvidenceAttachment, Reference: metadata.Name + " sha256=" + metadata.SHA256, ReceiptIDs: receiptIDs, HeadSHA: "review-head", TreeSHA: "review-tree", Behavior: behavior}}}
			gate.NormalizeCriterionEvidence(&validation, []string{criterion}, "review-tree")
			if (len(validation.NotVerified) != 0) != test.wrongReview {
				t.Fatalf("attachment source applicability not preserved: %+v", validation)
			}
			decision, applied := gate.EvaluateValidator(gate.ValidatorConfig{Enabled: true, UnverifiedCriteria: gate.UnverifiedCriteriaRework}, validation)
			if applied != test.wrongReview || (decision.Action == gate.ActionRework) != test.wrongReview {
				t.Fatalf("attachment gate decision: %+v, applied=%v", decision, applied)
			}
		})
	}
}

type attachmentValidatorBackend struct {
	fakeCodexClient
	t       *testing.T
	text    bool
	unread  bool
	corrupt bool
}

func (b *attachmentValidatorBackend) RunTurnWithTools(ctx context.Context, req AgentTurnRequest, tools []AgentTool, handle AgentToolHandler, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.t.Helper()
	if !strings.Contains(req.Prompt, "att_current_attempt") || !strings.Contains(req.Prompt, "Uploaded before completion") {
		b.t.Fatal("current attempt evidence missing before its completion comment")
	}
	if !req.ReadOnly || !strings.Contains(req.Prompt, "project_id=prj_example reference=wi_example") || !strings.Contains(req.Prompt, "ordinary comments") {
		b.t.Fatalf("validator cannot discover native evidence: readonly=%v", req.ReadOnly)
	}
	if slices.ContainsFunc(tools, func(tool AgentTool) bool { return tool.Name == "attach_evidence" }) {
		b.t.Fatal("validator received publication permission")
	}
	result, err := handle(ctx, AgentToolCall{Name: operatortool.WorkComments, Arguments: json.RawMessage(`{"project_id":"prj_example","reference":"wi_example","limit":20}`)})
	if err != nil || !result.Success || result.Content != "ordinary published evidence" {
		b.t.Fatalf("validator evidence read failed: %v %+v", err, result)
	}
	if b.text {
		if !slices.ContainsFunc(tools, func(tool AgentTool) bool { return tool.Name == operatortool.ReadAttachment }) {
			b.t.Fatal("validator lost execution attachment tools across worker transport")
		}
		var read gate.AttachmentRead
		if !b.unread {
			result, err = handle(ctx, AgentToolCall{Name: operatortool.ReadAttachment, Arguments: json.RawMessage(`{"project_id":"prj_example","attachment_id":"att_0123456789abcdef0123456789abcdef","offset":0,"length":32768}`)})
			if b.corrupt {
				if err == nil || result.Success {
					b.t.Fatal("digest mismatch accepted through worker transport")
				}
			} else {
				var observed struct {
					ReadReceipt gate.AttachmentRead `json:"read_receipt"`
					Content     string              `json:"content"`
				}
				if err != nil || !result.Success || json.Unmarshal([]byte(result.Content), &observed) != nil || observed.Content != validatorHistoricalLog || result.ImageURL != "" {
					b.t.Fatalf("text log not displayed through worker transport: %v %+v", err, result)
				}
				read = observed.ReadReceipt
				if read.ReceiptID == "" || read.HeadSHA != "head" || read.TreeSHA != "tree" {
					b.t.Fatalf("text log missing review-bound receipt: %+v", read)
				}
			}
		}
		verdict := gate.ValidatorResult{Verdict: gate.ValidatorVerdictPass, Score: 1, Summary: "Inspected historical reproduction"}
		receiptIDs := []string{read.ReceiptID}
		if read.ReceiptID == "" {
			read = gate.AttachmentRead{ReceiptID: "attachment:invented", HeadSHA: "head", TreeSHA: "tree"}
			receiptIDs = []string{read.ReceiptID}
		} else {
			srcOut, srcErr := handle(ctx, AgentToolCall{Name: "detent_run_validation", Arguments: json.RawMessage(`{"command":"go test -run TestBatchClaim ./..."}`)})
			if srcErr != nil || !srcOut.Success {
				b.t.Fatalf("detent_run_validation failed: %v %+v", srcErr, srcOut)
			}
			var cmdReceipt gate.CommandResult
			if err := json.Unmarshal([]byte(srcOut.Content), &cmdReceipt); err != nil || cmdReceipt.ReceiptID == "" {
				b.t.Fatalf("decode detent_run_validation receipt: err=%v receipt=%+v", err, cmdReceipt)
			}
			receiptIDs = append(receiptIDs, cmdReceipt.ReceiptID)
		}
		verdict.CriteriaEvidence = []gate.CriterionEvidence{{Criterion: "Historical failure is reproduced", Kind: gate.EvidenceAttachment, Reference: "baseline.log sha256=" + read.SHA256, ReceiptIDs: receiptIDs, HeadSHA: read.HeadSHA, TreeSHA: read.TreeSHA, Behavior: "The log records the baseline command failing with host_capacity at source baseline-head. The reviewed fix changes the implicated accounting; historical diagnosis remains applicable, without claiming execution at this review head."}}
		data, err := json.Marshal(verdict)
		if err != nil {
			return AgentTurnResult{}, err
		}
		return AgentTurnResult{}, update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: string(data)})
	}
	err = update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"verdict":"rework","score":0.5,"summary":"Reviewed ordinary comment; image still required","criteria_evidence":[{"criterion":"Page is visible","kind":"not_verified","reference":"Image needed"}]}`})
	return AgentTurnResult{}, err
}

type attachmentValidatorWorkspace struct{ reviewMutationWorkspace }

func (*attachmentValidatorWorkspace) RunReviewCommand(_ context.Context, _ workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	return gate.CommandResult{ReceiptID: "timing_source", Command: command, HeadSHA: issue.PullRequestHeadSHA, TreeSHA: "tree"}, nil
}

const validatorHistoricalLog = "source=baseline-head\ngo test -run TestBatchClaim\nphysical host slots=1\nclaim failed: 409 host_capacity\n"

type attachmentValidatorExecution struct {
	corrupt bool
	testExecution
	result gate.ValidatorResult
}

func (*attachmentValidatorExecution) ValidatorVersion(context.Context) (NativeValidation, error) {
	return NativeValidation{
		Evidence: []tracker.NativeEvidence{{AttachmentID: "att_current_attempt", Caption: "Uploaded before completion"}},
		Version:  &tracker.ChangeVersion{ID: "version_example", ChangeVersionInput: tracker.ChangeVersionInput{Repository: "example-org/example-project", HeadSHA: "head", BaseSHA: "base", Validation: &gate.CommandResult{TreeSHA: "tree"}}, Policy: policy.Descriptor{Gates: policy.Gates{Validator: true}}},
		Diff:     &connector.ValidationDiff{Repository: "example-org/example-project", HeadSHA: "head", BaseSHA: "base", Digest: "digest", Patch: "diff --git a/page.go b/page.go\n+page\n"},
	}, nil
}

func (*attachmentValidatorExecution) SetChangeSource(func(context.Context, string, string) (tracker.ChangeSourceCapture, error)) {
}

func (e *attachmentValidatorExecution) RecoverChangeSource(ctx context.Context) (workspace.ChangeSource, error) {
	input, err := e.ValidatorVersion(ctx)
	return workspace.ChangeSource{Version: *input.Version}, err
}

func (e *attachmentValidatorExecution) RecordValidator(_ context.Context, result gate.ValidatorResult) error {
	e.result = result
	return nil
}

func (e *attachmentValidatorExecution) AgentTools() ([]AgentTool, AgentToolHandler) {
	return []AgentTool{{Name: operatortool.ReadAttachment, InputSchema: json.RawMessage(`{"type":"object"}`)}, {Name: operatortool.WorkComments, InputSchema: json.RawMessage(`{"type":"object"}`)}, {Name: "attach_evidence", InputSchema: json.RawMessage(`{"type":"object"}`)}}, func(_ context.Context, call AgentToolCall) (AgentToolResult, error) {
		if call.Name == operatortool.ReadAttachment {
			content := []byte(validatorHistoricalLog)
			digest := sha256.Sum256(content)
			metadata := attachment.Metadata{ID: "att_0123456789abcdef0123456789abcdef", ProjectID: "prj_example", WorkItemID: "wi_example", CommentID: "cmt_example", Name: "baseline.log", ContentType: "text/plain", Size: int64(len(content)), SHA256: hex.EncodeToString(digest[:])}
			if e.corrupt {
				content[0] = 'x'
			}
			data, err := json.Marshal(operatortool.AttachmentContentResult{Metadata: metadata, ContentBase64: base64.StdEncoding.EncodeToString(content), ReturnedBytes: len(content), EOF: true, MaxContentBytes: operatortool.AttachmentContentBytes})
			return AgentToolResult{Success: err == nil, Content: string(data)}, err
		}
		if call.Name != operatortool.WorkComments {
			return AgentToolResult{}, errors.New("unexpected tool")
		}
		return AgentToolResult{Success: true, Content: "ordinary published evidence"}, nil
	}
}

func TestNativeValidatorReceivesScopedEvidenceReads(t *testing.T) {
	t.Parallel()
	for _, worker := range []bool{false, true} {
		for _, test := range []struct {
			name                  string
			text, unread, corrupt bool
		}{
			{name: "unseen image"},
			{name: "complete historical log", text: true},
			{name: "unread log", text: true, unread: true},
			{name: "mismatched digest", text: true, corrupt: true},
		} {
			t.Run(test.name+"/worker="+strconv.FormatBool(worker), func(t *testing.T) {
				t.Parallel()
				backend := &attachmentValidatorBackend{t: t, text: test.text, unread: test.unread, corrupt: test.corrupt}
				worktree := &attachmentValidatorWorkspace{reviewMutationWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}, heads: []string{"head"}}}
				runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Store: &fakeSessionStore{sessionID: 73},
					Workflow:  config.Workflow{Config: config.Config{Gate: gate.Config{Kind: gate.KindHumanReview, Validator: gate.ValidatorConfig{Enabled: true}}, Agents: config.Agents{Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}}, Routes: []config.AgentRoute{{Name: "validator", Role: RoleValidator, Backend: "codex", Model: "example-model"}}}}, Prompt: "Review"},
					Workspace: worktree, AgentBackend: backend,
				})
				if err != nil {
					t.Fatal(err)
				}
				execution := &attachmentValidatorExecution{corrupt: test.corrupt}
				var reviewExecution Execution = execution
				if worker {
					left, right := net.Pipe()
					t.Cleanup(func() { left.Close(); right.Close() })
					central := NewSSHPeer(t.Context(), left, left, NewSSHCallbackHandler(RunRequest{Execution: execution}, nil, nil, nil))
					remote := NewSSHPeer(t.Context(), right, right, nil)
					t.Cleanup(central.Close)
					t.Cleanup(remote.Close)
					wire := NewSSHRunRequest(RunRequest{Execution: execution})
					wire.Native = true
					data, err := json.Marshal(wire)
					if err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(data, &wire); err != nil {
						t.Fatal(err)
					}
					reviewExecution = wire.Bind(t.Context(), remote).Execution
				}
				criterion := "Page is visible"
				if test.text {
					criterion = "Historical failure is reproduced"
				}
				err = runner.validateNativeChange(t.Context(), RunRequest{Execution: reviewExecution, retainedReview: &retainedReviewWorkspace{backend: worktree, info: worktree.info}, Issue: connector.Issue{ID: "wi_example", Identifier: "prj_example#1", Metadata: map[string]string{"hub_project_id": "prj_example"}, Description: "## Acceptance Criteria\n- " + criterion}})
				if err != nil {
					t.Fatal(err)
				}
				want := gate.ValidatorVerdictRework
				if test.text && !test.unread && !test.corrupt {
					want = gate.ValidatorVerdictPass
				}
				if execution.result.Verdict != want || (len(execution.result.NotVerified) == 0) != (want == gate.ValidatorVerdictPass) {
					t.Fatalf("attachment acceptance=%+v, want %s", execution.result, want)
				}
				if (len(execution.result.AttachmentReads) == 1) != (want == gate.ValidatorVerdictPass) {
					t.Fatalf("host observation receipts=%+v, want %s", execution.result.AttachmentReads, want)
				}
			})
		}
	}
}

func TestValidatorEvidenceToolsExcludeWrites(t *testing.T) {
	t.Parallel()
	available := []AgentTool{{Name: operatortool.WorkItem}, {Name: operatortool.WorkComments}, {Name: operatortool.ReadAttachment}, {Name: operatortool.ReadAttachmentMetadata}, {Name: operatortool.WorkAttemptReceipt}, {Name: "attach_evidence"}, {Name: operatortool.AddComment}, {Name: "move_item"}, {Name: operatortool.RunnerProjectDiagnostics}}
	for _, paged := range []bool{false, true} {
		expected := []string{operatortool.WorkItem, operatortool.WorkComments, operatortool.ReadAttachment, operatortool.ReadAttachmentMetadata}
		if paged {
			expected = append(expected, operatortool.WorkAttemptReceipt)
		}
		var names []string
		for _, tool := range validatorEvidenceTools(available, paged) {
			names = append(names, tool.Name)
		}
		if !slices.Equal(names, expected) {
			t.Fatalf("paged=%v validator tool access=%v", paged, names)
		}
	}
	for _, test := range []struct {
		item, attempt, cursor string
		allowed               bool
	}{
		{"wi_example", "attempt_example", "start", true},
		{"wi_other", "attempt_example", "start", false},
		{"wi_example", "attempt_other", "start", false},
		{"wi_example", "attempt_example", "", false},
	} {
		called := false
		reader := validatorAttachments{item: "wi_example", continuation: &tracker.NativeAttemptEvidenceCursor{AttemptID: "attempt_example", After: "start"}, handle: func(context.Context, AgentToolCall) (AgentToolResult, error) {
			called = true
			return AgentToolResult{Success: true}, nil
		}}
		raw, err := json.Marshal(map[string]string{"project_id": "prj_example", "reference": test.item, "native_attempt_id": test.attempt, "cursor": test.cursor})
		if err != nil {
			t.Fatal(err)
		}
		_, err = reader.call(t.Context(), AgentToolCall{Name: operatortool.WorkAttemptReceipt, Arguments: raw})
		if called != test.allowed || (err == nil) != test.allowed {
			t.Fatalf("evidence continuation for %s/%s at %q: called=%v error=%v", test.item, test.attempt, test.cursor, called, err)
		}
	}
}

type antigravityImageValidatorBackend struct {
	fakeCodexClient
	t          *testing.T
	wantImage  string
	head, tree string
	unread     bool
	offsetRead bool
}

func (b *antigravityImageValidatorBackend) RunTurnWithTools(ctx context.Context, _ AgentTurnRequest, tools []AgentTool, handle AgentToolHandler, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.t.Helper()
	if !slices.ContainsFunc(tools, func(tool AgentTool) bool { return tool.Name == operatortool.ReadAttachment }) {
		b.t.Fatal("antigravity validator missing read_attachment tool")
	}
	var read gate.AttachmentRead
	if b.offsetRead {
		result, err := handle(ctx, AgentToolCall{Name: operatortool.ReadAttachment, Arguments: json.RawMessage(`{"project_id":"prj_example","attachment_id":"att_0123456789abcdef0123456789abcdef","offset":16,"length":32768}`)})
		if err != nil || !result.Success || result.ImageURL != "" {
			b.t.Fatalf("non-zero offset read unexpectedly produced image: err=%v result=%+v", err, result)
		}
	} else if !b.unread {
		result, err := handle(ctx, AgentToolCall{Name: operatortool.ReadAttachment, Arguments: json.RawMessage(`{"project_id":"prj_example","attachment_id":"att_0123456789abcdef0123456789abcdef","offset":0,"length":32768}`)})
		if err != nil || !result.Success {
			b.t.Fatalf("antigravity read_attachment failed: err=%v result=%+v", err, result)
		}
		if result.ImageURL != b.wantImage {
			b.t.Fatalf("antigravity read_attachment ImageURL len=%d, want len=%d", len(result.ImageURL), len(b.wantImage))
		}
		encoded, ok := strings.CutPrefix(result.ImageURL, "data:image/png;base64,")
		if !ok {
			b.t.Fatalf("antigravity read_attachment ImageURL missing PNG data prefix")
		}
		rawPNG, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			b.t.Fatalf("decode delivered PNG base64: %v", err)
		}
		decoded, err := png.Decode(bytes.NewReader(rawPNG))
		if err != nil {
			b.t.Fatalf("decode delivered PNG image: %v", err)
		}
		if decoded.Bounds().Dx() != 128 || decoded.Bounds().Dy() != 128 {
			b.t.Fatalf("decoded PNG bounds = %v, want 128x128", decoded.Bounds())
		}
		var observed struct {
			ReadReceipt *gate.AttachmentRead `json:"read_receipt"`
		}
		if err := json.Unmarshal([]byte(result.Content), &observed); err != nil || observed.ReadReceipt == nil {
			b.t.Fatalf("antigravity read_attachment missing read_receipt: err=%v content=%s", err, result.Content)
		}
		read = *observed.ReadReceipt
		if read.HeadSHA != b.head || read.TreeSHA != b.tree || read.ReceiptID == "" {
			b.t.Fatalf("unexpected read_receipt: %+v", read)
		}
	}
	if read.ReceiptID == "" {
		read = gate.AttachmentRead{ReceiptID: "attachment:fabricated", HeadSHA: b.head, TreeSHA: b.tree}
	}
	verdict := gate.ValidatorResult{
		Verdict: gate.ValidatorVerdictPass,
		Score:   1,
		Summary: "Inspected screenshot attachment",
		CriteriaEvidence: []gate.CriterionEvidence{{
			Criterion:  "Screenshot shows rendered UI",
			Kind:       gate.EvidenceAttachment,
			Reference:  "screenshot.png sha256=" + read.SHA256,
			ReceiptIDs: []string{read.ReceiptID},
			HeadSHA:    read.HeadSHA,
			TreeSHA:    read.TreeSHA,
			Behavior:   "Inspected full >32 KiB PNG screenshot via read_attachment.",
		}},
	}
	data, err := json.Marshal(verdict)
	if err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{}, update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: string(data)})
}

func TestAntigravityValidatorReadsLargePNGAttachment(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "init"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	headOut, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	treeOut, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "rev-parse", "HEAD^{tree}").Output()
	if err != nil {
		t.Fatal(err)
	}
	headSHA := strings.TrimSpace(string(headOut))
	treeSHA := strings.TrimSpace(string(treeOut))

	img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	for y := range 128 {
		for x := range 128 {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8((x*7 + y) % 256), G: uint8((y*13 + x) % 256), B: uint8((x ^ y) % 256), A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode large test PNG: %v", err)
	}
	largePNG := pngBuf.Bytes()
	if len(largePNG) <= operatortool.AttachmentContentBytes {
		t.Fatalf("test PNG size = %d, want > %d", len(largePNG), operatortool.AttachmentContentBytes)
	}
	digest := sha256.Sum256(largePNG)
	metadata := attachment.Metadata{
		ID:          "att_0123456789abcdef0123456789abcdef",
		ProjectID:   "prj_example",
		WorkItemID:  "wi_example",
		CommentID:   "cmt_example",
		Name:        "screenshot.png",
		ContentType: "image/png",
		Size:        int64(len(largePNG)),
		SHA256:      hex.EncodeToString(digest[:]),
		Width:       128,
		Height:      128,
	}
	wantImage := "data:image/png;base64," + base64.StdEncoding.EncodeToString(largePNG)

	for _, backendKind := range []struct {
		id      string
		kind    string
		command string
	}{
		{id: "codex", kind: config.AgentBackendCodex, command: "codex app-server"},
		{id: "antigravity", kind: config.AgentBackendAntigravity, command: "agy"},
		{id: "claude", kind: config.AgentBackendClaudeCode, command: "claude"},
	} {
		for _, test := range []struct {
			name       string
			unread     bool
			offsetRead bool
			want       string
			wantReads  int
		}{
			{name: "reads >32 KiB PNG across chunks and issues image read_receipt", want: gate.ValidatorVerdictPass, wantReads: 1},
			{name: "unread fabricated image receipt stays unverified", unread: true, want: gate.ValidatorVerdictRework, wantReads: 0},
			{name: "non-zero offset read returns raw chunk without image or receipt", offsetRead: true, want: gate.ValidatorVerdictRework, wantReads: 0},
		} {
			t.Run(backendKind.kind+"/"+test.name, func(t *testing.T) {
				t.Parallel()
				backend := &antigravityImageValidatorBackend{t: t, wantImage: wantImage, head: headSHA, tree: treeSHA, unread: test.unread, offsetRead: test.offsetRead}
				worktree := &snapshotValidatorWorkspace{path: repoDir, head: headSHA, tree: treeSHA}
				cfg := config.Default()
				cfg.Gate.Validator.Enabled = true
				cfg.Gate.Validator.UnverifiedCriteria = gate.UnverifiedCriteriaRework
				cfg.Agents.Backends = []config.AgentBackend{{ID: backendKind.id, Kind: backendKind.kind, Command: backendKind.command}}
				cfg.Agents.Routes = []config.AgentRoute{{Name: "validator", Role: RoleValidator, Backend: backendKind.id, Model: "test-model", Default: true}}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Store:         &fakeSessionStore{sessionID: 74},
					Workflow:      config.Workflow{Config: cfg, Prompt: "Review"},
					Workspace:     worktree,
					AgentBackendFactory: AgentBackendFactoryFunc(func(config.AgentBackend) (AgentBackend, error) {
						return backend, nil
					}),
				})
				if err != nil {
					t.Fatal(err)
				}
				ver := &tracker.ChangeVersion{
					ID: "version_example",
					ChangeVersionInput: tracker.ChangeVersionInput{
						Repository: "example-org/example-project",
						HeadSHA:    headSHA,
						BaseSHA:    headSHA,
						Validation: &gate.CommandResult{TreeSHA: treeSHA},
					},
					Policy: policy.Descriptor{Gates: policy.Gates{Validator: true}},
				}
				chunkCalls := 0
				evidenceHandler := func(_ context.Context, call AgentToolCall) (AgentToolResult, error) {
					if call.Name != operatortool.ReadAttachment {
						return AgentToolResult{}, errors.New("unexpected tool")
					}
					chunkCalls++
					input, err := operatortool.DecodeAttachmentOperation(call.Name, call.Arguments)
					if err != nil {
						return AgentToolResult{}, err
					}
					end := min(int(input.Offset)+input.Length, len(largePNG))
					chunk := largePNG[input.Offset:end]
					data, err := json.Marshal(operatortool.AttachmentContentResult{
						Metadata:        metadata,
						ContentBase64:   base64.StdEncoding.EncodeToString(chunk),
						Offset:          input.Offset,
						ReturnedBytes:   len(chunk),
						EOF:             end == len(largePNG),
						MaxContentBytes: operatortool.AttachmentContentBytes,
					})
					return AgentToolResult{Success: err == nil, Content: string(data)}, err
				}
				res, err := r.validate(t.Context(), ValidatorRequest{
					retainedReview:  &retainedReviewWorkspace{backend: worktree, info: workspace.Info{Path: repoDir}},
					Issue:           connector.Issue{ID: "wi_example", Identifier: "prj_example#1", Metadata: map[string]string{"hub_project_id": "prj_example"}, Description: "## Acceptance Criteria\n- Screenshot shows rendered UI"},
					NativeVersion:   ver,
					Diff:            &connector.ValidationDiff{Repository: "example-org/example-project", HeadSHA: headSHA, BaseSHA: headSHA, Digest: "digest", Patch: "diff --git a/README.md b/README.md\n"},
					EvidenceTools:   []AgentTool{{Name: operatortool.ReadAttachment, InputSchema: json.RawMessage(`{"type":"object"}`)}},
					EvidenceHandler: evidenceHandler,
				})
				if err != nil {
					t.Fatalf("validate() error = %v", err)
				}
				if res.Verdict != test.want {
					t.Fatalf("Verdict = %q, want %q (not_verified=%+v)", res.Verdict, test.want, res.NotVerified)
				}
				if len(res.AttachmentReads) != test.wantReads {
					t.Fatalf("AttachmentReads = %+v, want %d", res.AttachmentReads, test.wantReads)
				}
				if !test.unread && !test.offsetRead && chunkCalls < 2 {
					t.Fatalf("expected multi-chunk read for >32 KiB PNG, got %d call(s)", chunkCalls)
				}
			})
		}
	}
}

type pinnedTreeAttachmentWorkspace struct {
	attachmentValidatorWorkspace
	head string
	tree string
}

func (w *pinnedTreeAttachmentWorkspace) DiffStat(_ context.Context, _ workspace.Info, _ workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{HeadSHA: w.head, TreeSHA: w.tree}, nil
}

func (w *pinnedTreeAttachmentWorkspace) RunReviewCommand(_ context.Context, _ workspace.Info, issue workspace.Issue, command string) (gate.CommandResult, error) {
	return gate.CommandResult{
		ReceiptID: "timing_pg_focused",
		Command:   command,
		HeadSHA:   issue.PullRequestHeadSHA,
		TreeSHA:   w.tree,
		ExitCode:  0,
		Output:    "=== RUN TestPostgresIntegrationSkippedByShort\n--- PASS: TestPostgresIntegrationSkippedByShort (0.12s)\nPASS\n",
	}, nil
}

func TestNativeValidatorShortGateLogAttachmentAndMissingCapabilities(t *testing.T) {
	t.Parallel()
	const (
		headSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		staleHead = "cccccccccccccccccccccccccccccccccccccccc"
		treeSHA   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		staleTree = "dddddddddddddddddddddddddddddddddddddddd"
		criterion = "Focused PostgreSQL integration test passes"
	)
	pgLog := []byte("worker attached focused run notes: TestPostgresIntegrationSkippedByShort\n")
	digest := sha256.Sum256(pgLog)
	metadata := attachment.Metadata{
		ID:          "att_0123456789abcdef0123456789abcdef",
		ProjectID:   "prj_example",
		WorkItemID:  "wi_example",
		CommentID:   "cmt_example",
		Name:        "pg-integration.log",
		ContentType: "text/plain",
		Size:        int64(len(pgLog)),
		SHA256:      hex.EncodeToString(digest[:]),
	}
	evidenceHandler := func(_ context.Context, call AgentToolCall) (AgentToolResult, error) {
		if call.Name != operatortool.ReadAttachment {
			return AgentToolResult{}, errors.New("unexpected tool")
		}
		data, err := json.Marshal(operatortool.AttachmentContentResult{
			Metadata:        metadata,
			ContentBase64:   base64.StdEncoding.EncodeToString(pgLog),
			ReturnedBytes:   len(pgLog),
			EOF:             true,
			MaxContentBytes: operatortool.AttachmentContentBytes,
		})
		return AgentToolResult{Success: err == nil, Content: string(data)}, err
	}
	fullTools := []AgentTool{
		{Name: operatortool.ReadAttachment, InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: operatortool.WorkComments, InputSchema: json.RawMessage(`{"type":"object"}`)},
	}

	for _, tc := range []struct {
		name            string
		tree            string
		mode            string
		noCommandRunner bool
		priorCommands   []gate.CommandResult
		tools           []AgentTool
		handler         AgentToolHandler
		wantErrIs       error
		wantVerdict     string
		wantReads       int
		wantCommands    int
		wantNotVerified []string
		wantUnavailable bool
	}{
		{
			name:         "focused PostgreSQL test verified with host detent_run_validation and tree-bound attachment read",
			tree:         treeSHA,
			mode:         "host_run",
			tools:        fullTools,
			handler:      evidenceHandler,
			wantVerdict:  gate.ValidatorVerdictPass,
			wantReads:    1,
			wantCommands: 1,
		},
		{
			name:            "worker-only attachment read receipt without host execution receipt is rejected",
			tree:            treeSHA,
			mode:            "worker_only",
			tools:           fullTools,
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantReads:       1,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
		},
		{
			name:            "worker-only attachment-kind read receipt without host execution receipt is rejected",
			tree:            treeSHA,
			mode:            "worker_only_attachment",
			tools:           fullTools,
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantReads:       1,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
		},
		{
			name:            "attachment-kind read receipt with stale host command receipt is rejected",
			tree:            treeSHA,
			mode:            "attachment_kind_with_stale_receipt",
			priorCommands:   []gate.CommandResult{{ReceiptID: "timing_stale_pg", Command: "go test -run TestPostgresIntegrationSkippedByShort ./...", HeadSHA: staleHead, TreeSHA: treeSHA, ExitCode: 0}},
			tools:           fullTools,
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantReads:       1,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
		},
		{
			name:            "attachment read receipt with stale host command receipt is rejected",
			tree:            treeSHA,
			mode:            "attachment_with_stale_receipt",
			priorCommands:   []gate.CommandResult{{ReceiptID: "timing_stale_pg", Command: "go test -run TestPostgresIntegrationSkippedByShort ./...", HeadSHA: staleHead, TreeSHA: treeSHA, ExitCode: 0}},
			tools:           fullTools,
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantReads:       1,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
		},
		{
			name:            "stale host command receipt from older head is rejected",
			tree:            treeSHA,
			mode:            "stale_receipt",
			priorCommands:   []gate.CommandResult{{ReceiptID: "timing_stale_pg", Command: "go test -run TestPostgresIntegrationSkippedByShort ./...", HeadSHA: staleHead, TreeSHA: treeSHA, ExitCode: 0}},
			tools:           fullTools,
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantReads:       1,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
		},
		{
			name:            "stale host command receipt from older tree is rejected",
			tree:            treeSHA,
			mode:            "stale_receipt",
			priorCommands:   []gate.CommandResult{{ReceiptID: "timing_stale_pg", Command: "go test -run TestPostgresIntegrationSkippedByShort ./...", HeadSHA: headSHA, TreeSHA: staleTree, ExitCode: 0}},
			tools:           fullTools,
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictRework,
			wantReads:       1,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
		},
		{
			name:            "unbound tree refuses read_receipt and stays wait on capability_unavailable",
			tree:            "",
			mode:            "host_run",
			tools:           []AgentTool{{Name: operatortool.ReadAttachment, InputSchema: json.RawMessage(`{"type":"object"}`)}},
			handler:         evidenceHandler,
			wantVerdict:     gate.ValidatorVerdictWait,
			wantReads:       0,
			wantCommands:    0,
			wantNotVerified: []string{criterion},
			wantUnavailable: true,
		},
		{
			name:            "missing host detent_run_validation capability returns ErrValidatorCapabilityUnavailable",
			tree:            treeSHA,
			noCommandRunner: true,
			tools:           fullTools,
			handler:         evidenceHandler,
			wantErrIs:       ErrValidatorCapabilityUnavailable,
		},
		{
			name:      "missing read_attachment in tool catalog returns ErrValidatorCapabilityUnavailable",
			tree:      treeSHA,
			tools:     []AgentTool{{Name: operatortool.WorkComments, InputSchema: json.RawMessage(`{"type":"object"}`)}},
			handler:   evidenceHandler,
			wantErrIs: ErrValidatorCapabilityUnavailable,
		},
		{
			name:      "missing evidence handler returns ErrValidatorCapabilityUnavailable",
			tree:      treeSHA,
			wantErrIs: ErrValidatorCapabilityUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := &shortGateAttachmentBackend{t: t, criterion: criterion, mode: tc.mode}
			info := workspace.Info{Path: t.TempDir()}
			var runWorkspace workspace.Backend
			if tc.noCommandRunner {
				runWorkspace = &reviewMutationWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info}, heads: []string{headSHA}}
			} else {
				runWorkspace = &pinnedTreeAttachmentWorkspace{
					attachmentValidatorWorkspace: attachmentValidatorWorkspace{reviewMutationWorkspace{fakeWorkspaceBackend: &fakeWorkspaceBackend{info: info}, heads: []string{headSHA}}},
					head:                         headSHA,
					tree:                         tc.tree,
				}
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Store:         &fakeSessionStore{sessionID: 81},
				Workflow: config.Workflow{Config: config.Config{
					Gate: gate.Config{Kind: gate.KindCommand, Run: "go test -short ./...", Validator: gate.ValidatorConfig{Enabled: true, UnverifiedCriteria: gate.UnverifiedCriteriaRework}},
					Agents: config.Agents{
						Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}},
						Routes:   []config.AgentRoute{{Name: "validator", Role: RoleValidator, Backend: "codex", Model: "example-model"}},
					},
				}, Prompt: "Review"},
				Workspace:    runWorkspace,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}
			res, err := r.validate(t.Context(), ValidatorRequest{
				retainedReview:  &retainedReviewWorkspace{backend: runWorkspace, info: info},
				Issue:           connector.Issue{ID: "wi_example", Identifier: "prj_example#2407", Metadata: map[string]string{"hub_project_id": "prj_example"}, Description: "## Acceptance criteria\n- " + criterion},
				NativeVersion:   &tracker.ChangeVersion{ID: "version_example", ChangeVersionInput: tracker.ChangeVersionInput{Repository: "example-org/example-project", HeadSHA: headSHA, BaseSHA: headSHA}, Policy: policy.Descriptor{Gates: policy.Gates{Validator: true}}},
				Diff:            &connector.ValidationDiff{Repository: "example-org/example-project", HeadSHA: headSHA, BaseSHA: headSHA, Digest: "digest", Patch: "diff --git a/pg_test.go b/pg_test.go\n"},
				Commands:        tc.priorCommands,
				EvidenceTools:   tc.tools,
				EvidenceHandler: tc.handler,
			})
			if tc.wantErrIs != nil {
				if !errors.Is(err, tc.wantErrIs) || !errors.Is(err, ErrValidatorInfrastructure) {
					t.Fatalf("validate() error = %v, want %v", err, tc.wantErrIs)
				}
				return
			}
			if err != nil {
				t.Fatalf("validate() error = %v", err)
			}
			if res.Verdict != tc.wantVerdict {
				t.Fatalf("Verdict = %q, want %q (not_verified=%+v)", res.Verdict, tc.wantVerdict, res.NotVerified)
			}
			if !slices.Equal(res.NotVerified, tc.wantNotVerified) {
				t.Fatalf("NotVerified = %v, want %v", res.NotVerified, tc.wantNotVerified)
			}
			if len(res.AttachmentReads) != tc.wantReads {
				t.Fatalf("AttachmentReads = %+v, want %d", res.AttachmentReads, tc.wantReads)
			}
			if tc.wantReads == 1 && (res.AttachmentReads[0].HeadSHA != headSHA || res.AttachmentReads[0].TreeSHA != treeSHA) {
				t.Fatalf("AttachmentReads[0] = %+v, want head=%s tree=%s", res.AttachmentReads[0], headSHA, treeSHA)
			}
			if len(res.Commands) != tc.wantCommands {
				t.Fatalf("Commands = %+v, want %d", res.Commands, tc.wantCommands)
			}
			if tc.wantCommands == 1 && (res.Commands[0].ReceiptID != "timing_pg_focused" || res.Commands[0].HeadSHA != headSHA || res.Commands[0].TreeSHA != treeSHA) {
				t.Fatalf("Commands[0] = %+v, want receipt=timing_pg_focused head=%s tree=%s", res.Commands[0], headSHA, treeSHA)
			}
			if tc.wantUnavailable && !slices.Equal(res.CapabilityUnavailableCriteria(), []string{criterion}) {
				t.Fatalf("CapabilityUnavailableCriteria = %v, want [%s]", res.CapabilityUnavailableCriteria(), criterion)
			}
		})
	}
}

type shortGateAttachmentBackend struct {
	fakeCodexClient
	t         *testing.T
	criterion string
	mode      string
}

func (b *shortGateAttachmentBackend) RunTurnWithTools(ctx context.Context, _ AgentTurnRequest, tools []AgentTool, handle AgentToolHandler, update AgentUpdateHandler) (AgentTurnResult, error) {
	if !slices.ContainsFunc(tools, func(tool AgentTool) bool { return tool.Name == operatortool.ReadAttachment }) {
		b.t.Fatal("missing read_attachment in validator tool catalog")
	}
	if !slices.ContainsFunc(tools, func(tool AgentTool) bool { return tool.Name == "detent_run_validation" }) {
		b.t.Fatal("missing detent_run_validation in validator tool catalog")
	}
	result, err := handle(ctx, AgentToolCall{Name: operatortool.ReadAttachment, Arguments: json.RawMessage(`{"project_id":"prj_example","attachment_id":"att_0123456789abcdef0123456789abcdef","offset":0,"length":32768}`)})
	if err != nil || !result.Success {
		b.t.Fatalf("read_attachment failed: err=%v result=%+v", err, result)
	}
	var payload validatorAttachmentResult
	if err := json.Unmarshal([]byte(result.Content), &payload); err != nil {
		b.t.Fatalf("decode read_attachment result: %v", err)
	}
	var verdict string
	switch b.mode {
	case "worker_only":
		if payload.ReadReceipt == nil || payload.ReadReceipt.ReceiptID == "" {
			b.t.Fatal("worker_only case expected a genuine host attachment read_receipt")
		}
		evidence, err := json.Marshal(gate.CriterionEvidence{
			Criterion:  b.criterion,
			Kind:       gate.EvidenceReceipt,
			Reference:  "pg-integration.log",
			ReceiptIDs: []string{payload.ReadReceipt.ReceiptID},
			Behavior:   "Relied on worker-only log read receipt without host execution",
		})
		if err != nil {
			return AgentTurnResult{}, err
		}
		verdict = fmt.Sprintf(`{"verdict":"pass","score":1,"summary":"Attempted worker-only proof","criteria_evidence":[%s]}`, evidence)
	case "worker_only_attachment":
		if payload.ReadReceipt == nil || payload.ReadReceipt.ReceiptID == "" {
			b.t.Fatal("worker_only_attachment case expected a genuine host attachment read_receipt")
		}
		evidence, err := json.Marshal(gate.CriterionEvidence{
			Criterion:  b.criterion,
			Kind:       gate.EvidenceAttachment,
			Reference:  "pg-integration.log",
			ReceiptIDs: []string{payload.ReadReceipt.ReceiptID},
			Behavior:   "Claimed candidate execution via worker-only text attachment without host execution",
		})
		if err != nil {
			return AgentTurnResult{}, err
		}
		verdict = fmt.Sprintf(`{"verdict":"pass","score":1,"summary":"Attempted worker-only attachment proof","criteria_evidence":[%s]}`, evidence)
	case "attachment_kind_with_stale_receipt":
		if payload.ReadReceipt == nil || payload.ReadReceipt.ReceiptID == "" {
			b.t.Fatal("attachment_kind_with_stale_receipt case expected a genuine host attachment read_receipt")
		}
		evidence, err := json.Marshal(gate.CriterionEvidence{
			Criterion:  b.criterion,
			Kind:       gate.EvidenceAttachment,
			Reference:  "pg-integration.log + go test -run TestPostgresIntegrationSkippedByShort ./...",
			ReceiptIDs: []string{payload.ReadReceipt.ReceiptID, "timing_stale_pg"},
			Behavior:   "Combined genuine text attachment read receipt with stale host command receipt",
		})
		if err != nil {
			return AgentTurnResult{}, err
		}
		verdict = fmt.Sprintf(`{"verdict":"pass","score":1,"summary":"Attempted attachment-kind plus stale command receipt proof","criteria_evidence":[%s]}`, evidence)
	case "attachment_with_stale_receipt":
		if payload.ReadReceipt == nil || payload.ReadReceipt.ReceiptID == "" {
			b.t.Fatal("attachment_with_stale_receipt case expected a genuine host attachment read_receipt")
		}
		evidence, err := json.Marshal(gate.CriterionEvidence{
			Criterion:  b.criterion,
			Kind:       gate.EvidenceReceipt,
			Reference:  "pg-integration.log + go test -run TestPostgresIntegrationSkippedByShort ./...",
			ReceiptIDs: []string{payload.ReadReceipt.ReceiptID, "timing_stale_pg"},
			Behavior:   "Combined genuine attachment read receipt with stale host command receipt",
		})
		if err != nil {
			return AgentTurnResult{}, err
		}
		verdict = fmt.Sprintf(`{"verdict":"pass","score":1,"summary":"Attempted attachment plus stale command receipt proof","criteria_evidence":[%s]}`, evidence)
	case "stale_receipt":
		evidence, err := json.Marshal(gate.CriterionEvidence{
			Criterion:  b.criterion,
			Kind:       gate.EvidenceReceipt,
			Reference:  "go test -run TestPostgresIntegrationSkippedByShort ./...",
			ReceiptIDs: []string{"timing_stale_pg"},
			Behavior:   "Cited stale receipt from an earlier head or tree",
		})
		if err != nil {
			return AgentTurnResult{}, err
		}
		verdict = fmt.Sprintf(`{"verdict":"pass","score":1,"summary":"Attempted stale receipt proof","criteria_evidence":[%s]}`, evidence)
	default:
		if payload.ReadReceipt != nil && payload.ReadReceipt.ReceiptID != "" {
			cmdOut, err := handle(ctx, AgentToolCall{Name: "detent_run_validation", Arguments: json.RawMessage(`{"command":"go test -run TestPostgresIntegrationSkippedByShort ./..."}`)})
			if err != nil || !cmdOut.Success {
				b.t.Fatalf("detent_run_validation failed: err=%v result=%+v", err, cmdOut)
			}
			var cmdReceipt gate.CommandResult
			if err := json.Unmarshal([]byte(cmdOut.Content), &cmdReceipt); err != nil {
				b.t.Fatalf("decode detent_run_validation result: %v", err)
			}
			evidence, err := json.Marshal(gate.CriterionEvidence{
				Criterion:  b.criterion,
				Kind:       gate.EvidenceReceipt,
				Reference:  cmdReceipt.Command,
				ReceiptIDs: []string{cmdReceipt.ReceiptID},
				Behavior:   "Inspected attached log and executed focused PostgreSQL test on the host via detent_run_validation",
			})
			if err != nil {
				return AgentTurnResult{}, err
			}
			verdict = fmt.Sprintf(`{"verdict":"pass","score":1,"summary":"Verified focused PostgreSQL test via host detent_run_validation receipt","criteria_evidence":[%s]}`, evidence)
		} else {
			evidence, err := json.Marshal(gate.CriterionEvidence{
				Criterion:       b.criterion,
				Kind:            gate.EvidenceNotVerified,
				UnverifiedClass: gate.CriterionCapabilityUnavailable,
				Reference:       payload.InspectionError,
				Behavior:        "Host did not issue a tree-bound read_receipt",
			})
			if err != nil {
				return AgentTurnResult{}, err
			}
			verdict = fmt.Sprintf(`{"verdict":"wait","score":0.2,"summary":"Host could not bind attachment read receipt to pinned tree","criteria_evidence":[%s]}`, evidence)
		}
	}
	if err := update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: verdict}); err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{ThreadID: "thread-pg", TurnID: "turn-pg"}, nil
}
