package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var smokeSkipped = strings.Fields(`
 billing_usage.hosted_billing_checkout billing_usage.hosted_credit_checkout billing_usage.hosted_credit_auto_fund billing_usage.hosted_billing_portal
 billing_usage.api_budget_override_set billing_usage.api_budget_override_clear
 stop_run delete_comment remove_item dispose_security_finding post_operator_chat
 upload_attachment delete_attachment reference_attachment delete_conversation_attachment
 create_native_project create_hosted_project save_onboarding bind_native_repository
 start_git_hub_import advance_git_hub_import command_git_hub_batch cutover_project
 approve_project_policy revoke_project_policy project_native_summary remove_project_secret import_sprite_usage
 update_sprite_pool update_project_sprite_allocation
 update_organization_model_selection update_project_model_selection set_organization_logo
 apply_local_project_policy resume_local_project drain_local_project detach_local_project
 session_logout organization_switch organization_create organization_delete resume_provisioning
 organization_project_rank_update invitation_accept invitation_send invitation_edit invitation_resend invitation_revoke
 member_remove member_role member_grant credential_create credential_rotate credential_revoke credential_grant support_start
 revoke_oauth_grant
 platform_adjust_ai_credits platform_change_entitlement
 refresh capacity_clear tracker_availability_clear forge_availability_clear update_apply
 mark_urgent_runner_update acknowledge_staleness_warnings recover_work_attempt transfer_item verify_fix
 create_runner_enrollment revoke_runner_enrollment revoke_runner_identity
 update_runner_capacity update_runner_routing update_runner_host update_fleet_runner update_fleet_host
 create_workspace delete_workspace create_conversation post_conversation_command link_conversation patch_conversation
 create_thread post_to_thread resolve_thread
 upload_conversation_attachment create_project_action patch_project_action delete_project_action create_project_action_run
 artifact_access publish_release_pick associate_release_pick create_change publish_change_version discuss_change review_change view_change_file
 approve_change_review_policy bind_artifact_service
 bulk_move_items bulk_edit_items create_triage_session upsert_triage_items update_triage_session update_triage_item_stage clear_triage_bucket apply_triage_session analyze_triage_session pause_project unpause_project
`)

var smokeWrites = strings.Fields(`file_issue edit_item add_comment edit_comment move_item set_dependency order_item set_queue_priority archive_item restore_item set_priority update_project_integration rename_project set_project_icon`)
var errSmokeFixture = errors.New("smoke resource fixture unavailable")

var smokeReadSkips = map[string]string{
	operatortool.PlatformEntitlements: "platform entitlement administration is outside the dedicated project smoke key's authority",
	operatortool.GetChange:            "operator-only Change detail read is outside the dedicated project smoke key's authority",
	operatortool.GetChangeVersion:     "operator-only Change version read is outside the dedicated project smoke key's authority",
	operatortool.GetNativeRun:         "operator-only native run read is outside the dedicated project smoke key's authority",
	"get_git_hub_import":              "native smoke projects have no GitHub import; importing requires an external tracker and cutover",
	"list_git_hub_import_records":     "native smoke projects have no GitHub import; importing requires an external tracker and cutover",
}

var smokeKnownGaps = map[string]map[string]string{
	"production": {},
	"staging":    {},
}

var smokeDependencyFixtures = []string{"change_id", "version_id", "native_attempt_id", "attempt_id", "run_id"}

var smokeHostedGaps = []string{operatortool.ArchiveItem}

func smokePolicy(definitions []operatortool.Definition) error {
	catalog := map[string]operatortool.Definition{}
	for _, definition := range definitions {
		catalog[definition.Name] = definition
	}
	var failures []error
	for _, name := range smokeSkipped {
		if _, found := catalog[name]; !found {
			failures = append(failures, fmt.Errorf("staging smoke skip %s absent from catalog", name))
		}
	}
	for name := range smokeReadSkips {
		if definition, found := catalog[name]; !found || !definition.Annotations.ReadOnly {
			failures = append(failures, fmt.Errorf("smoke read skip %s absent or not read-only", name))
		}
	}
	for _, definition := range definitions {
		if !definition.Annotations.ReadOnly && !slices.Contains(smokeSkipped, definition.Name) && !slices.Contains(smokeWrites, definition.Name) {
			failures = append(failures, fmt.Errorf("staging smoke %s: write tool requires an explicit exercise or skip decision", definition.Name))
		}
	}
	return errors.Join(failures...)
}

