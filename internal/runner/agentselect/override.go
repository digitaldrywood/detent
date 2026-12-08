package agentselect

import (
	"context"
	"fmt"
	"strings"

	"github.com/digitaldrywood/detent/internal/agentoverride"
	"github.com/digitaldrywood/detent/internal/connector"
)

type ModelCatalogProvider[P any] interface {
	ListModels(context.Context, P) ([]AgentModel, error)
}

type DefaultModelProvider[P any] interface {
	DefaultModel(context.Context, P) (string, error)
}

type AgentModel struct {
	ID                        string
	Model                     string
	Default                   bool
	Upgrade                   string
	SupportedReasoningEfforts []string
}

type AgentOverrideRejection struct {
	Field  string
	Value  string
	Reason string
}

type ResolvedOverride struct {
	Model      string
	Effort     string
	Rejections []AgentOverrideRejection
}

type effortCandidate struct {
	Field           string
	Effort          string
	RequiresCatalog bool
}

func resolveAgentOverride[P any](
	ctx context.Context,
	issue connector.Issue,
	process P,
	baseModel string,
	role string,
	projectEffort effortCandidate,
	backend any,
) (ResolvedOverride, error) {
	baseModel = strings.TrimSpace(baseModel)
	result := ResolvedOverride{Model: baseModel}
	override, found, err := agentoverride.FromIssueBody(issue.Description)
	if found && err != nil {
		result.Rejections = append(result.Rejections, AgentOverrideRejection{
			Field:  "block",
			Reason: err.Error(),
		})
		override = agentoverride.Override{}
	}
	override.Model, _ = override.ModelForRole(role)
	efforts := effortCandidates(override, role, projectEffort)
	if override.Model == "" && len(efforts) == 0 {
		return result, nil
	}

	provider, ok := backend.(ModelCatalogProvider[P])
	if !ok {
		return resolveWithoutAgentCatalog(result, override.Model, efforts, "selected backend does not advertise a model catalog"), nil
	}
	models, err := provider.ListModels(ctx, process)
	if err != nil {
		result.Rejections = nil
		return result, fmt.Errorf("agent override validation: model catalog unavailable: %w", err)
	}

	var effectiveModel AgentModel
	modelFound := false
	if override.Model != "" {
		requested, ok := findAgentModel(models, override.Model)
		if ok && strings.TrimSpace(requested.Upgrade) == "" {
			effectiveModel = requested
			modelFound = true
			result.Model = CanonicalAgentModel(requested, override.Model)
		} else {
			reason := "model is not available from the selected backend"
			if ok {
				reason = fmt.Sprintf("model is retired; use %q", strings.TrimSpace(requested.Upgrade))
			}
			result.Rejections = append(result.Rejections, AgentOverrideRejection{
				Field:  "model",
				Value:  override.Model,
				Reason: reason,
			})
		}
	}

	if len(efforts) == 0 {
		return result, nil
	}
	if !modelFound {
		effectiveBaseModel := baseModel
		if effectiveBaseModel == "" {
			defaultProvider, ok := backend.(DefaultModelProvider[P])
			if !ok {
				rejectEffortCandidates(&result, efforts, "selected backend does not advertise its effective default model")
				return result, nil
			}
			effectiveBaseModel, err = defaultProvider.DefaultModel(ctx, process)
			if err != nil {
				rejectEffortCandidates(&result, efforts, "effective default model unavailable: "+err.Error())
				return result, nil
			}
		}
		effectiveModel, modelFound = findAgentModel(models, effectiveBaseModel)
	}
	if !modelFound {
		rejectEffortCandidates(&result, efforts, "effective model is not available in the selected backend catalog")
		return result, nil
	}

	for _, candidate := range efforts {
		if effort, ok := supportedAgentEffort(effectiveModel, candidate.Effort); ok {
			result.Effort = effort
			return result, nil
		}
		result.Rejections = append(result.Rejections, AgentOverrideRejection{
			Field:  candidate.Field,
			Value:  candidate.Effort,
			Reason: unsupportedAgentEffortReason(effectiveModel, candidate.Effort),
		})
	}
	return result, nil
}

