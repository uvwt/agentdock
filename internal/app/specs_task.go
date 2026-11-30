package app

import (
	"context"

	tooltask "github.com/uvwt/agentdock/internal/tool/task"
)

func taskManageToolSpecs() []ToolSpec {
	return []ToolSpec{
		{Name: "task_create", Contract: taskToolContract, Title: "Create recoverable task", Description: "Create one recoverable task before substantial multi-step work. Continue progress updates with task_manage.", Annotations: mutatingToolAnnotations(false, false), Handler: typedToolHandler("task_create", func(ctx context.Context, r *Runtime, request tooltask.CreateRequest) (Result, error) {
			return r.taskTools.Manage(ctx, request.ManageRequest())
		})},
		{Name: "task_manage", Contract: taskToolContract, Title: "Manage recoverable tasks", Description: "Persist substantial AgentDock tasks and update live step progress with checkpoint.", Annotations: mutatingToolAnnotations(false, false), Handler: typedToolHandler("task_manage", func(ctx context.Context, r *Runtime, request tooltask.ManageRequest) (Result, error) {
			return r.taskTools.Manage(ctx, request)
		})},
	}
}

func workflowToolSpecs() []ToolSpec {
	return []ToolSpec{{Name: tooltask.ToolWorkflowTemplateManage, Contract: taskToolContract, Title: "Manage workflow templates", Description: "List, get, get multiple, publish, delete, or match AgentDock workflow templates. publish creates or overwrites a complete template; delete removes a template by id; get_many requires the model to compose the returned templates before task creation.", Availability: requiresNexus, Handler: typedToolHandler(tooltask.ToolWorkflowTemplateManage, func(ctx context.Context, r *Runtime, request tooltask.WorkflowRequest) (Result, error) {
		return r.taskTools.WorkflowManage(ctx, request)
	})}}
}
