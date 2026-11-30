package runtimeapi

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/uvwt/agentdock/internal/app"
)

type runtimeStub struct {
	taskStatus    string
	taskLimit     int
	mcpArgs       map[string]any
	skillTarget   string
	skillFilePath string
	pluginName    string
}

func (r *runtimeStub) RuntimeStatus() app.Result    { return app.Result{"status": "ok"} }
func (r *runtimeStub) RuntimeAnalytics() app.Result { return app.Result{"total_calls": 7} }
func (r *runtimeStub) RuntimeOverview() (app.Result, error) {
	return app.Result{
		"tasks":   map[string]int{"active": 1, "active_recent_24h": 1},
		"skills":  map[string]any{"count": 2},
		"plugins": map[string]any{"count": 3, "available": true},
		"mcp":     map[string]any{"count": 4},
	}, nil
}
func (r *runtimeStub) RuntimeSkills() (app.Result, error) { return app.Result{}, nil }
func (r *runtimeStub) RuntimeSkill(skill string) (app.Result, error) {
	r.skillTarget = skill
	return app.Result{}, nil
}
func (r *runtimeStub) RuntimeSkillFiles(skill string) (app.Result, error) {
	r.skillTarget = skill
	return app.Result{}, nil
}
func (r *runtimeStub) RuntimeSkillFile(skill, filePath string) (app.Result, error) {
	r.skillTarget, r.skillFilePath = skill, filePath
	return app.Result{}, nil
}
func (r *runtimeStub) RuntimePlugins(context.Context) (app.Result, error) {
	return app.Result{"plugins": []any{}, "count": 0}, nil
}
func (r *runtimeStub) RuntimePlugin(_ context.Context, name string) (app.Result, error) {
	r.pluginName = name
	return app.Result{"name": name}, nil
}
func (r *runtimeStub) RuntimeTasks(status string, limit int) (app.Result, error) {
	r.taskStatus, r.taskLimit = status, limit
	return app.Result{"status": status, "limit": limit}, nil
}
func (r *runtimeStub) RuntimeTask(string) (app.Result, error)       { return app.Result{}, nil }
func (r *runtimeStub) RuntimeTaskDelete(string) (app.Result, error) { return app.Result{}, nil }
func (r *runtimeStub) RuntimeCapabilities(context.Context, bool) (app.Result, error) {
	return app.Result{}, nil
}
func (r *runtimeStub) RuntimeMCPServers(context.Context) (app.Result, error) {
	return app.Result{}, nil
}
func (r *runtimeStub) RuntimeMCPServer(context.Context, string) (app.Result, error) {
	return app.Result{}, nil
}
func (r *runtimeStub) RuntimeMCPManage(_ context.Context, args map[string]any) (app.Result, error) {
	r.mcpArgs = args
	return app.Result{"changed": true}, nil
}

type diagnosticsRuntimeStub struct{ runtimeStub }

func (r *diagnosticsRuntimeStub) RuntimeDiagnostics() app.Result {
	return app.Result{"recent_calls": []any{"call"}}
}

type healthRuntimeStub struct {
	runtimeStub
	lastForce bool
	calls     int
}

func (r *healthRuntimeStub) RuntimeHealth(_ context.Context, force bool) (app.Result, error) {
	r.calls++
	r.lastForce = force
	return app.Result{
		"ok":          true,
		"cpu_percent": 12.5,
		"cached":      !force && r.calls > 1,
	}, nil
}

func TestMethodContract(t *testing.T) {
	tests := []struct {
		method string
		path   string
		allow  string
		ok     bool
	}{
		{"GET", "/internal/runtime/status", "GET", true},
		{"GET", "/internal/runtime/analytics", "GET", true},
		{"GET", "/internal/runtime/diagnostics", "GET", true},
		{"GET", "/internal/runtime/health", "GET", true},
		{"POST", "/internal/runtime/health", "GET", false},
		{"POST", "/internal/runtime/capabilities", "GET, POST", true},
		{"DELETE", "/internal/runtime/tasks/task-1", "GET, DELETE", true},
		{"POST", "/internal/runtime/tasks/task-1", "GET, DELETE", false},
		{"GET", "/internal/runtime/resource-library", "GET, POST", true},
		{"POST", "/internal/runtime/resource-library", "GET, POST", true},
		{"DELETE", "/internal/runtime/resource-library", "GET, POST", false},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			if got := MethodAllowed(test.method, test.path); got != test.ok {
				t.Fatalf("MethodAllowed() = %v, want %v", got, test.ok)
			}
			if got := AllowHeader(test.path); got != test.allow {
				t.Fatalf("AllowHeader() = %q, want %q", got, test.allow)
			}
		})
	}
}

