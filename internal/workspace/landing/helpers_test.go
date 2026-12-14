package landing_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/landing"
)

const (
	landingReviewThreadsQuery  = `query NativeLandingReviewThreads($owner:String!,$name:String!,$number:Int!,$after:String){repository(owner:$owner,name:$name){pullRequest(number:$number){number headRefOid baseRefName headRepository{nameWithOwner} repository{nameWithOwner} reviewThreads(first:100,after:$after){pageInfo{hasNextPage endCursor} nodes{id isResolved path line originalLine comments(first:50){pageInfo{hasNextPage} nodes{body author{__typename login}}}}}}}}`
	landingReviewThreadReply   = `mutation NativeLandingReviewThreadReply($thread:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$thread,body:$body}){comment{id}}}`
	landingReviewThreadResolve = `mutation NativeLandingReviewThreadResolve($thread:ID!){resolveReviewThread(input:{threadId:$thread}){thread{id isResolved}}}`
)

type githubLandingPull struct {
	Number   int    `json:"number"`
	Body     string `json:"body"`
	State    string `json:"state"`
	Merged   bool   `json:"merged"`
	MergedAt string `json:"merged_at"`
	Head     struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

type githubLandingMerge struct {
	Merged bool   `json:"merged"`
	SHA    string `json:"sha"`
}

type validationProcessFixture struct {
	started  func(procgroup.Identity) error
	finished func(gate.CommandResult, error) error
}

func (f validationProcessFixture) Started(_ context.Context, identity procgroup.Identity) error {
	if f.started == nil {
		return nil
	}
	return f.started(identity)
}

func (f validationProcessFixture) Finished(_ context.Context, result gate.CommandResult, err error) error {
	if f.finished == nil {
		return nil
	}
	return f.finished(result, err)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func runGitAt(ctx context.Context, dir string, args ...string) (string, error) {
	return gitexec.Run(ctx, dir, args...)
}

func remoteBranchHead(ctx context.Context, path, remote, branch string) (string, bool, error) {
	return gitexec.RemoteBranchHead(ctx, path, remote, branch)
}

func validLandingHead(head string) bool {
	return gitexec.ValidHead(head)
}

func keptLanding(ctx context.Context, workspacePath, head, targetRef string) (workspace.LandResult, bool) {
	if err := landing.PreserveLandingRecord(ctx, workspacePath); err != nil {
		return workspace.LandResult{}, false
	}
	var recordPath string
	if landing.IsLandingWorkspacePath(workspacePath) {
		dir, err := gitexec.Run(ctx, workspacePath, "rev-parse", "--git-common-dir")
		if err != nil {
			return workspace.LandResult{}, false
		}
		dir = strings.TrimSpace(dir)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workspacePath, dir)
		}
		digest := sha256.Sum256([]byte(filepath.Clean(workspacePath)))
		recordPath = filepath.Join(filepath.Clean(dir), fmt.Sprintf("detent-landing-%x.json", digest))
	} else {
		dir, err := gitexec.Run(ctx, workspacePath, "rev-parse", "--git-dir")
		if err != nil {
			return workspace.LandResult{}, false
		}
		dir = strings.TrimSpace(dir)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workspacePath, dir)
		}
		recordPath = filepath.Join(dir, "detent-landing.json")
	}
	raw, err := os.ReadFile(recordPath)
	if err != nil {
		return workspace.LandResult{}, false
	}
	var record struct {
		HeadSHA string               `json:"head_sha"`
		Result  workspace.LandResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &record); err != nil || !strings.EqualFold(record.HeadSHA, head) || record.Result.MergeSHA == "" {
		return workspace.LandResult{}, false
	}
	if _, err := gitexec.Run(ctx, workspacePath, "merge-base", "--is-ancestor", record.Result.MergeSHA, targetRef); err != nil {
		return workspace.LandResult{}, false
	}
	return record.Result, true
}

func githubLandingRepository(repository string) (string, string, bool) {
	return landing.GitHubLandingRepository(repository)
}

func reviewThreadsPage(next string, nodes ...string) string {
	return `{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":` + map[bool]string{true: "true", false: "false"}[next != ""] + `,"endCursor":"` + next + `"},"nodes":[` + strings.Join(nodes, ",") + `]}}}}`
}

func reviewThreadNode(id string, resolved bool, author, typename, body string, replies ...string) string {
	comments := []any{map[string]any{"body": body, "author": map[string]any{"__typename": typename, "login": author}}}
	for _, reply := range replies {
		comments = append(comments, map[string]any{"body": reply, "author": map[string]any{"__typename": "User", "login": "example-user"}})
	}
	encoded, _ := json.Marshal(map[string]any{"id": id, "isResolved": resolved, "path": "web/app.ts", "line": 7, "comments": map[string]any{"nodes": comments}})
	return string(encoded)
}