var smokeHosts = map[string]string{"staging": "staging.cloud.detent.build", "production": "cloud.detent.build"}

func deploySmoke(ctx context.Context, environment string, getenv func(string) string, output io.Writer) error {
	token := strings.TrimSpace(getenv("DETENT_SMOKE_API_KEY"))
	if token == "" {
		return fmt.Errorf("MCP %s smoke: DETENT_SMOKE_API_KEY is absent; provision the dedicated smoke project key as the %s environment secret", environment, environment)
	}
	endpoint, err := smokeEndpoint(getenv("DETENT_MCP_URL"), environment)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	m := &cloudMCP{endpoint: endpoint, token: token, client: &http.Client{Timeout: 30 * time.Second}, diagnostic: true}
	if err := waitForDeploy(ctx, m, getenv("RELEASE_VERSION"), getenv("RELEASE_COMMIT"), output); err != nil {
		return err
	}
	return (&mcpSmoke{mcp: m, output: output, fixtures: map[string]any{}, called: map[string]bool{}, prefix: environment + "-smoke-" + rand.Text(), knownGaps: smokeKnownGaps[environment]}).run(ctx)
}

func waitForDeploy(ctx context.Context, m *cloudMCP, version, commit string, output io.Writer) error {
	if version == "" || commit == "" {
		return errors.New("MCP deploy smoke requires expected release version and commit")
	}
	endpoint, err := url.Parse(m.endpoint)
	if err != nil {
		return errors.New("MCP deploy smoke has an invalid endpoint")
	}
	endpoint.Path, endpoint.RawPath = "/health", ""
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		err := deployedIdentity(ctx, m.client, endpoint.String(), version, commit)
		if err == nil {
			m.session, m.version = "", ""
			err = m.initialize(ctx)
		}
		if err == nil && ctx.Err() == nil {
			fmt.Fprintln(output, "PASS deployed release identity and MCP readiness")
			return nil
		}
		fmt.Fprintln(output, "WAIT deployed release identity and MCP readiness")
		select {
		case <-ctx.Done():
			return errors.Join(errors.New("MCP deploy readiness deadline exceeded"), err, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

func deployedIdentity(ctx context.Context, client *http.Client, endpoint, version, commit string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("deploy identity request could not be constructed")
	}
	response, err := client.Do(req)
	if err != nil {
		return errors.New("deploy identity unavailable")
	}
	defer response.Body.Close()
	var identity struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&identity) != nil || strings.TrimPrefix(identity.Version, "v") != strings.TrimPrefix(version, "v") || identity.Commit != commit {
		return errors.New("deployed release identity does not match")
	}
	return nil
}

type mcpSmoke struct {
	knownGaps map[string]string
	gapped    []string
	mcp       *cloudMCP
	output    io.Writer
	fixtures  map[string]any
	called    map[string]bool
	prefix    string
	sequence  int
	project   string
	item      string
	revision  int64
	states    []tracker.NativeState
}

func (s *mcpSmoke) call(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	definition, found := s.mcp.tools[name]
	if !found {
		return nil, fmt.Errorf("%s: absent from live tools/list", name)
	}
	s.sequence++
	var schema smokeSchema
	if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
		return nil, fmt.Errorf("%s schema: %w", name, err)
	}
	if _, accepts := schema.Properties["request_id"]; accepts {
		if _, supplied := args["request_id"]; !supplied {
			args["request_id"] = fmt.Sprintf("%s-%d", s.prefix, s.sequence)
		}
	}
	var payload any
	err := s.mcp.call(ctx, name, args, &payload)
	var refusal *operatortool.RequestError
	if errors.As(err, &refusal) && smokeExpectedRefusal(name, refusal) {
		s.called[name] = true
		fmt.Fprintf(s.output, "%s expected refusal: %s\n", name, refusal.Code)
		return map[string]any{"expected_refusal": refusal.Code}, nil
	}
	result, objectOK := payload.(map[string]any)
	if !objectOK {
		result = map[string]any{"data": payload}
	}
	if err == nil {
		result, err = s.settle(ctx, result)
	}
	s.called[name] = true
	if err != nil {
		fragments := map[string]smokeSchema{}
		for key := range args {
			if fragment, ok := schema.Properties[key]; ok {
				fragments[key] = fragment
			}
		}
		raw, marshalErr := json.Marshal(fragments)
		if marshalErr != nil {
			return nil, fmt.Errorf("%s: schema fragments: %w", name, marshalErr)
		}
		failure := fmt.Errorf("%s: advertised arguments %s; %w", name, raw, err)
		fmt.Fprintln(s.output, failure)
		return nil, failure
	}
	fmt.Fprintf(s.output, "%s ok\n", name)
	if !strings.Contains(name, "conversation") && name != operatortool.ArtifactLibrary {
		s.remember(name, result)
	}
	s.rememberRead(name, result)
	return result, nil
}

