package activityprofile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

const (
	activitySpanLimit   = 1024
	activityActionLimit = 32
)

// Keep queued observations small: Update also contains runtime identity,
// token accounting and provider diagnostics that profiling never consumes.
type activityUpdate struct {
	Checks                                      []gate.CheckObservation
	Type                                        UpdateType
	ItemID, TurnID, ThreadID, ProviderSessionID string
	Tool, Command, Delta, Status                string
	ExitCode                                    *int
	NativeActions                               []NativeCommandAction
	ActionsDropped                              int
	CWD                                         string
}

type activityObservation struct {
	update activityUpdate
	at     time.Time
	head   string
	headAt time.Time
}

type activityRecorder struct {
	mu         sync.Mutex
	runtimeMu  sync.Mutex
	phase      string
	cacheWait  string
	checkTails map[string]string
	queue      chan activityObservation
	wake       chan struct{}
	dropped    atomic.Uint64
	done       chan struct{}
}

// observe never waits for persistence, file reads, classification or queries.
// Output and prompts are excluded from the queue, except bounded tool inputs
// for classification and fixed validation-wait markers.
func (r *activityRecorder) observe(update Update, at time.Time, head string, headAt time.Time) {
	if r == nil {
		return
	}
	if len(update.ItemID) > 512 || len(update.TurnID) > 512 || len(update.Tool) > 512 || len(update.ThreadID) > 512 || len(update.ProviderSessionID) > 512 {
		r.dropped.Add(1)
		return
	}
	var checks []gate.CheckObservation
	var delta string
	switch update.Type {
	case UpdateToolStarted:
		if len(update.Command) > 8192 || len(update.Delta) > 8192 {
			r.dropped.Add(1)
			return
		}
		delta = update.Delta
	case UpdateToolCompleted, UpdateTurnStarted, UpdateTurnCompleted:
		r.mu.Lock()
		if update.Type == UpdateToolCompleted {
			key := update.ThreadID + "\x00" + update.TurnID + "\x00" + update.ItemID
			output := update.Delta
			if output == "" {
				output = r.checkTails[key]
			}
			checks = gate.CheckTimings(output)
			checks = slices.DeleteFunc(checks, func(check gate.CheckObservation) bool { return !workerCheckScope(check.Scope) })
			delete(r.checkTails, key)
		} else {
			clear(r.checkTails)
		}
		r.mu.Unlock()
	case UpdateToolOutput:
		checks = r.checkObservations(update)
		if update.Tool != "tool_result" && len(checks) == 0 {
			return
		}
	default:
		return
	}
	observation := activityObservation{at: at, head: head, headAt: headAt, update: activityUpdate{Checks: checks, Type: update.Type, ItemID: update.ItemID, TurnID: update.TurnID, ThreadID: update.ThreadID, ProviderSessionID: update.ProviderSessionID, Tool: update.Tool, Delta: delta, Status: update.Status, ExitCode: update.ExitCode}}
	if update.Type == UpdateToolStarted {
		observation.update.Command = update.Command
	}
	if update.Type == UpdateToolStarted || update.Type == UpdateToolCompleted {
		// Copy a bounded prefix: producer-owned slices must not change queued evidence.
		budget := 8192
		if len(update.CWD) <= 4096 {
			observation.update.CWD = strings.Clone(update.CWD)
			budget -= len(update.CWD)
		}
		if len(update.CWD) > 4096 {
			observation.update.ActionsDropped = len(update.NativeActions)
		} else {
			if len(update.NativeActions) > 0 {
				observation.update.NativeActions = make([]NativeCommandAction, 0, min(len(update.NativeActions), activityActionLimit))
			}
			for i, action := range update.NativeActions {
				size := len(action.Type) + len(action.Command) + len(action.Name) + len(action.Path)
				if i >= activityActionLimit || size > budget {
					observation.update.ActionsDropped = len(update.NativeActions) - i
					break
				}
				budget -= size
				observation.update.NativeActions = append(observation.update.NativeActions, NativeCommandAction{Type: strings.Clone(action.Type), Command: strings.Clone(action.Command), Name: strings.Clone(action.Name), Path: strings.Clone(action.Path)})
			}
		}
	}
	select {
	case r.queue <- observation:
		// Wake once per batch rather than scheduling a consumer per event.
		if len(r.queue) >= 64 {
			select {
			case r.wake <- struct{}{}:
			default:
			}
		}
	default:
		r.dropped.Add(1)
	}
}

