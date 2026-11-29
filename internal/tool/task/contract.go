package task

import (
	"github.com/uvwt/agentdock/internal/config"
	toolcontract "github.com/uvwt/agentdock/internal/tool/contract"
)

const (
	ToolTaskCreate             = "task_create"
	ToolTaskManage             = "task_manage"
	ToolWorkflowTemplateManage = "workflow_template_manage"
)

func taskCreateInputProperties(cfg config.Config) map[string]any {
	stringProp := toolcontract.String
	props := map[string]any{
		"title":                 stringProp("Short task title."),
		"goal":                  stringProp("Fixed task goal."),
		"completion_conditions": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}, "description": "Conditions that must be true before final_review can pass."},
		"project":               stringProp("Optional project identifier stored with the task."),
		"device":                stringProp("Optional device identifier stored with the task."),
		"steps": map[string]any{
			"type": "array", "maxItems": 12, "description": "Concrete task steps.",
			"items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "title"}, "properties": map[string]any{"id": stringProp("Stable step id."), "title": stringProp("Human-readable step title.")}},
		},
	}
	if cfg.NexusEndpoint != "" {
		props["steps"] = map[string]any{
			"type": "array", "maxItems": 12, "description": "Concrete task steps. Required when composing multiple source templates.",
			"items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "title"}, "properties": map[string]any{"id": stringProp("Stable step id."), "title": stringProp("Human-readable step title.")}},
		}
		props["template_id"] = stringProp("Single workflow template to apply.")
		props["source_template_ids"] = map[string]any{"type": "array", "minItems": 2, "maxItems": 3, "items": map[string]any{"type": "string"}, "description": "Two or three templates already composed by the model into steps and completion_conditions."}
	}
	return props
}

func CreateInputSchema(cfg config.Config) map[string]any {
	return toolcontract.InputObject(taskCreateInputProperties(cfg), "title", "goal", "completion_conditions")
}

func ManageInputSchema(cfg config.Config) map[string]any {
	stringProp := toolcontract.String
	boundedIntProp := toolcontract.BoundedInteger
	props := map[string]any{
		"action":             map[string]any{"type": "string", "description": "Task lifecycle action. Use checkpoint to update live step progress.", "enum": []string{"create", "list", "get", "checkpoint", "block", "resume", "final_review", "complete"}},
		"task_id":            stringProp("Persistent task id for get, checkpoint, block, resume, final_review, or complete."),
		"step_id":            stringProp("Task step id for a single-step checkpoint."),
		"completed_step_ids": map[string]any{"type": "array", "minItems": 1, "maxItems": 12, "uniqueItems": true, "items": map[string]any{"type": "string"}, "description": "Task step ids to mark completed in one atomic batch checkpoint."},
		"current_step_id":    stringProp("Single task step id to mark in_progress in a batch checkpoint."),
		"status":             map[string]any{"type": "string", "description": "Action-specific status: task list filter, single-step checkpoint status, or final review status.", "enum": []string{"active", "blocked", "completed", "pending", "in_progress", "pass", "failed"}},
		"limit":              boundedIntProp("Maximum tasks returned by list. Defaults to 50 and is capped at 200.", 1, 200),
		"summary":            stringProp("Current progress, blocker, resume, or final review summary."),
		"verified":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Facts verified during final_review. Required when status=pass."},
		"risks":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Remaining risks. Required when final_review status=failed."},
	}
	for name, schema := range taskCreateInputProperties(cfg) {
		props[name] = schema
	}
	return taskManageInputObject(props)
}

func taskManageInputObject(props map[string]any) map[string]any {
	schema := toolcontract.InputObject(props, "action")
	schema["allOf"] = []any{map[string]any{
		"if": map[string]any{
			"properties": map[string]any{"action": map[string]any{"const": "create"}},
			"required":   []string{"action"},
		},
		"then": map[string]any{"required": []string{"title", "goal", "completion_conditions"}},
	}}
	return schema
}

func ManageOutputSchema(cfg config.Config) map[string]any {
	stringProp := toolcontract.String
	intProp := toolcontract.Integer
	arrayProp := toolcontract.ObjectArray
	objectProp := toolcontract.OpenObject
	props := map[string]any{
		"action":               stringProp("Completed task action."),
		"task_id":              stringProp("Persistent task id returned by create and usable with task lifecycle actions."),
		"task":                 objectProp("Full persistent task state returned only by get."),
		"task_summary":         objectProp("Compact task summary returned by task lifecycle actions."),
		"review_status":        stringProp("Final review status when present: not_started, pass, or failed."),
		"final_review":         objectProp("Compact final review state with status and counts."),
		"tasks":                arrayProp("Compact task summaries ordered by most recent update."),
		"count":                intProp("Returned item count."),
		"state_dir":            stringProp("Local AgentDock task state directory."),
		"next_required_action": stringProp("Concise guidance for checkpoint progress or final review."),
	}
	if cfg.NexusEndpoint != "" {
		props["next_required_action"] = stringProp("Concise guidance for checkpoint progress, template composition, or final review.")
	}
	return toolcontract.OutputObject(props)
}

