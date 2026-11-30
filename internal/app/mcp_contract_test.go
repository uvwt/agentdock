package app

import (
	"reflect"
	"testing"

	"github.com/uvwt/agentdock-protocol/mcpcontract"
)

func TestCanonicalToolDefinitionsMatchSharedContract(t *testing.T) {
	definitions := make(map[string]ToolDefinition, len(mcpcontract.ToolNames()))
	for _, definition := range ToolDefinitions() {
		if mcpcontract.IsCanonicalTool(definition.Name) {
			definitions[definition.Name] = definition
		}
	}
	if len(definitions) != len(mcpcontract.ToolNames()) {
		t.Fatalf("canonical tool count=%d want=%d", len(definitions), len(mcpcontract.ToolNames()))
	}

	for _, name := range mcpcontract.ToolNames() {
		definition, ok := definitions[name]
		if !ok {
			t.Fatalf("canonical tool %s missing", name)
		}
		if name == mcpcontract.ToolWorkflowTemplateManage {
			// workflow_template_manage 已完成扁平化（移除 retire/template_version/template_status），
			// 等待共享包 agentdock-protocol 升级发布后再恢复与 shared contract 的精确比对。
			wantActions := []string{"publish", "delete", "list", "get", "get_many", "match", "vector_index"}
			props, _ := definition.InputSchema["properties"].(map[string]any)
			actionSchema, _ := props["action"].(map[string]any)
			if !reflect.DeepEqual(actionSchema["enum"], wantActions) {
				t.Fatalf("%s action enum = %#v, want %#v", name, actionSchema["enum"], wantActions)
			}
			for _, removed := range []string{"template_version", "template_status"} {
				if _, exists := props[removed]; exists {
					t.Fatalf("%s input schema still exposes deprecated field %q", name, removed)
				}
			}
			if _, ok := definition.OutputSchema["properties"].(map[string]any)["deleted"]; !ok {
				t.Fatalf("%s output schema missing deleted field", name)
			}
			continue
		}
		wantInput, _ := mcpcontract.InputSchema(name)
		actualInput, actualOutput := definition.InputSchema, definition.OutputSchema
		if !reflect.DeepEqual(actualInput, wantInput) {
			t.Fatalf("%s input schema drifted from shared contract", name)
		}
		var wantOutput map[string]any
		if name == mcpcontract.ToolAgentDockContext {
			wantOutput = mcpcontract.LocalAgentDockContextOutputSchema()
		} else {
			wantOutput, _ = mcpcontract.OutputSchema(name)
		}
		if !reflect.DeepEqual(actualOutput, wantOutput) {
			t.Fatalf("%s output schema drifted from shared contract", name)
		}

		wantAnnotations, _ := mcpcontract.AnnotationContract(name)
		annotations := definition.Annotations
		if annotations == nil ||
			annotations.ReadOnlyHint != wantAnnotations.ReadOnlyHint ||
			!reflect.DeepEqual(annotations.DestructiveHint, wantAnnotations.DestructiveHint) ||
			!reflect.DeepEqual(annotations.OpenWorldHint, wantAnnotations.OpenWorldHint) {
			t.Fatalf("%s annotations drifted: got=%#v want=%#v", name, annotations, wantAnnotations)
		}
		wantIdempotent := wantAnnotations.IdempotentHint != nil && *wantAnnotations.IdempotentHint
		if annotations.IdempotentHint != wantIdempotent {
			t.Fatalf("%s idempotentHint=%v want=%v", name, annotations.IdempotentHint, wantIdempotent)
		}
	}
}