func (r *activityRecorder) close() {
	if r != nil {
		close(r.queue)
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (r *activityRecorder) finish() {
	if r != nil {
		r.close()
		<-r.done
	}
}

func Start(ctx context.Context, params StartParams) *Recorder {
	backend := params.Store
	if backend == nil || params.SessionID <= 0 {
		return nil
	}
	nowFn := params.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := params.Logger
	if logger == nil {
		logger = slog.Default()
	}
	sessionID := params.SessionID
	stage := params.Stage
	recorder := &activityRecorder{phase: stage, queue: make(chan activityObservation, 256), wake: make(chan struct{}, 1), done: make(chan struct{})}
	started := nowFn()
	if !params.StartedAt.IsZero() && params.StartedAt.Before(started) {
		started = params.StartedAt
	}
	go func() {
		defer close(recorder.done)
		lastObservedAt := started
		profile := workflowmetrics.ActivityProfile{
			Schema: 1, AttemptID: params.WorkAttemptID, Generation: params.Generation,
			SessionID: sessionID, Stage: stage, StartedAt: started, AsOf: started,
			Status: "running", Coverage: "partial",
			CoverageNotes: []string{
				"native_actions_have_no_individual_timing_or_outcomes",
				"provider_instruction_origin_unavailable",
				"native_actions_limited_to_32_and_8KiB_per_event",
				"repeat_counts_limited_to_bounded_fingerprints",
			},
			Spans: make([]workflowmetrics.ActivitySpan, 0, 64),
		}
		profile.AttemptRef = "work_attempt:" + strconv.FormatInt(params.WorkAttemptID, 10)
		if params.WorkAttemptID == 0 {
			profile.AttemptRef = "session:" + strconv.FormatInt(sessionID, 10)
		}
		event := store.WorkflowPhaseEvent{ProjectID: params.ProjectID, SessionID: sessionID, IssueID: params.IssueID, Identifier: params.Identifier, IssueURL: params.IssueURL, PRNumber: params.PRNumber, PhaseType: workflowmetrics.PhaseTypeAgentActivity, PhaseName: "instruction_activity", StartedAt: started}
		var id int64
		var savedProfile [32]byte
		dirty := true
		persist := func() {
			dropped := recorder.dropped.Swap(0)
			profile.Dropped += dropped
			if !dirty && dropped == 0 {
				return
			}
			dirty = true
			checkpoint := profile
			checkpoint.AsOf = time.Time{}
			encoded, err := json.Marshal(checkpoint)
			if err != nil {
				logger.Warn("activity telemetry checkpoint unavailable", "session_id", sessionID, "error", err)
				return
			}
			signature := sha256.Sum256(encoded)
			if signature == savedProfile {
				dirty = false
				return
			}
			profile.AsOf = nowFn()
			event.Status = profile.Status
			event.FinishedAt = profile.FinishedAt
			// Retain run attribution while allowing the final checkpoint after cancellation.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if params.ObserveRuntime != nil {
				recorder.runtimeMu.Lock()
				phase := recorder.phase
				if recorder.cacheWait != "" {
					phase = "waiting_cache_" + recorder.cacheWait
				}
				err := params.ObserveRuntime(ctx, tracker.NativeRuntimeObservation{LocalAttemptID: params.WorkAttemptID, Generation: params.Generation, Phase: phase, HeartbeatAt: lastObservedAt, Activity: &profile})
				recorder.runtimeMu.Unlock()
				if err != nil {
					logger.Warn("native activity observation unavailable", "session_id", sessionID, "error", err)
				}
			}
			if !params.HasExecution {
				next, err := backend.SaveWorkflowActivityProfile(ctx, id, event, profile)
				if err != nil {
					logger.Warn("activity telemetry checkpoint unavailable", "session_id", sessionID, "error", err)
					return
				}
				id = next
			}
			savedProfile = signature
			dirty = false
		}
		persist()
		open := make(map[string]int)
		repeats := make(map[string]int)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-recorder.wake:
			case <-ticker.C:
			}
			draining := true
			for draining {
				select {
				case observation, ok := <-recorder.queue:
					dirty = true
					if !ok {
						if profile.Status == "running" {
							profile.Status = "ended_without_terminal_event"
						}
						profile.FinishedAt = nowFn()
						for _, index := range open {
							profile.Spans[index].Outcome = "unobserved"
						}
						profile.SummarizeThrough(profile.FinishedAt)
						persist()
						return
					}
					if !observation.at.IsZero() && observation.at.After(lastObservedAt) {
						lastObservedAt = observation.at
					}
					for _, check := range observation.update.Checks {
						result := gate.CommandResult{Command: check.Command, HeadSHA: check.HeadSHA, TreeSHA: check.TreeSHA, ExitCode: check.ExitCode, StartedAt: check.StartedAt, FinishedAt: check.FinishedAt}
						timing := result.PipelineTiming("worker_check_land")
						if params.RecordPipeline != nil {
							params.RecordPipeline(timing)
						}
						if len(profile.Spans) < activitySpanLimit && !slices.ContainsFunc(profile.Spans, func(span workflowmetrics.ActivitySpan) bool { return span.ID == timing.ReceiptID }) {
							profile.Spans = append(profile.Spans, workflowmetrics.ActivitySpan{ID: timing.ReceiptID, ParentID: activityHash(observation.update.ThreadID + "\x00" + observation.update.TurnID + "\x00" + observation.update.ItemID), Kind: "local_validation", Evidence: "make_validation", StartedAt: check.StartedAt, FinishedAt: check.FinishedAt, Outcome: "completed", Attribution: "observed", Repeat: 1})
						}
					}
					if observation.update.Type == UpdateToolStarted && len(profile.Spans) >= activitySpanLimit {
						compactActivitySpans(&profile, open)
					}
					applyActivityObservation(&profile, open, repeats, observation)
				default:
					draining = false
				}
			}
			// Consumption batches do not increase the checkpoint write rate.
			if nowFn().Sub(profile.AsOf) >= 5*time.Second {
				persist()
			}
		}
	}()
	return recorder
}

func activityHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func applyActivityObservation(profile *workflowmetrics.ActivityProfile, open map[string]int, repeats map[string]int, observation activityObservation) {
	u := observation.update
	if u.ThreadID != "" {
		profile.ProviderThreadRef = activityHash(u.ThreadID)
	}
	if u.ProviderSessionID != "" {
		profile.ProviderSessionRef = activityHash(u.ProviderSessionID)
	}
	parent := activityHash(u.ThreadID + "\x00" + u.TurnID)
	if u.Type == UpdateTurnStarted || u.Type == UpdateTurnCompleted {
		if u.Type == UpdateTurnCompleted {
			profile.Status = activityOutcome(u.Status, nil)
		}
		return
	}
	key := activityHash(u.ThreadID + "\x00" + u.TurnID + "\x00" + u.ItemID)
	if u.ItemID == "" {
		profile.Unpaired++
		return
	}
	if u.Type == UpdateToolStarted {
		if _, exists := open[key]; exists {
			profile.Unpaired++
			return
		}
		if len(profile.Spans) >= activitySpanLimit {
			compactActivitySpans(profile, open)
			if len(profile.Spans) >= activitySpanLimit {
				profile.Dropped++
				return
			}
		}
		command := u.Command
		if command == "" {
			command = activityInputCommand(u.Delta)
		}
		activityCommand := command
		if u.Tool == "commandExecution" && u.Delta != "" {
			activityCommand = u.Delta
		}
		kind, evidence := classifyActivity(u.Tool, activityCommand)
		span := workflowmetrics.ActivitySpan{ID: key, ParentID: parent, Kind: kind, Evidence: evidence, Fingerprint: activityHash(u.Tool + "\x00" + command), StartedAt: observation.at, Outcome: "running", Attribution: "unattributed", CausalAttribution: "unknown_provider_origin"}
		span.Head = observation.head
		span.HeadObservedAt = observation.headAt
		if span.Head != "" {
			span.HeadAttribution = "last_observed_workspace_snapshot"
		}
		applyActivityActions(&span, repeats, observation)
		repeatKey := span.Head + "\x00" + span.Fingerprint
		span.Repeat = activityRepeat(repeats, repeatKey)
		open[key] = len(profile.Spans)
		profile.Spans = append(profile.Spans, span)
		return
	}
	index, exists := open[key]
	if !exists {
		profile.Unpaired++
		return
	}
	if u.Type == UpdateToolOutput && u.Tool != "tool_result" {
		return
	}
	span := &profile.Spans[index]
	if len(span.Actions) == 0 {
		applyActivityActions(span, repeats, observation)
	}
	span.FinishedAt = observation.at
	span.Outcome = activityOutcome(u.Status, u.ExitCode)
	span.ExitCode = u.ExitCode
	delete(open, key)
}