func WorkflowInputSchema() map[string]any {
	stringProp := toolcontract.String
	boolProp := toolcontract.Boolean
	props := map[string]any{
		"action": map[string]any{
			"type":        "string",
			"description": "Workflow template action. publish creates or overwrites a complete template; delete removes a template by id; get_many returns full templates that the model must compose before task creation.",
			"enum":        []string{"publish", "delete", "list", "get", "get_many", "match", "vector_index"},
		},
		// 根工具契约保持严格字段校验，template 载体本身按开放领域对象透传给 NexusDock。
		"template":    toolcontract.OpenObject("Complete workflow template for publish."),
		"template_id": stringProp("Workflow template id for get or delete."),
		"template_ids": map[string]any{
			"type":        "array",
			"minItems":    2,
			"maxItems":    3,
			"items":       map[string]any{"type": "string"},
			"description": "Two or three template ids for get_many. The returned templates must be pruned, deduplicated, ordered, and combined by the model.",
		},
		"allow_long_template":  boolProp("Allow a workflow template to exceed default guardrails. Provide long_template_reason when true."),
		"long_template_reason": stringProp("Reason required when allow_long_template=true."),
		"goal":                 stringProp("Goal text for match."),
		"device":               stringProp("Optional device hint for match."),
		"type":                 stringProp("Optional workflow type hint for match. This maps to template match.type."),
	}
	return toolcontract.InputObject(props, "action")
}

func WorkflowOutputSchema() map[string]any {
	stringProp := toolcontract.String
	intProp := toolcontract.Integer
	boolProp := toolcontract.Boolean
	arrayProp := toolcontract.ObjectArray
	objectProp := toolcontract.OpenObject
	props := map[string]any{
		"action":                 stringProp("Completed workflow template action."),
		"template":               objectProp("Full workflow template returned by get."),
		"templates":              arrayProp("Compact summaries from list or full templates from get_many."),
		"composition_required":   boolProp("Whether the returned templates must be combined by the model before task creation."),
		"next_required_action":   stringProp("Required model action after get_many."),
		"template_id":            stringProp("Workflow template id returned by publish or delete."),
		"deleted":                boolProp("Whether the workflow template was deleted."),
		"template_summary":       objectProp("Compact workflow template summary returned by publish and list items."),
		"count":                  intProp("Returned item count."),
		"workflow_dir":           stringProp("Workflow template registry directory."),
		"candidates":             arrayProp("Matched workflow template candidates with scores and reasons."),
		"vector_search_enabled":  boolProp("Whether optional embedding-backed template vector search is enabled for match."),
		"vector_index_status":    stringProp("Template vector index status: disabled, ready, or degraded."),
		"vector_index_items":     intProp("Number of persisted template vectors for the current embedding model."),
		"vector_index_available": boolProp("Whether workflow vector index content is available for export."),
		"content":                stringProp("Raw workflow vector index JSON returned by vector_index."),
		"embedding_model":        stringProp("Embedding model configured for template vector search."),
		"recommended":            stringProp("Template recommendation: use_template, consider_template, or plain_task."),
		"recommendation_reason":  stringProp("Reason for recommendation."),
		"best_candidate_score":   intProp("Highest template match score."),
		"score_thresholds":       objectProp("Template match score thresholds."),
	}
	return toolcontract.OutputObject(props)
}

func InputSchema(name string, cfg config.Config) (map[string]any, bool) {
	switch name {
	case ToolTaskCreate:
		return CreateInputSchema(cfg), true
	case ToolTaskManage:
		return ManageInputSchema(cfg), true
	case ToolWorkflowTemplateManage:
		return WorkflowInputSchema(), true
	default:
		return nil, false
	}
}

func OutputSchema(name string, cfg config.Config) (map[string]any, bool) {
	switch name {
	case ToolTaskCreate:
		return ManageOutputSchema(cfg), true
	case ToolTaskManage:
		return ManageOutputSchema(cfg), true
	case ToolWorkflowTemplateManage:
		return WorkflowOutputSchema(), true
	default:
		return nil, false
	}
}