func effortCandidates(override agentoverride.Override, role string, project effortCandidate) []effortCandidate {
	candidates := make([]effortCandidate, 0, 3)
	if effort, field := override.EffortForRole(role); effort != "" {
		candidates = append(candidates, effortCandidate{Field: field, Effort: effort, RequiresCatalog: true})
	}
	if override.Effort != "" {
		candidates = append(candidates, effortCandidate{Field: "effort", Effort: override.Effort, RequiresCatalog: true})
	}
	project.Effort = strings.TrimSpace(project.Effort)
	if project.Effort != "" {
		candidates = append(candidates, project)
	}
	return candidates
}

func resolveWithoutAgentCatalog(result ResolvedOverride, model string, efforts []effortCandidate, reason string) ResolvedOverride {
	if model != "" {
		result.Rejections = append(result.Rejections, AgentOverrideRejection{
			Field:  "model",
			Value:  model,
			Reason: reason,
		})
	}
	for _, effort := range efforts {
		if effort.RequiresCatalog {
			result.Rejections = append(result.Rejections, AgentOverrideRejection{
				Field:  effort.Field,
				Value:  effort.Effort,
				Reason: reason,
			})
			continue
		}
		result.Effort = strings.ToLower(strings.TrimSpace(effort.Effort))
		return result
	}
	return result
}

func rejectEffortCandidates(result *ResolvedOverride, efforts []effortCandidate, reason string) {
	for _, effort := range efforts {
		result.Rejections = append(result.Rejections, AgentOverrideRejection{
			Field:  effort.Field,
			Value:  effort.Effort,
			Reason: reason,
		})
	}
}

func findAgentModel(models []AgentModel, want string) (AgentModel, bool) {
	want = strings.TrimSpace(want)
	if want == "" {
		for _, model := range models {
			if model.Default {
				return model, true
			}
		}
		return AgentModel{}, false
	}
	for _, model := range models {
		if strings.TrimSpace(model.ID) == want || strings.TrimSpace(model.Model) == want {
			return model, true
		}
	}
	return AgentModel{}, false
}

func CanonicalAgentModel(model AgentModel, fallback string) string {
	if value := strings.TrimSpace(model.Model); value != "" {
		return value
	}
	if value := strings.TrimSpace(model.ID); value != "" {
		return value
	}
	return strings.TrimSpace(fallback)
}

func supportedAgentEffort(model AgentModel, want string) (string, bool) {
	want = strings.TrimSpace(want)
	for _, effort := range model.SupportedReasoningEfforts {
		if strings.EqualFold(strings.TrimSpace(effort), want) {
			return strings.TrimSpace(effort), true
		}
	}
	return "", false
}

func ClearAgentOverrideField(override agentoverride.Override, field string) agentoverride.Override {
	role, key, scoped := strings.Cut(field, ".")
	if !scoped {
		if field == "model" {
			override.Model = ""
		} else {
			override.Effort = ""
		}
		return override
	}
	roles := map[string]*agentoverride.RoleOverride{
		"code": &override.Code, "rework": &override.Rework, "merge": &override.Merge,
		"plan": &override.Plan, "routine": &override.Routine, "validator": &override.Validator,
		"security_audit": &override.SecurityAudit,
	}
	if target := roles[role]; target != nil {
		if key == "model" {
			target.Model = ""
		} else {
			target.Effort = ""
		}
	}
	return override
}

func unsupportedAgentEffortReason(model AgentModel, effort string) string {
	return fmt.Sprintf("effort %q is not one of %s for model %q", effort, strings.Join(model.SupportedReasoningEfforts, ", "), CanonicalAgentModel(model, ""))
}