func smokeExpectedRefusal(name string, refusal *operatortool.RequestError) bool {
	switch name {
	case "get_project_policy":
		return refusal.Code == "policy_mismatch" && strings.HasPrefix(refusal.Message, "No approved repository policy")
	case operatortool.OrderItem, operatortool.SetQueuePriority:
		return refusal.Code == "invalid_request" && refusal.Message == "Queue ordering and priority overrides require a GitHub-compatible project; native projects use issue priority"
	case "get_cutover_receipt":
		return refusal.Code == "not_found" && refusal.Message == "No cutover receipt exists for this project"
	case operatortool.GetChangeReviewPolicy:
		return refusal.Code == "not_found" && refusal.Message == "No approved Change review policy exists for this project"
	case operatortool.BoardSessionHistory:
		return refusal.Code == "not_found" && refusal.Message == "No recorded session activity exists for this work item and attempt"
	default:
		return false
	}
}

func (s *mcpSmoke) settle(ctx context.Context, result map[string]any) (map[string]any, error) {
	for {
		if id, ok := result["id"].(string); ok && result["status"] != nil {
			s.fixtures["action_id"] = id
		}
		status, statusOK := result["status"].(string)
		if result["status"] != nil && !statusOK {
			return nil, errors.New("action status could not be decoded")
		}
		switch status {
		case "failed", "rejected", "cancelled", "pending_approval":
			return nil, fmt.Errorf("action %s: %v", status, result["result"])
		case "pending", "executing", "queued":
			id, idOK := result["id"].(string)
			if !idOK || id == "" {
				return nil, errors.New("action result has no id")
			}
			timer := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			if err := s.mcp.call(ctx, operatortool.ActionResult, map[string]any{"action_id": id}, &result); err != nil {
				return nil, err
			}
			s.called[operatortool.ActionResult] = true
		default:
			return result, nil
		}
	}
}

func (s *mcpSmoke) remember(tool string, value any) {
	dependencyRead := tool == operatortool.ListChanges || tool == operatortool.WorkRuns
	keep := func(key string, text string) {
		if dependencyRead || !slices.Contains(smokeDependencyFixtures, key) {
			s.rememberFixture(key, text)
		}
	}
	switch node := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(node)) {
			child := node[key]
			if text, ok := child.(string); ok && text != "" {
				if strings.HasSuffix(key, "_id") || key == "sha256" || key == "path" {
					keep(key, text)
				}
				if key == "id" || key == "attempt_id" {
					for _, kind := range []string{"runner", "machine", "workspace", "conversation", "attachment", "change", "version", "artifact", "action", "run", "recording"} {
						if strings.HasPrefix(text, kind+"_") {
							keep(kind+"_id", text)
						}
					}
					if strings.HasPrefix(text, "attempt_") {
						keep("native_attempt_id", text)
					}
				}
			}
			s.remember(tool, child)
		}
	case []any:
		for _, child := range node {
			s.remember(tool, child)
		}
	}
}

func (s *mcpSmoke) rememberFixture(key string, value any) {
	if _, found := s.fixtures[key]; !found {
		s.fixtures[key] = value
	}
}

