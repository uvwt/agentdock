package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestFileEditReplace(t *testing.T) {
	rt, root := newCodeToolsRuntime(t)
	path := filepath.Join(root, "note.txt")
	if err := os.WriteFile(path, []byte("alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := rt.Call(context.Background(), "file_edit", map[string]any{"action": "replace", "path": "note.txt", "old": "alpha", "new": "beta", "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	if result["action"] != "replace" || result["changed"] != true || result["matches"] != 1 {
		t.Fatalf("unexpected file_edit result: %#v", result)
	}
}

func TestFileEditPatch(t *testing.T) {
	rt, root := newCodeToolsRuntime(t)
	path := filepath.Join(root, "patch.txt")
	if err := os.WriteFile(path, []byte("alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patch := "*** Begin Patch\n*** Update File: patch.txt\n@@\n-alpha\n+beta\n*** End Patch"
	result, err := rt.Call(context.Background(), "file_edit", map[string]any{"action": "patch", "patch": patch, "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "file_edit", result)
	if result["action"] != "patch" || result["dry_run"] != true || result["files_changed"] != 1 {
		t.Fatalf("unexpected file_edit patch result: %#v", result)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "alpha\n" {
		t.Fatalf("dry-run patch changed file: %q", content)
	}
}

func TestFileEditUnifiedDiffOutputContract(t *testing.T) {
	rt, root := newCodeToolsRuntime(t)
	path := filepath.Join(root, "unified.txt")
	if err := os.WriteFile(path, []byte("alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patch := "diff --git a/unified.txt b/unified.txt\n--- a/unified.txt\n+++ b/unified.txt\n@@ -1 +1 @@\n-alpha\n+beta\n"
	result, err := rt.Call(context.Background(), "file_edit", map[string]any{"action": "patch", "patch": patch, "dry_run": true})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "file_edit", result)
}

func TestFileEditAddMoveDelete(t *testing.T) {
	rt, root := newCodeToolsRuntime(t)
	result, err := rt.Call(context.Background(), "file_edit", map[string]any{"action": "add", "path": "draft.txt", "content": "hello\n"})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "file_edit", result)
	if result["changed"] != true {
		t.Fatalf("expected add to change file: %#v", result)
	}
	if _, err := os.Stat(filepath.Join(root, "draft.txt")); err != nil {
		t.Fatalf("expected added file: %v", err)
	}
	result, err = rt.Call(context.Background(), "file_edit", map[string]any{"action": "move", "path": "draft.txt", "new_path": "final.txt"})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "file_edit", result)
	if result["new_path"] != "final.txt" {
		t.Fatalf("unexpected move result: %#v", result)
	}
	if _, err := os.Stat(filepath.Join(root, "final.txt")); err != nil {
		t.Fatalf("expected moved file: %v", err)
	}
	result, err = rt.Call(context.Background(), "file_edit", map[string]any{"action": "delete", "path": "final.txt"})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "file_edit", result)
	if result["changed"] != true {
		t.Fatalf("expected delete to report changed: %#v", result)
	}
	if _, err := os.Stat(filepath.Join(root, "final.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected file to be deleted, err=%v", err)
	}
}

func TestWorkflowVectorIndexUsesCanonicalMCPFields(t *testing.T) {
	rt, _ := newCodeToolsRuntime(t)
	result, err := rt.Call(context.Background(), "workflow_template_manage", map[string]any{"action": "vector_index"})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "workflow_template_manage", result)
	if result["action"] != "vector_index" || result["vector_index_available"] != false {
		t.Fatalf("vector_index result = %#v", result)
	}
	if _, legacy := result["available"]; legacy {
		t.Fatalf("workflow MCP result leaked REST-only available field: %#v", result)
	}
}

func TestLegacyModelEntrypointsRemovedFromRuntime(t *testing.T) {
	rt, _ := newCodeToolsRuntime(t)
	for _, name := range []string{"apply_patch", "edit_file", "workspace_repos", "git_read", "git_write", "git_status", "git_diff", "git_log", "git_inspect", "git_remote", "git_clone", "git_commit", "check_github_repo_access", "browser_profile", "list_files"} {
		if _, err := rt.Call(context.Background(), name, map[string]any{}); err == nil {
			t.Fatalf("legacy tool should not be callable: %s", name)
		}
	}
}

func TestWorkflowTemplateMatchIsOnlyTemplateDiscoveryEntrypoint(t *testing.T) {
	rt, _ := newCodeToolsRuntime(t)
	result, err := rt.Call(context.Background(), "workflow_template_manage", map[string]any{"action": "match", "goal": "deploy AgentDock", "device": "DockMini"})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "workflow_template_manage", result)
	if result["action"] != "match" {
		t.Fatalf("unexpected workflow template match result: %#v", result)
	}
	if _, err := rt.Call(context.Background(), "task_manage", map[string]any{"action": "template_match", "goal": "deploy AgentDock"}); err == nil {
		t.Fatal("task_manage template_match should not be callable")
	}
}

func TestWorkflowTemplateFlattenedMCPContractLifecycle(t *testing.T) {
	rt, _ := newCodeToolsRuntime(t)
	template := map[string]any{
		"id":                    "deploy.flat",
		"title":                 "Flat deploy",
		"completion_conditions": []string{"service healthy"},
		"steps":                 []map[string]any{{"id": "deploy", "title": "Deploy", "phase": "execute"}},
	}

	published, err := rt.Call(context.Background(), "workflow_template_manage", map[string]any{
		"action":   "publish",
		"template": template,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "workflow_template_manage", published)

	listed, err := rt.Call(context.Background(), "workflow_template_manage", map[string]any{"action": "list"})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "workflow_template_manage", listed)

	loaded, err := rt.Call(context.Background(), "workflow_template_manage", map[string]any{
		"action":      "get",
		"template_id": "deploy.flat",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "workflow_template_manage", loaded)

	deleted, err := rt.Call(context.Background(), "workflow_template_manage", map[string]any{
		"action":      "delete",
		"template_id": "deploy.flat",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertToolResultMatchestestOutputSchema(t, "workflow_template_manage", deleted)
	if deleted["deleted"] != true || deleted["template_id"] != "deploy.flat" {
		t.Fatalf("unexpected delete result: %#v", deleted)
	}

	// 旧版 retire、template_version、template_status 应在严格输入契约层直接被拒绝。
	for _, legacyArgs := range []map[string]any{
		{"action": "retire", "template_id": "deploy.flat"},
		{"action": "list", "template_status": "active"},
		{"action": "get", "template_id": "deploy.flat", "template_version": "1.0.0"},
	} {
		if _, err := rt.Call(context.Background(), "workflow_template_manage", legacyArgs); err == nil {
			t.Fatalf("legacy args should be rejected by input schema: %#v", legacyArgs)
		}
	}
}