// The first available native list describes the interval; repeated completion
// metadata must not count the same actions again or invent new timed spans.
func applyActivityActions(span *workflowmetrics.ActivitySpan, repeats map[string]int, observation activityObservation) {
	u := observation.update
	if len(u.NativeActions) > 0 || u.ActionsDropped > 0 {
		span.Sources = nil
		span.Attribution = "unattributed"
		span.ActionsDropped = u.ActionsDropped
		for i, action := range u.NativeActions {
			record := activityAction(action, i, observation)
			repeatKey := "action\x00" + span.Head + "\x00" + record.Fingerprint
			record.Repeat = activityRepeat(repeats, repeatKey)
			span.Actions = append(span.Actions, record)
			if i == 0 {
				span.Kind, span.Evidence = record.Kind, record.Evidence
			} else if span.Kind != record.Kind {
				span.Kind, span.Evidence = "unclassified", "mixed_native_actions"
			}
		}
		if u.ActionsDropped > 0 {
			span.Kind, span.Evidence = "unclassified", "partial_native_actions"
		}
	}
	span.WaitReason = ""
	if span.Kind == "waiting" {
		span.WaitReason = span.Evidence
	}
}

func activityRepeat(repeats map[string]int, key string) int {
	if _, exists := repeats[key]; !exists && len(repeats) >= activitySpanLimit*(activityActionLimit+1) {
		return 0
	}
	repeats[key]++
	return repeats[key]
}

func compactActivitySpans(profile *workflowmetrics.ActivityProfile, open map[string]int) {
	var through time.Time
	closed := 0
	for _, span := range profile.Spans {
		if span.FinishedAt.IsZero() {
			continue
		}
		if span.FinishedAt.After(through) {
			through = span.FinishedAt
		}
		closed++
		if closed == activitySpanLimit/4 {
			break
		}
	}
	if closed == 0 {
		return
	}
	for _, index := range open {
		if profile.Spans[index].StartedAt.Before(through) {
			const note = "summarized_intervals_exclude_unfinished_spans"
			if !slices.Contains(profile.CoverageNotes, note) {
				profile.CoverageNotes = append(profile.CoverageNotes, note)
			}
			break
		}
	}
	profile.SummarizeThrough(through)
	kept := profile.Spans[:0]
	for _, span := range profile.Spans {
		if !span.FinishedAt.IsZero() && !span.FinishedAt.After(through) {
			profile.DetailOmitted++
			continue
		}
		if _, pending := open[span.ID]; pending {
			open[span.ID] = len(kept)
		}
		kept = append(kept, span)
	}
	clear(profile.Spans[len(kept):])
	profile.Spans = kept
}

