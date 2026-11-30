package task

import (
	"context"
	"fmt"
	"strings"

	"github.com/uvwt/agentdock/internal/taskstate"
)

func (s *Service) WorkflowManage(ctx context.Context, request WorkflowRequest) (Result, error) {
	input := normalizeWorkflowRequest(request)
	switch input.Action {
	case "publish":
		payload := workflowTemplatePublishRequest{Template: input.Template}
		result, err := s.nexusWorkflowJSON(ctx, "POST", "/v1/workflow-templates/publish", payload)
		return compactNexusTemplateMutationResult(input.Action, result, err)
	case "delete":
		if input.TemplateID == "" {
			return nil, toolErrorDetails("VALIDATION_ERROR", "template_id is required", "validation", map[string]any{
				"action": input.Action,
			})
		}
		result, err := s.nexusWorkflowJSON(ctx, "DELETE", workflowTemplatePath(input.TemplateID), nil)
		return compactNexusTemplateMutationResult(input.Action, result, err)
	case "get":
		if input.TemplateID == "" {
			return nil, toolErrorDetails("VALIDATION_ERROR", "template_id is required", "validation", nil)
		}
		result, err := s.nexusWorkflowJSON(ctx, "GET", workflowTemplatePath(input.TemplateID), nil)
		if err != nil {
			return nil, err
		}
		if _, exists := result["action"]; !exists {
			result["action"] = input.Action
		}
		var template taskstate.Template
		if err := remarshal(result["template"], &template); err == nil {
			result["template"] = template
		}
		sanitizeTemplateSummaryInResult(result)
		return result, nil
	case "get_many":
		templates, err := s.nexusWorkflowTemplates(ctx, input.TemplateIDs)
		if err != nil {
			return nil, err
		}
		return Result{
			"action": input.Action, "templates": templates, "count": len(templates), "composition_required": true,
			"next_required_action": "Combine these templates for the current user goal: prune irrelevant steps, deduplicate, order the remaining steps, and merge completion conditions. Then call task_manage create with source_template_ids, composed steps, and completion_conditions.",
		}, nil
	case "list":
		result, err := s.nexusWorkflowJSON(ctx, "GET", "/v1/workflow-templates", nil)
		if err != nil {
			return nil, err
		}
		if _, exists := result["action"]; !exists {
			result["action"] = input.Action
		}
		rawItems := result["items"]
		if rawItems == nil {
			rawItems = result["templates"]
		}
		if rawItems != nil {
			var summaries []map[string]any
			if err := remarshal(rawItems, &summaries); err == nil {
				for i := range summaries {
					sanitizeTemplateSummaryMap(summaries[i])
					for key, value := range summaries[i] {
						summaries[i][key] = normalizeJSONToolValue(value)
					}
				}
				result["templates"] = summaries
				if _, hasItems := result["items"]; hasItems {
					result["items"] = summaries
				}
			} else {
				result["templates"] = rawItems
			}
		}
		return result, nil
	case "match":
		return s.matchWorkflowTemplates(ctx, input)
	case "vector_index":
		result, err := s.nexusWorkflowJSON(ctx, "GET", "/v1/workflow-templates/vector-index", nil)
		if err != nil {
			return nil, err
		}
		result["action"] = input.Action
		if available, exists := result["available"]; exists {
			result["vector_index_available"] = available
			delete(result, "available")
		}
		return result, nil
	default:
		return nil, toolErrorDetails("INVALID_ACTION", "unsupported workflow_template_manage action", "validation", map[string]any{"action": input.Action, "allowed": workflowTemplateActions})
	}
}

func compactNexusTemplateMutationResult(action string, result Result, err error) (Result, error) {
	if err != nil {
		return nil, err
	}
	if _, exists := result["action"]; !exists {
		result["action"] = action
	}
	delete(result, "template")
	sanitizeTemplateSummaryInResult(result)
	return result, nil
}

func (s *Service) matchWorkflowTemplates(ctx context.Context, input workflowTemplateInput) (Result, error) {
	request := workflowTemplateMatchRequest{Goal: input.Goal, Device: input.Device, Type: input.Type}
	return s.nexusWorkflowJSON(ctx, "POST", "/v1/workflow-templates/match", request)
}

func (s *Service) nexusWorkflowTemplates(ctx context.Context, ids []string) ([]taskstate.Template, error) {
	ids = normalizeTemplateIDs(ids)
	if len(ids) < 2 || len(ids) > 3 {
		return nil, taskToolError(fmt.Errorf("template_ids must contain 2 or 3 distinct ids"))
	}
	templates := make([]taskstate.Template, 0, len(ids))
	for _, id := range ids {
		template, err := s.nexusWorkflowTemplate(ctx, id)
		if err != nil {
			return nil, err
		}
		templates = append(templates, template)
	}
	return templates, nil
}

func (s *Service) nexusWorkflowTemplate(ctx context.Context, id string) (taskstate.Template, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return taskstate.Template{}, taskToolError(fmt.Errorf("template_id is required"))
	}
	result, err := s.nexusWorkflowJSON(ctx, "GET", workflowTemplatePath(id), nil)
	if err != nil {
		return taskstate.Template{}, err
	}
	var template taskstate.Template
	if err := remarshal(result["template"], &template); err != nil {
		return taskstate.Template{}, taskToolError(fmt.Errorf("decode NexusDock workflow template: %w", err))
	}
	return template, nil
}

func normalizeTemplateIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func taskStepInputsFromTemplate(template taskstate.Template) []taskstate.TaskStepInput {
	steps := make([]taskstate.TaskStepInput, 0, len(template.Steps))
	for _, step := range template.Steps {
		steps = append(steps, taskstate.TaskStepInput{ID: step.ID, Title: step.Title, Phase: step.Phase})
	}
	return steps
}

func templateReferences(templates []taskstate.Template) []taskstate.TemplateReference {
	refs := make([]taskstate.TemplateReference, 0, len(templates))
	for _, template := range templates {
		refs = append(refs, taskstate.TemplateReference{ID: template.ID, Version: template.Version, Hash: template.Hash})
	}
	return refs
}