func (s *mcpSmoke) rememberRead(name string, value any) {
	switch node := value.(type) {
	case map[string]any:
		if name == "list_project_conversations" {
			if id, ok := node["id"].(string); ok && strings.HasPrefix(id, "conv_") {
				s.rememberFixture("conversation_id", id)
			}
		}
		if name == operatortool.WorkItem {
			body, bodyOK := node["body"].(string)
			organization, organizationOK := s.fixtures["organization_id"].(string)
			if bodyOK && organizationOK {
				if refs := attachment.References(body, organization, s.project); len(refs) > 0 {
					s.rememberFixture("issue_attachment_id", refs[0].ID)
				}
			}
		}
		if name == "get_conversation" {
			if id, ok := node["id"].(string); ok && strings.HasPrefix(id, "att_") {
				s.rememberFixture("conversation_attachment_id", id)
			}
		}
		if name == operatortool.WorkRuns {
			if id, ok := node["attempt_id"].(string); ok && strings.HasPrefix(id, "attempt_") {
				s.rememberFixture("attempt_runner_id", node["runner_id"])
			}
		}
		if name == operatortool.ArtifactReferences {
			if id, ok := node["artifact_id"].(string); ok && id == s.fixtures["artifact_id"] {
				if revision, ok := node["revision"].(float64); ok {
					s.rememberFixture("artifact_revision", revision)
				}
			}
		}
		if name == operatortool.ListChanges {
			if id, ok := node["current_version_id"].(string); ok && id != "" {
				s.rememberFixture("version_id", id)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(node)) {
			s.rememberRead(name, node[key])
		}
	case []any:
		for _, child := range node {
			s.rememberRead(name, child)
		}
	}
}

func smokeRevision(value map[string]any) (int64, error) {
	switch revision := value["revision"].(type) {
	case string:
		return strconv.ParseInt(revision, 10, 64)
	case float64:
		if revision == float64(int64(revision)) {
			return int64(revision), nil
		}
	}
	if raw, ok := value["result"].(string); ok {
		var receipt map[string]any
		if json.Unmarshal([]byte(raw), &receipt) == nil {
			return smokeRevision(receipt)
		}
	}
	return 0, errors.New("receipt lacks a decodable revision")
}

func smokeRevisionArgument(schema smokeSchema, revision int64) (any, error) {
	switch schema.Type {
	case "string":
		return strconv.FormatInt(revision, 10), nil
	case "integer":
		return revision, nil
	default:
		return nil, fmt.Errorf("expected_revision advertises unsupported type %v", schema.Type)
	}
}

func (s *mcpSmoke) mutate(ctx context.Context, name string, args map[string]any, previous int64) (map[string]any, int64, error) {
	definition, found := s.mcp.tools[name]
	if !found && slices.Contains(smokeHostedGaps, name) {
		fmt.Fprintf(s.output, "%s expected hosted gap (#615): absent from tools/list\n", name)
		s.called[name] = true
		s.gapped = append(s.gapped, name)
		return map[string]any{"expected_gap": true}, previous, nil
	}
	var schema smokeSchema
	if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
		return nil, previous, fmt.Errorf("%s: schema: %w", name, err)
	}
	args["project_id"] = s.project
	if s.item != "" {
		args["identifier"] = s.item
	}
	if fragment, found := schema.Properties["expected_revision"]; found {
		value, err := smokeRevisionArgument(fragment, previous)
		if err != nil {
			return nil, previous, fmt.Errorf("%s: %w", name, err)
		}
		args["expected_revision"] = value
	}
	result, err := s.call(ctx, name, args)
	if err != nil {
		return nil, previous, err
	}
	if name == operatortool.FileIssue {
		if data, ok := result["data"].(map[string]any); ok && data["possible_duplicates"] != nil {
			var challenge struct {
				Token   string `json:"challenge_token"`
				Matches []struct {
					Number int    `json:"number"`
					Title  string `json:"title"`
					State  string `json:"state"`
				} `json:"possible_duplicates"`
			}
			raw, encodeErr := json.Marshal(data)
			if encodeErr != nil {
				return nil, previous, fmt.Errorf("file_issue: duplicate challenge: %w", encodeErr)
			}
			if err := json.Unmarshal(raw, &challenge); err != nil || challenge.Token == "" || len(challenge.Matches) == 0 {
				return nil, previous, errors.New("file_issue: invalid duplicate challenge")
			}
			numbers := make([]int, 0, len(challenge.Matches))
			for _, match := range challenge.Matches {
				synthetic := strings.HasPrefix(match.Title, "MCP staging smoke ")
				if args["title"] == "MCP smoke dependency" {
					synthetic = match.Title == "MCP smoke dependency" && slices.ContainsFunc(s.states, func(state tracker.NativeState) bool {
						return state.Name == match.State && state.Terminal
					})
				}
				if match.Number <= 0 || !synthetic {
					return nil, previous, errors.New("file_issue: duplicate challenge is not limited to disposable smoke fixtures")
				}
				numbers = append(numbers, match.Number)
			}
			args["challenge_token"], args["not_duplicate_of"] = challenge.Token, numbers
			result, err = s.call(ctx, name, args)
			if err != nil {
				return nil, previous, err
			}
		}
	}
	if _, refused := result["expected_refusal"]; refused {
		return result, previous, nil
	}
	revision, err := smokeRevision(result)
	if err != nil || revision <= previous {
		return nil, previous, errors.Join(fmt.Errorf("%s: revision did not advance from %d: result=%v", name, previous, result), err)
	}
	return result, revision, nil
}