func activityOutcome(status string, exit *int) string {
	if exit != nil {
		if *exit == 0 {
			return "completed"
		}
		return "failed"
	}
	switch status {
	case "completed", "success", "succeeded":
		return "completed"
	case "failed", "error", "timed_out":
		return "failed"
	case "cancelled", "canceled", "interrupted":
		return "cancelled"
	default:
		return "unknown"
	}
}

// Evidence labels are a fixed vocabulary. Never persist raw shell text or tool
// arguments, even when a command appears harmless.
func classifyActivity(tool, command string) (string, string) {
	t := strings.ToLower(tool)
	for _, separator := range []string{"/", ".", "__"} {
		if index := strings.LastIndex(t, separator); index >= 0 {
			t = t[index+len(separator):]
		}
	}
	switch t {
	case "read", "read_file", "read_mcp_resource", "get_file_contents":
		return "context_read", "read_tool"
	case "filechange", "edit", "multiedit", "write", "edit_file", "write_file", "apply_patch":
		return "implementation", "edit_tool"
	case "wait", "write_stdin", "sleep":
		return "waiting", "wait_tool"
	case "exec", "dynamictoolcall":
		return "unclassified", "opaque_tool_execution"
	}
	segments := shellCommandSegments(command)
	kind, evidence := "", ""
	for _, segment := range segments {
		fields := strings.Fields(segment)
		if len(fields) > 0 && filepath.Base(fields[0]) == "env" {
			fields = fields[1:]
			for len(fields) > 1 && fields[0] == "-u" {
				fields = fields[2:]
			}
			if len(fields) > 0 && fields[0] == "--" {
				fields = fields[1:]
			}
		}
		for len(fields) > 0 && strings.Contains(fields[0], "=") {
			fields = fields[1:]
		}
		if len(fields) == 0 {
			continue
		}
		name := filepath.Base(fields[0])
		nextKind, nextEvidence := "tool_execution", "tool_lifecycle"
		switch name {
		case "cat", "sed", "rg", "head", "tail":
			nextKind, nextEvidence = "context_read", "read_or_search"
		case "go":
			if len(fields) > 1 && (fields[1] == "test" || fields[1] == "vet" || fields[1] == "build") {
				nextKind, nextEvidence = "local_validation", "go_"+fields[1]
			}
		case "make":
			if len(fields) > 1 && (strings.HasPrefix(fields[1], "check") || strings.HasPrefix(fields[1], "test") || fields[1] == "lint" || fields[1] == "build") {
				nextKind, nextEvidence = "local_validation", "make_validation"
				switch fields[1] {
				case "check", "check-fast", "test", "lint", "build":
					nextEvidence = "make_" + strings.ReplaceAll(fields[1], "-", "_")
				}
			}
		case "golangci-lint":
			nextKind, nextEvidence = "local_validation", "lint_command"
		case "git":
			if len(fields) > 1 {
				switch fields[1] {
				case "rebase", "cherry-pick":
					nextKind, nextEvidence = "rebase", "git_rebase_or_conflict"
				case "merge":
					nextKind, nextEvidence = "merge", "git_merge"
				case "diff", "show":
					nextKind, nextEvidence = "review", "git_review"
				}
			}
		case "gh":
			if len(fields) > 2 && fields[1] == "pr" {
				switch fields[2] {
				case "merge":
					nextKind, nextEvidence = "merge", "gh_pr_merge"
				case "review", "diff":
					nextKind, nextEvidence = "review", "gh_pr_review"
				case "checks":
					nextKind, nextEvidence = "review", "ci_check_observation"
					if strings.Contains(segment, "--watch") {
						nextKind, nextEvidence = "waiting", "ci_check_watch"
					}
				}
			}
			if len(fields) > 2 && fields[1] == "api" {
				for _, f := range fields[2:] {
					if strings.HasSuffix(f, "/merge") {
						nextKind, nextEvidence = "merge", "forge_merge_endpoint"
					}
				}
			}
		case "sleep":
			nextKind, nextEvidence = "waiting", "sleep_command"
		case "apply_patch":
			nextKind, nextEvidence = "implementation", "edit_tool"
		}
		if kind != "" && kind != nextKind {
			return "unclassified", "compound_command"
		}
		kind, evidence = nextKind, nextEvidence
	}
	if kind == "" {
		return "unclassified", "tool_lifecycle"
	}
	return kind, evidence
}