func TestDispatchAnalytics(t *testing.T) {
	result, err := Dispatch(context.Background(), &runtimeStub{}, Request{
		Method: "GET",
		Path:   "/internal/runtime/analytics",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result["total_calls"] != 7 {
		t.Fatalf("analytics result = %#v", result)
	}
}

func TestDispatchOverviewUsesDedicatedProjection(t *testing.T) {
	result, err := Dispatch(context.Background(), &runtimeStub{}, Request{
		Method: "GET",
		Path:   "/internal/runtime/overview",
	})
	if err != nil {
		t.Fatal(err)
	}
	tasks, ok := result["tasks"].(map[string]int)
	if !ok || tasks["active_recent_24h"] != 1 {
		t.Fatalf("overview tasks = %#v", result["tasks"])
	}
	skills, ok := result["skills"].(map[string]any)
	if !ok || skills["count"] != 2 {
		t.Fatalf("overview skills = %#v", result["skills"])
	}
}

func TestDispatchDiagnostics(t *testing.T) {
	result, err := Dispatch(context.Background(), &diagnosticsRuntimeStub{}, Request{
		Method: "GET",
		Path:   "/internal/runtime/diagnostics",
	})
	if err != nil {
		t.Fatal(err)
	}
	calls, ok := result["recent_calls"].([]any)
	if !ok || len(calls) != 1 || calls[0] != "call" {
		t.Fatalf("diagnostics result = %#v", result)
	}
}

func TestDispatchDiagnosticsRejectsUnsupportedRuntime(t *testing.T) {
	_, err := Dispatch(context.Background(), &runtimeStub{}, Request{
		Method: "GET",
		Path:   "/internal/runtime/diagnostics",
	})
	var toolErr *app.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "DIAGNOSTICS_UNSUPPORTED" || toolErr.Category != "not_found" {
		t.Fatalf("unsupported diagnostics error = %#v", err)
	}
}

func TestDispatchParsesTaskQuery(t *testing.T) {
	runtime := &runtimeStub{}
	result, err := Dispatch(context.Background(), runtime, Request{
		Method: "GET",
		Path:   "/internal/runtime/tasks",
		Query:  url.Values{"status": {"active"}, "limit": {"25"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.taskStatus != "active" || runtime.taskLimit != 25 {
		t.Fatalf("captured tasks query = status %q limit %d", runtime.taskStatus, runtime.taskLimit)
	}
	if result["status"] != "active" || result["limit"] != 25 {
		t.Fatalf("result = %#v", result)
	}
}

func TestDispatchSkillRefQueryUsesExactRuntimeReference(t *testing.T) {
	runtime := &runtimeStub{}
	ref := "skill://plugin/demo.plugin/plugin-skill"
	_, err := Dispatch(context.Background(), runtime, Request{
		Method: "GET",
		Path:   "/internal/runtime/skills/plugin-skill/files/references/guide.md",
		Query:  url.Values{"skill_ref": {ref}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.skillTarget != ref || runtime.skillFilePath != "references/guide.md" {
		t.Fatalf("captured Skill target = %q file=%q", runtime.skillTarget, runtime.skillFilePath)
	}

	runtime = &runtimeStub{}
	_, err = Dispatch(context.Background(), runtime, Request{
		Method: "GET",
		Path:   "/internal/runtime/skills/demo-skill",
	})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.skillTarget != "demo-skill" {
		t.Fatalf("legacy Skill target = %q", runtime.skillTarget)
	}
}

type resourceLibraryRuntimeStub struct {
	runtimeStub
	method string
}

func (r *resourceLibraryRuntimeStub) RuntimeResourceLibrary(_ context.Context, method string, _ []byte) (app.Result, error) {
	r.method = method
	return app.Result{"ok": true, "supported": true}, nil
}

func TestDispatchResourceLibraryFailsClosedWithoutCapability(t *testing.T) {
	_, err := Dispatch(context.Background(), &runtimeStub{}, Request{
		Method: "POST",
		Path:   "/internal/runtime/resource-library",
		Body:   []byte(`{"action":"install_commit"}`),
	})
	var toolErr *app.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "RESOURCE_LIBRARY_UNSUPPORTED" {
		t.Fatalf("error = %#v, want RESOURCE_LIBRARY_UNSUPPORTED", err)
	}

	_, err = Dispatch(context.Background(), &runtimeStub{}, Request{
		Method: "POST",
		Path:   "/internal/runtime/resource-library",
		Body:   bytesRepeat(64*1024 + 1),
	})
	if !errors.As(err, &toolErr) || toolErr.Code != "RESOURCE_LIBRARY_BODY_TOO_LARGE" {
		t.Fatalf("oversized control body error = %#v", err)
	}
}

func TestDispatchResourceLibraryUsesCapabilityWhenPresent(t *testing.T) {
	runtime := &resourceLibraryRuntimeStub{}
	result, err := Dispatch(context.Background(), runtime, Request{Method: "GET", Path: "/internal/runtime/resource-library"})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.method != "GET" || result["supported"] != true {
		t.Fatalf("capability result = %#v method %q", result, runtime.method)
	}
}

func bytesRepeat(size int) []byte {
	return []byte(strings.Repeat("x", size))
}

func TestDispatchPluginRoutesAreReadOnly(t *testing.T) {
	runtime := &runtimeStub{}
	result, err := Dispatch(context.Background(), runtime, Request{Method: "GET", Path: "/internal/runtime/plugins/demo.plugin"})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.pluginName != "demo.plugin" || result["name"] != "demo.plugin" {
		t.Fatalf("Plugin detail route = name %q result %#v", runtime.pluginName, result)
	}
	if MethodAllowed("POST", "/internal/runtime/plugins") {
		t.Fatal("Plugin Runtime API must remain read-only")
	}
}

func TestDispatchMCPManagePreservesOnlyProvidedFields(t *testing.T) {
	runtime := &runtimeStub{}
	_, err := Dispatch(context.Background(), runtime, Request{
		Method: "POST",
		Path:   "/internal/runtime/mcp",
		Body:   []byte(`{"action":"add","name":"demo","transport":"stdio","args":[]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"action": "add", "name": "demo", "transport": "stdio", "args": []string{}}
	if !reflect.DeepEqual(runtime.mcpArgs, want) {
		t.Fatalf("MCP args = %#v, want %#v", runtime.mcpArgs, want)
	}
}

func TestDispatchKeepsRouteSpecificValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		req  Request
		code string
	}{
		{
			name: "task limit",
			req:  Request{Method: "GET", Path: "/internal/runtime/tasks", Query: url.Values{"limit": {"201"}}},
			code: "INVALID_LIMIT",
		},
		{
			name: "MCP body limit",
			req:  Request{Method: "POST", Path: "/internal/runtime/mcp", Body: []byte(strings.Repeat("x", 64*1024+1))},
			code: "INVALID_MCP_REQUEST",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Dispatch(context.Background(), &runtimeStub{}, test.req)
			var toolErr *app.ToolError
			if !errors.As(err, &toolErr) || toolErr.Code != test.code {
				t.Fatalf("error = %#v, want ToolError code %s", err, test.code)
			}
		})
	}
}

func TestDispatchHealthRoute(t *testing.T) {
	_, err := Dispatch(context.Background(), &runtimeStub{}, Request{
		Method: "GET",
		Path:   HealthPath,
	})
	var toolErr *app.ToolError
	if !errors.As(err, &toolErr) || toolErr.Code != "HEALTH_UNSUPPORTED" || toolErr.Category != "not_found" {
		t.Fatalf("unsupported runtime err = %#v, want HEALTH_UNSUPPORTED/not_found", err)
	}

	stub := &healthRuntimeStub{}
	res, err := Dispatch(context.Background(), stub, Request{
		Method: "GET",
		Path:   HealthPath,
	})
	if err != nil {
		t.Fatalf("health dispatch failed: %v", err)
	}
	if stub.lastForce || res["cpu_percent"] != 12.5 {
		t.Fatalf("unexpected default health dispatch: force=%v res=%#v", stub.lastForce, res)
	}

	res, err = Dispatch(context.Background(), stub, Request{
		Method: "GET",
		Path:   HealthPath,
		Query:  url.Values{"force": {"true"}},
	})
	if err != nil {
		t.Fatalf("forced health dispatch failed: %v", err)
	}
	if !stub.lastForce || res["cached"] != false {
		t.Fatalf("unexpected forced health dispatch: force=%v res=%#v", stub.lastForce, res)
	}
}