func (s *mcpSmoke) run(ctx context.Context) error {
	if err := smokePolicy(operatortool.Registry()); err != nil {
		return err
	}
	projects, err := s.call(ctx, "list_projects", map[string]any{})
	if err != nil {
		return err
	}
	raw, marshalErr := json.Marshal(projects["data"])
	if marshalErr != nil {
		return fmt.Errorf("list_projects: %w", marshalErr)
	}
	var page struct {
		Projects   []tracker.NativeProject `json:"projects"`
		NextCursor string                  `json:"next_cursor"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Projects) != 1 || page.NextCursor != "" {
		return errors.New("staging smoke key must authorize exactly one dedicated native smoke project")
	}
	project := page.Projects[0]
	if project.Profile != "native" {
		return errors.New("staging smoke requires a native project")
	}
	s.project = string(project.ID)
	s.states = project.States
	s.fixtures["project_id"] = s.project
	s.fixtures["organization_id"] = string(project.OrganizationID)
	first, second := "", ""
	for _, from := range s.states {
		if from.Name == "Triage" || from.Dispatchable || from.Terminal || from.OperatorOnly {
			continue
		}
		for _, to := range s.states {
			if to.Name != from.Name && !to.Dispatchable && !to.Terminal && !to.OperatorOnly && slices.Contains(from.Transitions, to.Name) {
				first, second = from.Name, to.Name
				break
			}
		}
		if first != "" {
			break
		}
	}
	if first == "" {
		return errors.New("smoke project needs a transition between two nondispatchable nonterminal states")
	}
	dependency, err := s.call(ctx, operatortool.WorkList, map[string]any{"project_id": s.project, "query": "MCP smoke dependency", "limit": 1})
	if err != nil {
		return err
	}
	related := smokeFindItem(dependency)
	if related == "" {
		result, _, createErr := s.mutate(ctx, operatortool.FileIssue, map[string]any{"title": "MCP smoke dependency", "state": first}, 0)
		if createErr != nil {
			return createErr
		}
		related = smokeFindItem(result)
	}
	created, revision, err := s.mutate(ctx, operatortool.FileIssue, map[string]any{"title": "MCP staging smoke " + s.prefix, "state": first}, 0)
	if err != nil {
		return err
	}
	s.item = smokeFindItem(created)
	s.revision = revision
	if s.item == "" {
		return errors.New("file_issue: receipt lacks native work item id")
	}
	s.fixtures["reference"] = related
	s.fixtures["work_item_id"] = related
	s.fixtures["identifier"] = s.item
	var failures []error
	contractBody := "## Acceptance criteria\nPersonal-key body saves confirm the contract.\n## Must not break\nService and runner keys cannot confirm contracts.\n## How we know it worked\nThe MCP smoke checks the confirmed sections."
	if _, err := s.call(ctx, operatortool.WorkItem, map[string]any{"project_id": s.project, "reference": related}); err != nil {
		failures = append(failures, err)
	}
	for _, step := range []struct {
		name string
		args map[string]any
	}{
		{operatortool.EditItem, map[string]any{"title": "MCP staging smoke edited " + s.prefix, "body": contractBody}},
		{operatortool.SetDependency, map[string]any{"related": related, "operation": "add"}},
		{operatortool.SetDependency, map[string]any{"related": related, "operation": "remove"}},
		{operatortool.MoveItem, map[string]any{"target_state": second}},
		{operatortool.SetPriority, map[string]any{"priority": "High"}},
		{operatortool.OrderItem, map[string]any{"queue_scope": "project", "state": second, "rank": "1"}},
		{operatortool.SetQueuePriority, map[string]any{"queue_scope": "project", "state": second, "queue_priority": "high"}},
	} {
		if step.name == operatortool.SetPriority {
			if _, found := s.mcp.tools[step.name]; !found {
				continue
			}
		}
		result, next, stepErr := s.mutate(ctx, step.name, step.args, s.revision)
		if stepErr != nil {
			failures = append(failures, stepErr)
			break
		}
		s.revision = next
		if step.name == operatortool.EditItem {
			raw, err := json.Marshal(result["data"])
			var issue tracker.NativeIssue
			if err != nil || json.Unmarshal(raw, &issue) != nil || issue.IssueContract == nil || !maps.Equal(issue.IssueContract.ConfirmedSections, config.IssueContractSectionDigests(contractBody)) {
				failures = append(failures, errors.New("edit_item: personal smoke key did not confirm issue_contract.confirmed_sections"))
			}
		}
	}
	comment, commentRevision, commentErr := s.mutate(ctx, operatortool.AddComment, map[string]any{"body": "MCP staging smoke comment"}, 0)
	if commentErr != nil {
		failures = append(failures, commentErr)
	} else {
		commentID, commentOK := comment["comment_id"].(string)
		if !commentOK || commentID == "" {
			failures = append(failures, errors.New("add_comment: receipt lacks comment_id"))
		}
		s.fixtures["comment_id"] = commentID
		_, _, editErr := s.mutate(ctx, operatortool.EditComment, map[string]any{"comment_id": commentID, "body": "MCP staging smoke edited comment"}, commentRevision)
		if editErr != nil {
			failures = append(failures, editErr)
		}
	}
	if err := s.integration(ctx); err != nil {
		failures = append(failures, err)
	}
	names := make([]string, 0, len(s.mcp.tools))
	for name := range s.mcp.tools {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		al, bl := strings.HasPrefix(a, "list_"), strings.HasPrefix(b, "list_")
		if al != bl {
			if al {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	skippedReads := map[string]bool{}
	pending := []string{}
	for _, name := range names {
		tool := s.mcp.tools[name]
		if slices.Contains(smokeSkipped, name) {
			fmt.Fprintf(s.output, "%s skipped: external or operator mutation\n", name)
			continue
		}
		if reason, skipped := smokeReadSkips[name]; skipped {
			fmt.Fprintf(s.output, "%s skipped: %s\n", name, reason)
			continue
		}
		if tool.Annotations.ReadOnly && !s.called[name] {
			pending = append(pending, name)
		}
	}
	for len(pending) > 0 {
		deferred := []string{}
		madeCall := false
		for _, name := range pending {
			args, argErr := s.arguments(s.mcp.tools[name])
			if errors.Is(argErr, errSmokeFixture) {
				deferred = append(deferred, name)
				continue
			}
			if argErr != nil {
				failures = append(failures, argErr)
				fmt.Fprintln(s.output, argErr)
				continue
			}
			madeCall = true
			if _, callErr := s.call(ctx, name, args); callErr != nil {
				failures = append(failures, callErr)
			}
		}
		if !madeCall {
			for _, name := range deferred {
				_, argErr := s.arguments(s.mcp.tools[name])
				skippedReads[name] = true
				fmt.Fprintf(s.output, "%s skipped: %v\n", name, argErr)
			}
			break
		}
		pending = deferred
	}

	archived, next, archiveErr := s.mutate(ctx, operatortool.ArchiveItem, map[string]any{}, s.revision)
	if archiveErr != nil {
		failures = append(failures, archiveErr)
	} else if archived["expected_gap"] != true {
		s.revision = next
		_, next, restoreErr := s.mutate(ctx, operatortool.RestoreItem, map[string]any{}, s.revision)
		if restoreErr != nil {
			failures = append(failures, restoreErr)
		} else {
			s.revision = next
			_, _, cleanupErr := s.mutate(ctx, operatortool.ArchiveItem, map[string]any{}, s.revision)
			if cleanupErr != nil {
				failures = append(failures, cleanupErr)
			}
		}
	} else {
		fmt.Fprintln(s.output, "restore_item expected hosted gap (#615): archive cycle unavailable")
		for _, from := range s.states {
			if from.Name != second {
				continue
			}
			for _, to := range s.states {
				if !to.Terminal || !slices.Contains(from.Transitions, to.Name) {
					continue
				}
				_, _, cleanupErr := s.mutate(ctx, operatortool.MoveItem, map[string]any{"target_state": to.Name}, s.revision)
				if cleanupErr != nil {
					failures = append(failures, cleanupErr)
				}
				break
			}
		}
	}
	for _, name := range names {
		if !s.called[name] && !skippedReads[name] && !slices.Contains(smokeSkipped, name) && smokeReadSkips[name] == "" && name != operatortool.RestoreItem {
			failures = append(failures, fmt.Errorf("%s: non-skipped tool was not exercised", name))
		}
	}
	return smokeVerdict(s.output, failures, s.called, s.gapped, s.knownGaps)
}

func smokeVerdict(output io.Writer, failures []error, called map[string]bool, gapped []string, gaps map[string]string) error {
	failed := map[string]bool{}
	for _, name := range gapped {
		failed[name] = true
	}
	var blocking []error
	for _, failure := range failures {
		name, _, _ := strings.Cut(failure.Error(), ":")
		name = strings.TrimSuffix(name, " schema")
		if owner, known := gaps[name]; known {
			failed[name] = true
			fmt.Fprintf(output, "%s known gap (%s): %v\n", name, owner, failure)
			continue
		}
		blocking = append(blocking, failure)
	}
	for _, name := range slices.Sorted(maps.Keys(gaps)) {
		if called[name] && !failed[name] {
			blocking = append(blocking, fmt.Errorf("%s: known gap %s now passes; remove it from smokeKnownGaps", name, gaps[name]))
		}
	}
	return errors.Join(blocking...)
}

func smokeFindItem(value any) string {
	switch node := value.(type) {
	case map[string]any:
		for _, key := range []string{"work_item_id", "resource_id"} {
			if text, ok := node[key].(string); ok && strings.HasPrefix(text, "wi_") {
				return text
			}
		}
		for _, child := range node {
			if id := smokeFindItem(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range node {
			if id := smokeFindItem(child); id != "" {
				return id
			}
		}
	}
	return ""
}

func (s *mcpSmoke) arguments(tool operatortool.Definition) (map[string]any, error) {
	var schema smokeSchema
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		return nil, fmt.Errorf("%s: schema: %w", tool.Name, err)
	}
	if tool.Name == operatortool.RunnerProjectDiagnostics {
		schema.Required = append(schema.Required, "runner_id")
	}
	for _, alternatives := range []*[]smokeSchema{&schema.AnyOf, &schema.OneOf} {
		for _, candidate := range *alternatives {
			available := true
			for _, key := range candidate.Required {
				if strings.HasSuffix(key, "_id") {
					fixture, found := s.fixtures[key]
					if !found || !smokeFixtureType(schema.Properties[key], fixture) {
						available = false
						break
					}
				}
			}
			if available {
				*alternatives = []smokeSchema{candidate}
				break
			}
		}
	}
	value, err := smokeValue(schema, false)
	if err != nil {
		return nil, fmt.Errorf("%s: schema sample: %w", tool.Name, err)
	}
	args, objectOK := value.(map[string]any)
	if !objectOK {
		return nil, fmt.Errorf("%s: input schema does not describe an object", tool.Name)
	}
	fixtures := maps.Clone(s.fixtures)
	switch tool.Name {
	case "get_conversation_attachment":
		fixtures["attachment_id"] = fixtures["conversation_attachment_id"]
	case operatortool.ReadAttachment, operatortool.ReadAttachmentMetadata:
		fixtures["attachment_id"] = fixtures["issue_attachment_id"]
	case operatortool.GetArtifactReference:
		fixtures["revision"] = fixtures["artifact_revision"]
	case operatortool.GitHubScopeTimings, operatortool.RunnerProjectDiagnostics:
		fixtures["runner_id"] = fixtures["attempt_runner_id"]
		if fixtures["runner_id"] == nil {
			return nil, fmt.Errorf("%s: smoke project lacks the dependency attempt's runner_id fixture: %w", tool.Name, errSmokeFixture)
		}
	}
	for key := range args {
		if fixture, found := fixtures[key]; found && fixture != nil && smokeFixtureType(schema.Properties[key], fixture) {
			args[key] = fixture
			continue
		}
		if strings.HasSuffix(key, "_id") || key == "path" || key == "reference" || tool.Name == operatortool.GetArtifactReference && key == "revision" {
			return nil, fmt.Errorf("%s: advertised %s=%s; smoke project lacks a %s fixture: %w", tool.Name, key, tool.InputSchema, key, errSmokeFixture)
		}
	}
	if tool.Name == "list_project_conversations" {
		args["query"] = "MCP smoke conversation"
		args["limit"] = int64(1)
	}
	if _, found := schema.Properties["project_id"]; found {
		args["project_id"] = s.project
	}

	if tool.Name == operatortool.ActionResult {
		args["action_id"] = s.fixtures["action_id"]
	}
	return args, nil
}

func (s *mcpSmoke) integration(ctx context.Context) error {
	result, err := s.call(ctx, "get_project_integration", map[string]any{"project_id": s.project})
	if err != nil {
		return err
	}
	data, ok := result["data"].(map[string]any)
	if !ok {
		return errors.New("get_project_integration: missing data")
	}
	revision, err := smokeRevision(data)
	if err != nil {
		return fmt.Errorf("get_project_integration: %w", err)
	}
	var schema smokeSchema
	if err := json.Unmarshal(s.mcp.tools["update_project_integration"].InputSchema, &schema); err != nil {
		return err
	}
	input := map[string]any{}
	for _, key := range []string{"intake", "projection", "repository_enabled"} {
		input[key] = data[key]
	}
	if input["intake"] == "automatic" {
		delete(input, "intake")
	}
	value, err := smokeRevisionArgument(schema.Properties["input"].Properties["expected_revision"], revision)
	if err != nil {
		return err
	}
	input["expected_revision"] = value
	if _, err = s.call(ctx, "update_project_integration", map[string]any{"project_id": s.project, "input": input}); err != nil {
		return err
	}
	after, err := s.call(ctx, "get_project_integration", map[string]any{"project_id": s.project})
	if err != nil {
		return err
	}
	current, ok := after["data"].(map[string]any)
	if !ok {
		return errors.New("get_project_integration: missing updated data")
	}
	next, err := smokeRevision(current)
	if err != nil || next <= revision {
		return errors.Join(fmt.Errorf("update_project_integration: revision did not advance from %d", revision), err)
	}
	for _, key := range []string{"intake", "projection", "repository_enabled"} {
		if current[key] != data[key] {
			return fmt.Errorf("update_project_integration: unchanged %s was modified", key)
		}
	}
	name, ok := current["name"].(string)
	if !ok || name == "" {
		return errors.New("get_project_integration: missing project name")
	}
	if err := json.Unmarshal(s.mcp.tools["rename_project"].InputSchema, &schema); err != nil {
		return err
	}
	value, err = smokeRevisionArgument(schema.Properties["expected_revision"], next)
	if err != nil {
		return err
	}
	if _, err := s.call(ctx, "rename_project", map[string]any{"organization_id": s.fixtures["organization_id"], "project_id": s.project, "name": name, "expected_revision": value}); err != nil {
		return err
	}
	renamed, err := s.call(ctx, "get_project_integration", map[string]any{"project_id": s.project})
	if err != nil {
		return err
	}
	saved, ok := renamed["data"].(map[string]any)
	if !ok {
		return errors.New("rename_project: missing updated data")
	}
	revision, err = smokeRevision(saved)
	if err != nil || revision <= next {
		return errors.Join(errors.New("rename_project: revision did not advance"), err)
	}
	for _, key := range []string{"name", "intake", "projection", "repository_enabled"} {
		if saved[key] != current[key] {
			return fmt.Errorf("rename_project: unchanged %s was modified", key)
		}
	}
	if err := json.Unmarshal(s.mcp.tools["set_project_icon"].InputSchema, &schema); err != nil {
		return err
	}
	value, err = smokeRevisionArgument(schema.Properties["expected_revision"], revision)
	if err != nil {
		return err
	}
	icon := map[string]any{"kind": "lucide", "name": "rocket", "color": "blue"}
	if _, err := s.call(ctx, "set_project_icon", map[string]any{"organization_id": s.fixtures["organization_id"], "project_id": s.project, "icon": icon, "expected_revision": value}); err != nil {
		return err
	}
	result, err = s.call(ctx, "get_project_integration", map[string]any{"project_id": s.project})
	if err != nil {
		return err
	}
	updated, ok := result["data"].(map[string]any)
	if !ok {
		return errors.New("set_project_icon: missing updated data")
	}
	next, err = smokeRevision(updated)
	if err != nil || next <= revision {
		return errors.Join(errors.New("set_project_icon: revision did not advance"), err)
	}
	chosen, ok := updated["project_icon"].(map[string]any)
	if !ok || !maps.Equal(chosen, icon) {
		return errors.New("set_project_icon: saved icon does not match")
	}
	for _, key := range []string{"name", "intake", "projection", "repository_enabled"} {
		if updated[key] != saved[key] {
			return fmt.Errorf("set_project_icon: unchanged %s was modified", key)
		}
	}
	return nil
}

func smokeFixtureType(schema smokeSchema, value any) bool {
	switch schema.Type {
	case "string":
		_, ok := value.(string)
		return ok
	case "integer":
		switch value.(type) {
		case int64, int, float64:
			return true
		}
		return false
	default:
		return true
	}
}

func smokeEndpoint(raw, environment string) (string, error) {
	host, known := smokeHosts[environment]
	endpoint, err := url.Parse(strings.TrimSpace(raw))
	if !known || err != nil || endpoint.Scheme != "https" || endpoint.Host != host || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || !strings.HasSuffix(endpoint.Path, "/mcp") {
		return "", fmt.Errorf("DETENT_MCP_URL must be the copied MCP endpoint on %s for the %s smoke tenant", host, environment)
	}
	return endpoint.String(), nil
}