// Only known JSON command fields are decoded. Free-form code and arbitrary
// tool inputs remain opaque; keywords inside a script are not executed evidence.
func activityInputCommand(input string) string {
	if !strings.HasPrefix(strings.TrimSpace(input), "{") {
		return input
	}
	var args struct {
		Command  string `json:"command"`
		Cmd      string `json:"cmd"`
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	if json.Unmarshal([]byte(input), &args) != nil {
		return ""
	}
	if args.Command != "" {
		return args.Command
	}
	if args.Cmd != "" {
		return args.Cmd
	}
	if args.FilePath != "" {
		return args.FilePath
	}
	return args.Path
}

// Native action type/name/path values may contain private provider data. Only
// known types and content-free hashes leave the recorder.
func activityAction(action NativeCommandAction, index int, observation activityObservation) workflowmetrics.ActivityAction {
	record := workflowmetrics.ActivityAction{Index: index, Type: "unknown", TypeRef: activityHash(action.Type), Fingerprint: activityHash(observation.update.CWD + "\x00" + action.Type + "\x00" + action.Command + "\x00" + action.Name + "\x00" + action.Path), Attribution: "unattributed", CausalAttribution: "unknown_provider_origin"}
	switch action.Type {
	case "read", "search", "listFiles", "unknown":
		record.Type = action.Type
	}
	if action.Name != "" {
		record.NameRef = activityHash(action.Name)
	}
	if action.Path != "" {
		record.PathRef = activityHash(action.Path)
	}
	if action.Command != "" {
		record.Kind, record.Evidence = classifyActivity("commandExecution", action.Command)
	} else {
		record.Kind, record.Evidence = "unclassified", "opaque_native_action"
	}
	switch record.Type {
	case "read":
		record.Kind, record.Evidence = "context_read", "native_read"
	case "search", "listFiles":
		record.Kind, record.Evidence = "context_read", "native_search"
	}
	return record
}

func (r *activityRecorder) checkObservations(update Update) []gate.CheckObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checkTails == nil {
		r.checkTails = make(map[string]string)
	}
	key := update.ThreadID + "\x00" + update.TurnID + "\x00" + update.ItemID
	if len(r.checkTails) >= 32 && r.checkTails[key] == "" {
		return nil
	}
	output := r.checkTails[key] + update.Delta
	last := strings.LastIndex(output, "\n")
	if last < 0 {
		r.checkTails[key] = strings.Clone(output[max(0, len(output)-4096):])
		return nil
	}
	tail := output[last+1:]
	r.checkTails[key] = strings.Clone(tail[max(0, len(tail)-4096):])
	checks := gate.CheckTimings(output[:last])
	return slices.DeleteFunc(checks, func(check gate.CheckObservation) bool { return !workerCheckScope(check.Scope) })
}

func workerCheckScope(scope string) bool {
	switch scope {
	case "check-land", "app", "generated", "lint", "vet", "build", "unit-short", "nilaway", "scripts", "migrations":
		return true
	}
	return false
}
