package approvedinputs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing/fstest"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/knowledge"
	"github.com/digitaldrywood/detent/internal/runner/prompt"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

type Error struct {
	Kind     string
	Path     string
	Revision string
	Err      error
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("approved ")
	if e.Kind != "" {
		b.WriteString(e.Kind)
		b.WriteByte(' ')
	}
	b.WriteString("input unavailable")
	if e.Path != "" {
		b.WriteString(" (")
		b.WriteString(e.Path)
		b.WriteByte(')')
	}
	if e.Revision != "" {
		b.WriteString(" at revision ")
		b.WriteString(e.Revision)
	}
	if e.Err != nil {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *Error) Unwrap() error {
	return e.Err
}

func (e *Error) NativeTerminalFailure() tracker.NativeTerminalFailure {
	message := e.Error()
	return tracker.NativeTerminalFailure{
		ErrorClass: "issue_configuration",
		Stage:      "pre_provider",
		Summary:    message,
		Error:      message,
	}
}

type Result struct {
	Revision     string
	Knowledge    []knowledge.ResolvedSource
	Skills       skills.Result
	SkillBytes   map[string][]byte
	Lessons      []byte
	LessonsPath  string
	Pricing      budget.PricingTable
	PricingPath  string
	PricingBytes []byte
}

func (r Result) ApplyPromptOptions(opts *prompt.PromptOptions) {
	if opts == nil {
		return
	}
	opts.UseResolvedKnowledge = true
	opts.ResolvedKnowledge = r.Knowledge
	if len(r.Skills.Skills) > 0 {
		resolvedSkills := make([]prompt.ResolvedSkill, 0, len(r.Skills.Skills))
		for _, skill := range r.Skills.Skills {
			resolvedSkills = append(resolvedSkills, prompt.ResolvedSkill{
				Name:        skill.Name,
				Description: skill.Description,
				WhenToUse:   skill.WhenToUse,
				Aliases:     append([]string(nil), skill.Aliases...),
				Path:        skill.BodyPath,
				Content:     string(r.SkillBytes[skill.BodyPath]),
			})
		}
		opts.ResolvedSkills = resolvedSkills
	}
	if len(r.Lessons) > 0 {
		opts.ResolvedLessons = &prompt.ResolvedLessons{
			Path:    r.LessonsPath,
			Content: string(r.Lessons),
		}
	}
}

type pricingContextKey struct{}

func WithPricing(ctx context.Context, pricing budget.PricingTable) context.Context {
	if pricing == nil {
		pricing = budget.DefaultPricingTable()
	}
	return context.WithValue(ctx, pricingContextKey{}, pricing)
}

func PricingFromContext(ctx context.Context) budget.PricingTable {
	if ctx == nil {
		return nil
	}
	pricing, ok := ctx.Value(pricingContextKey{}).(budget.PricingTable)
	if !ok {
		return nil
	}
	return pricing
}

func effectiveCustomPricingPath(cfg config.Config) string {
	pricingPath := strings.TrimSpace(cfg.Budget.PricingPath)
	if pricingPath == "" || pricingPath == budget.DefaultPricingPath {
		agentPath := strings.TrimSpace(cfg.Agent.Budget.PricingPath)
		if agentPath != "" && agentPath != budget.DefaultPricingPath {
			pricingPath = agentPath
		} else {
			return ""
		}
	}
	return pricingPath
}

func Resolve(ctx context.Context, workspacePath string, workflow config.Workflow) (result Result, resultErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := workflow.Config
	revision := resolvePinnedRevision(workflow)

	needKnowledge := cfg.Agent.Knowledge.Enabled && len(cfg.Agent.Knowledge.Sources) > 0
	needLessons := cfg.Agent.Lessons.Enabled
	skillsPathRaw := strings.TrimSpace(cfg.Agent.Skills.Path)
	needSkills := cfg.Agent.Skills.Enabled
	customSkillsPath := needSkills && skillsPathRaw != "" && skillsPathRaw != skills.DefaultPath
	if skillsPathRaw == "" {
		skillsPathRaw = skills.DefaultPath
	}
	pricingPathRaw := effectiveCustomPricingPath(cfg)
	needPricing := pricingPathRaw != ""

	result = Result{Revision: revision}
	if !needKnowledge && !needLessons && !needSkills && !needPricing {
		return result, nil
	}
	requiredInput := needKnowledge || needLessons || customSkillsPath || needPricing
	if revision == "" {
		if requiredInput {
			return Result{}, &Error{
				Kind: "revision",
				Err:  errors.New("authorized project revision is required for approved inputs"),
			}
		}
		return result, nil
	}
	if strings.TrimSpace(workspacePath) == "" {
		if requiredInput {
			return Result{}, &Error{
				Kind:     "workspace",
				Revision: revision,
				Err:      errors.New("workspace path is empty"),
			}
		}
		return result, nil
	}

	if err := ensureGitRevision(ctx, workspacePath, revision); err != nil {
		if requiredInput {
			return Result{}, &Error{
				Kind:     "revision",
				Revision: revision,
				Err:      err,
			}
		}
		return result, nil
	}
	readBlob := func(relPath string) ([]byte, error) {
		return readGitBlob(ctx, workspacePath, revision, relPath)
	}
	readSkillsDir := func(relDir string) (fstest.MapFS, map[string][]byte, error) {
		return readGitSkillsDir(ctx, workspacePath, revision, relDir)
	}

	if needKnowledge {
		resolvedSources := make([]knowledge.ResolvedSource, 0, len(cfg.Agent.Knowledge.Sources))
		for _, source := range cfg.Agent.Knowledge.Sources {
			relPath, ok := config.SanitizeNativeRepoPath(source.Path)
			if !ok {
				return Result{}, &Error{
					Kind:     "knowledge",
					Path:     strings.TrimSpace(source.Path),
					Revision: revision,
					Err:      errors.New("path must be repository-relative"),
				}
			}
			raw, err := readBlob(relPath)
			if err != nil {
				return Result{}, &Error{
					Kind:     "knowledge",
					Path:     relPath,
					Revision: revision,
					Err:      err,
				}
			}
			resolvedSources = append(resolvedSources, knowledge.ResolvedSource{
				Name:    source.Name,
				Path:    relPath,
				Content: string(raw),
			})
		}
		result.Knowledge = resolvedSources
	}

	if needSkills {
		relDir, ok := config.SanitizeNativeRepoPath(skillsPathRaw)
		if !ok {
			return Result{}, &Error{
				Kind:     "skills",
				Path:     skillsPathRaw,
				Revision: revision,
				Err:      errors.New("path must be repository-relative"),
			}
		}
		mapFS, skillBytes, err := readSkillsDir(relDir)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			if customSkillsPath {
				return Result{}, &Error{
					Kind:     "skills",
					Path:     relDir,
					Revision: revision,
					Err:      os.ErrNotExist,
				}
			}
		} else if err != nil {
			return Result{}, &Error{
				Kind:     "skills",
				Path:     relDir,
				Revision: revision,
				Err:      err,
			}
		} else {
			loaded, err := skills.LoadFS(mapFS, skills.Options{
				Path:              relDir,
				MaxSkillsInPrompt: cfg.Agent.Skills.MaxSkillsInPrompt,
			})
			if err != nil {
				return Result{}, &Error{
					Kind:     "skills",
					Path:     relDir,
					Revision: revision,
					Err:      err,
				}
			}
			result.Skills = loaded
			result.SkillBytes = skillBytes
		}
	}

	if needLessons {
		lessonsPathRaw := strings.TrimSpace(cfg.Agent.Lessons.Path)
		if lessonsPathRaw == "" {
			lessonsPathRaw = ".detent/lessons.md"
		}
		relPath, ok := config.SanitizeNativeRepoPath(lessonsPathRaw)
		if !ok {
			return Result{}, &Error{
				Kind:     "lessons",
				Path:     lessonsPathRaw,
				Revision: revision,
				Err:      errors.New("path must be repository-relative"),
			}
		}
		raw, err := readBlob(relPath)
		if err != nil {
			return Result{}, &Error{
				Kind:     "lessons",
				Path:     relPath,
				Revision: revision,
				Err:      err,
			}
		}
		result.Lessons = raw
		result.LessonsPath = relPath
	}

	if needPricing {
		if err := result.readPricing(ctx, workspacePath, pricingPathRaw); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

func ResolvePricing(ctx context.Context, repository string, workflow config.Workflow) (budget.PricingTable, error) {
	pricingPath := effectiveCustomPricingPath(workflow.Config)
	if pricingPath == "" {
		return budget.DefaultPricingTable(), nil
	}
	revision := resolvePinnedRevision(workflow)
	if revision == "" {
		return nil, &Error{Kind: "revision", Err: errors.New("authorized project revision is required for approved inputs")}
	}
	if repository == "" {
		return nil, &Error{Kind: "workspace", Revision: revision, Err: errors.New("project repository is unavailable")}
	}
	if err := ensureGitRevision(ctx, repository, revision); err != nil {
		return nil, &Error{Kind: "revision", Revision: revision, Err: err}
	}
	result := Result{Revision: revision}
	if err := result.readPricing(ctx, repository, pricingPath); err != nil {
		return nil, err
	}
	return result.Pricing, nil
}

func (r *Result) readPricing(ctx context.Context, repository, pricingPath string) error {
	relPath, ok := config.SanitizeNativeRepoPath(pricingPath)
	if !ok {
		return &Error{Kind: "pricing", Revision: r.Revision, Err: errors.New("path must be repository-relative")}
	}
	raw, err := readGitBlob(ctx, repository, r.Revision, relPath)
	if err != nil {
		return &Error{Kind: "pricing", Path: relPath, Revision: r.Revision, Err: err}
	}
	table, err := budget.DecodePricing(raw)
	if err != nil {
		return &Error{Kind: "pricing", Path: relPath, Revision: r.Revision, Err: fmt.Errorf("decode pricing: %w", err)}
	}
	r.Pricing = table
	r.PricingPath = relPath
	r.PricingBytes = raw
	return nil
}

func readPinnedGitBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	out, err := gitexec.ReadPublicationSource(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

func resolvePinnedRevision(workflow config.Workflow) string {
	cfg := workflow.Config
	if cfg.Policy.Workflow != nil {
		if rev := strings.TrimSpace(cfg.Policy.Workflow.Revision); isGitCommitSHA(rev) {
			return rev
		}
	}
	sourceHash := strings.TrimSpace(workflow.SourceHash)
	if rev := strings.TrimSpace(workflow.Definition.Revision); rev != "" && rev != sourceHash && isGitCommitSHA(rev) {
		return rev
	}
	if rev := strings.TrimSpace(cfg.Policy.SourceRevision); rev != "" && rev != sourceHash && isGitCommitSHA(rev) {
		return rev
	}
	return ""
}

func isGitCommitSHA(value string) bool {
	if len(value) != 40 {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func ensureGitRevision(ctx context.Context, dir, revision string) error {
	if _, err := readPinnedGitBytes(ctx, dir, "cat-file", "-e", revision+"^{commit}"); err == nil {
		return nil
	}
	release, err := workspace.AcquireGitCommonDirLock(ctx, dir)
	if err != nil {
		return fmt.Errorf("pinned commit unavailable: %w", err)
	}
	defer release()
	if _, err := readPinnedGitBytes(ctx, dir, "cat-file", "-e", revision+"^{commit}"); err == nil {
		return nil
	}
	_, fetchErr := gitexec.Run(ctx, dir, "fetch", "--no-write-fetch-head", "--no-tags", "origin", revision)
	if _, err := readPinnedGitBytes(ctx, dir, "cat-file", "-e", revision+"^{commit}"); err != nil {
		if fetchErr != nil {
			return fmt.Errorf("pinned commit unavailable: %w", errors.Join(err, fetchErr))
		}
		return fmt.Errorf("pinned commit unavailable: %w", err)
	}
	return nil
}

type gitTreeEntry struct {
	mode string
	kind string
	oid  string
	name string
}

func parseGitTreeEntries(raw []byte) []gitTreeEntry {
	var entries []gitTreeEntry
	for _, record := range bytes.Split(raw, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		header, name, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(header))
		if len(fields) != 3 {
			continue
		}
		entries = append(entries, gitTreeEntry{
			mode: fields[0],
			kind: fields[1],
			oid:  fields[2],
			name: string(name),
		})
	}
	return entries
}

func readGitBlob(ctx context.Context, dir, revision, relPath string) ([]byte, error) {
	rawTree, err := readPinnedGitBytes(ctx, dir, "--literal-pathspecs", "ls-tree", "-z", revision, "--", relPath)
	if err != nil {
		return nil, err
	}
	entries := parseGitTreeEntries(rawTree)
	if len(entries) == 0 {
		return nil, os.ErrNotExist
	}
	entry := entries[0]
	if entry.kind != "blob" || (entry.mode != "100644" && entry.mode != "100755") {
		return nil, fmt.Errorf("entry is not a regular file (mode %s, type %s)", entry.mode, entry.kind)
	}
	return readPinnedGitBytes(ctx, dir, "cat-file", "blob", entry.oid)
}

func readGitSkillsDir(ctx context.Context, dir, revision, relDir string) (fstest.MapFS, map[string][]byte, error) {
	dirTree, err := readPinnedGitBytes(ctx, dir, "--literal-pathspecs", "ls-tree", "-z", revision, "--", relDir)
	if err != nil {
		return nil, nil, err
	}
	dirEntries := parseGitTreeEntries(dirTree)
	if len(dirEntries) == 0 {
		return nil, nil, os.ErrNotExist
	}
	if dirEntries[0].kind != "tree" {
		return nil, nil, fmt.Errorf("entry is not a directory (type %s)", dirEntries[0].kind)
	}
	childrenRaw, err := readPinnedGitBytes(ctx, dir, "--literal-pathspecs", "ls-tree", "-z", revision, "--", relDir+"/")
	if err != nil {
		return nil, nil, err
	}
	mapFS := fstest.MapFS{
		relDir: &fstest.MapFile{Mode: fs.ModeDir | 0o755},
	}
	skillBytes := make(map[string][]byte)
	for _, entry := range parseGitTreeEntries(childrenRaw) {
		if entry.kind != "blob" || (entry.mode != "100644" && entry.mode != "100755") {
			continue
		}
		if strings.ToLower(path.Ext(entry.name)) != ".md" {
			continue
		}
		raw, err := readPinnedGitBytes(ctx, dir, "cat-file", "blob", entry.oid)
		if err != nil {
			return nil, nil, err
		}
		mapFS[entry.name] = &fstest.MapFile{Data: raw, Mode: 0o644}
		skillBytes[entry.name] = raw
	}
	return mapFS, skillBytes, nil
}
