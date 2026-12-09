package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nireneko/drup/internal/metrics"
	"github.com/nireneko/drup/internal/operation"
)

func connectTestClient(t *testing.T, server *Server) *sdkmcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	st, ct := sdkmcp.NewInMemoryTransports()
	if _, err := server.sdk.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server.Connect error: %v", err)
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect error: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func decodeEnvelopeResult(t *testing.T, res *sdkmcp.CallToolResult) Envelope {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("content len = %d, want 1", len(res.Content))
	}
	tc, ok := res.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("content[0] is %T, want *sdkmcp.TextContent", res.Content[0])
	}
	var env Envelope
	if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
		t.Fatalf("invalid envelope JSON: %v", err)
	}
	return env
}

func TestServer_HandleRequest_Scan(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "scan",
		Arguments: map[string]any{"project_path": "/tmp/test"},
	})
	if err != nil {
		t.Fatalf("CallTool error: %v", err)
	}
	env := decodeEnvelopeResult(t, res)
	if env.Status == "" {
		t.Error("expected non-empty envelope status")
	}
}

func TestWrapInEnvelope_DistinguishesUnknownAndPayloadFailure(t *testing.T) {
	unknown := wrapInEnvelope("generate_report", nil, operation.UnknownError(fmt.Errorf("context deadline exceeded")))
	if unknown.Status != "unknown" || unknown.OperationState != "unknown" {
		t.Fatalf("unknown envelope = %#v, want unknown operation state", unknown)
	}

	failed := wrapInEnvelope("generate_report", json.RawMessage(`{"success":false}`), nil)
	if failed.Status != "fail" {
		t.Fatalf("payload failure status = %q, want fail", failed.Status)
	}
}

func TestServer_HandleRequest_UnknownTool(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	_, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "nonexistent",
		Arguments: map[string]any{},
	})
	if err == nil {
		t.Error("expected error for unknown tool, got nil")
	}
}

func TestServer_HandleRequest_ModuleReleaseInfoInvalidParamsReturnsEnvelopeFail(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	server.RegisterTool("module_release_info", func(args json.RawMessage) (json.RawMessage, error) {
		return nil, fmt.Errorf("invalid module machine name: Bad-Name")
	})
	session := connectTestClient(t, server)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "module_release_info",
		Arguments: map[string]any{"module_machine_name": "Bad-Name"},
	})
	if err != nil {
		t.Fatalf("handler error should be envelope fail, not protocol error: %v", err)
	}
	envelope := decodeEnvelopeResult(t, res)
	if envelope.Status != "fail" {
		t.Errorf("status = %q, want %q", envelope.Status, "fail")
	}
	if !strings.Contains(envelope.Summary, "invalid module machine name") {
		t.Errorf("summary = %q, want it to contain the error message", envelope.Summary)
	}
}

func TestServer_ListTools(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools error: %v", err)
	}
	if len(res.Tools) != 43 {
		t.Errorf("len(tools) = %d, want 43", len(res.Tools))
	}
}

func TestServer_CallTool_DispatchesToRegisteredHandler(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	server.RegisterTool("probe", func(args json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})

	result, err := server.CallTool("probe", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool error: %v", err)
	}
	if string(result) != `{"ok":true}` {
		t.Errorf("CallTool result = %s, want {\"ok\":true}", result)
	}
}

func TestServer_CallTool_UnknownToolReturnsError(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")

	if _, err := server.CallTool("does-not-exist", json.RawMessage(`{}`)); err == nil {
		t.Error("expected error calling an unregistered tool")
	}
}

// Phase 3: MCP Tool Schemas - RED tests

func TestServer_ListTools_HasInputSchemaProperties(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools error: %v", err)
	}
	for _, tool := range res.Tools {
		inputSchema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("tool %s InputSchema is %T, want map[string]any", tool.Name, tool.InputSchema)
		}
		propsMap, ok := inputSchema["properties"].(map[string]any)
		if !ok || len(propsMap) == 0 {
			t.Errorf("tool %s has missing or empty inputSchema.properties", tool.Name)
		}
	}
}

func TestServer_ListTools_ScanToolSchema(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools error: %v", err)
	}

	var scanTool *sdkmcp.Tool
	for _, tool := range res.Tools {
		if tool.Name == "scan" {
			scanTool = tool
			break
		}
	}
	if scanTool == nil {
		t.Fatal("scan tool not found in tools list")
	}

	inputSchema := scanTool.InputSchema.(map[string]any)
	properties := inputSchema["properties"].(map[string]any)
	projectPath, ok := properties["project_path"]
	if !ok {
		t.Fatal("scan tool missing project_path property")
	}
	propMap := projectPath.(map[string]any)
	if propMap["type"] != "string" {
		t.Errorf("project_path type = %v, want string", propMap["type"])
	}
	required, ok := inputSchema["required"].([]any)
	if !ok || !slices.Contains(required, any("project_path")) {
		t.Error("scan tool required array does not include project_path")
	}
}

// --- Wiring-symmetry invariant tests ---
//
// These tests enforce the invariants documented in docs/mcp-tools.md:
//   - §1 directive 6 (every registered tool must appear in defaultTools() AND toolRegistry)
//   - §6, §7 (backup tools are intentionally NOT in defaultTools() — reverse asymmetry
//     that keeps them out of tools/list when WireMCPTools has not run)
//
// A failure here means somebody added a real handler without updating the stubs or
// schemas (or broke the documented intentional asymmetry). Fix it and update docs.

// TestServer_WiringSymmetryEveryDefaultToolHasSchema asserts that every tool
// exposed through defaultTools() has a matching JSON Schema entry in
// toolRegistry so clients receive a non-empty inputSchema on tools/list.
// Two independent assertions: (a) the schema exists, (b) its Properties map is
// non-empty. Adding a 5th tool without a property will fail (b); adding a 6th
// tool without a schema will fail (a).
func TestServer_WiringSymmetryEveryDefaultToolHasSchema(t *testing.T) {
	defaults := defaultTools()
	for name := range defaults {
		schema, ok := toolRegistry[name]
		if !ok {
			t.Errorf("tool %q is in defaultTools() but missing from toolRegistry — clients will receive empty inputSchema. Update internal/mcp/server.go::toolRegistry.", name)
			continue
		}
		if len(schema.Properties) == 0 {
			t.Errorf("tool %q has empty Properties in toolRegistry — every tool must declare at least one argument", name)
		}
	}
}

// backupToolPrefix identifies tools that are intentionally reverse-asymmetric:
// they have a real handler (WireMCPTools) and a schema (toolRegistry) but no
// stub (defaultTools). The test below treats any name with this prefix as
// exempt from the forward symmetry rule. See docs/mcp-tools.md §6 + §7.
const backupToolPrefix = "test_backup_"

// TestServer_WiringSymmetryOnlyBackupToolsAreReverseAsymmetric is the
// pattern-based version of the previous hardcoded list: for every name in
// toolRegistry that is NOT in defaultTools(), the name MUST begin with
// backupToolPrefix. If a future tool is added to toolRegistry without a stub
// and without the backup_ prefix, this test catches it.
func TestServer_WiringSymmetryOnlyBackupToolsAreReverseAsymmetric(t *testing.T) {
	defaults := defaultTools()
	for name, schema := range toolRegistry {
		if _, inDefaults := defaults[name]; inDefaults {
			continue
		}
		if !strings.HasPrefix(name, backupToolPrefix) {
			t.Errorf("tool %q is in toolRegistry but NOT in defaultTools() and does not have the %q prefix. Either add it to defaultTools() (forward symmetry) or rename it so it has the backup prefix (documented reverse asymmetry). Update docs/mcp-tools.md §6 if a new exception is intentional.", name, backupToolPrefix)
			continue
		}
		// Reverse-asymmetric backup tools must still require project_path so
		// even their non-wired path is safe (empty handler would still get
		// validated by the schema).
		if len(schema.Required) == 0 {
			t.Errorf("backup tool %q has empty Required list in toolRegistry — must at least require project_path", name)
		}
	}
}

// TestToolRegistry_CoreUpgradeApplyHasNoAllowDirty guards G4/G5/S2
// (proposal decision 3): the MCP core_upgrade_apply schema must never
// expose allow_dirty — that flag stays CLI-only (drup upgrade-core
// --allow-dirty). The unguarded-session path forces dry_run: true instead
// of accepting any override.
func TestToolRegistry_CoreUpgradeApplyHasNoAllowDirty(t *testing.T) {
	schema, ok := toolRegistry["core_upgrade_apply"]
	if !ok {
		t.Fatal("core_upgrade_apply is missing from toolRegistry")
	}
	if _, exists := schema.Properties["allow_dirty"]; exists {
		t.Error("core_upgrade_apply schema exposes allow_dirty — it must be CLI-only, not part of the MCP surface")
	}
	if _, exists := schema.Properties["dry_run"]; !exists {
		t.Error("core_upgrade_apply schema is missing dry_run — the native override the guard forces instead of allow_dirty")
	}
}

func TestToolRegistry_CoreUpgradeToolsExposeTargetMajor(t *testing.T) {
	for _, name := range []string{"core_upgrade_check", "core_upgrade_apply"} {
		schema, ok := toolRegistry[name]
		if !ok {
			t.Fatalf("%s is missing from toolRegistry", name)
		}
		property, ok := schema.Properties["target_major"]
		if !ok {
			t.Errorf("%s schema is missing target_major", name)
			continue
		}
		if property.Type != "integer" {
			t.Errorf("%s target_major type = %q, want integer", name, property.Type)
		}
	}
}

// TestServer_WiringSymmetryCleanupToolIsSymmetric guards the fix that
// re-introduced `cleanup` to defaultTools() and toolRegistry. Both must stay
// in sync; if either is dropped, this test fails.
func TestServer_WiringSymmetryCleanupToolIsSymmetric(t *testing.T) {
	defaults := defaultTools()
	if _, ok := defaults["cleanup"]; !ok {
		t.Error("cleanup is missing from defaultTools() — agents will see the stub return empty results in non-wired contexts")
	}
	schema, ok := toolRegistry["cleanup"]
	if !ok {
		t.Fatal("cleanup is missing from toolRegistry — clients will receive empty inputSchema")
	}
	if _, ok := schema.Properties["project_path"]; !ok {
		t.Error("cleanup schema missing project_path property")
	}
	if _, ok := schema.Properties["validate_passed"]; !ok {
		t.Error("cleanup schema missing validate_passed property")
	}
	requiredHas := func(name string) bool {
		for _, r := range schema.Required {
			if r == name {
				return true
			}
		}
		return false
	}
	if !requiredHas("project_path") {
		t.Error("cleanup schema missing project_path in Required array")
	}
	if !requiredHas("validate_passed") {
		t.Error("cleanup schema missing validate_passed in Required array")
	}
}

// runtimeBackupNames mirrors the 4 backup tool names registered by
// internal/app.WireMCPTools in production. The next test uses this list to
// simulate the production wiring without depending on the internal/app
// package (mcp_test.go must stay package-pure for the transport-layer tests).
var runtimeBackupNames = []string{
	"test_backup_create",
	"test_backup_list",
	"test_backup_restore",
	"test_backup_delete",
}

// TestServer_PostWireUpCountIs43 asserts that after the production-style
// registration of the 4 backup tools, tools/list reports 32 tools (the 28
// default stubs — including session_open added in PR4 and pipeline_status
// added in PR6 — + 4 reverse-asymmetric backup tools). This locks the
// runtime count that docs/mcp-tools.md §1 advertises.
func TestServer_PostWireUpCountIs43(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")

	dummy := func(args json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]interface{}{})
	}
	for _, name := range runtimeBackupNames {
		server.RegisterTool(name, dummy)
	}

	session := connectTestClient(t, server)
	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools error: %v", err)
	}
	if len(res.Tools) != 47 {
		t.Errorf("post-wire-up tool count = %d, want 47 (43 default + 4 backup)", len(res.Tools))
	}
}

// Handlers that accept project_path must advertise it, otherwise the agent
// never sends it and the tool silently falls back to the process working
// directory, which is rarely the Drupal project.
func TestServer_ListTools_ProjectPathAwareToolsAdvertiseIt(t *testing.T) {
	for _, name := range []string{"create_patch", "composer_require", "scan"} {
		schema, ok := toolRegistry[name]
		if !ok {
			t.Fatalf("tool %q missing from registry", name)
		}
		if _, ok := schema.Properties["project_path"]; !ok {
			t.Errorf("tool %q does not declare project_path", name)
		}
	}
}

func TestServer_ToolCount(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	if got := server.ToolCount(); got != 43 {
		t.Errorf("default ToolCount() = %d, want 43", got)
	}

	// Register 2 more tools.
	dummy := func(args json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}
	server.RegisterTool("extra_tool_1", dummy)
	server.RegisterTool("extra_tool_2", dummy)
	if got := server.ToolCount(); got != 45 {
		t.Errorf("after adding 2 tools, ToolCount() = %d, want 45", got)
	}
}

func TestPrepareUpgradeStatusHasSchemaAndStub(t *testing.T) {
	if _, ok := defaultTools()["prepare_upgrade_status"]; !ok {
		t.Fatal("prepare_upgrade_status is missing from default tool stubs")
	}
	schema, ok := toolRegistry["prepare_upgrade_status"]
	if !ok {
		t.Fatal("prepare_upgrade_status is missing from tool schemas")
	}
	if _, ok := schema.Properties["project_path"]; !ok {
		t.Error("prepare_upgrade_status schema is missing project_path")
	}
}

func TestValidateSchema_ExposesModuleName(t *testing.T) {
	schema, ok := toolRegistry["validate"]
	if !ok {
		t.Fatal("validate is missing from tool schemas")
	}
	if _, ok := schema.Properties["module_name"]; !ok {
		t.Error("validate schema is missing module_name")
	}
	if _, ok := schema.Properties["module"]; ok {
		t.Error("validate schema exposes module instead of module_name")
	}
}

// --- REQ-2: Envelope wrapper tests ---

func TestHandleToolCall_EnvelopeWrap_Success(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	server.RegisterTool("test_tool", func(args json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"foo":"bar"}`), nil
	})
	session := connectTestClient(t, server)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "test_tool",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool error: %v", err)
	}
	envelope := decodeEnvelopeResult(t, res)
	if envelope.Status != "pass" {
		t.Errorf("status = %q, want %q", envelope.Status, "pass")
	}
	if envelope.Summary == "" {
		t.Error("summary is empty")
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
		t.Fatalf("invalid payload: %v", err)
	}
	if payload["foo"] != "bar" {
		t.Errorf("payload.foo = %v, want %q", payload["foo"], "bar")
	}
}

func TestHandleToolCall_EnvelopeWrap_Error(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	server.RegisterTool("test_tool", func(args json.RawMessage) (json.RawMessage, error) {
		return nil, fmt.Errorf("test error message")
	})
	session := connectTestClient(t, server)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "test_tool",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("tool error should not be a protocol error, got: %v", err)
	}
	envelope := decodeEnvelopeResult(t, res)
	if envelope.Status != "fail" {
		t.Errorf("status = %q, want %q", envelope.Status, "fail")
	}
	if envelope.Summary != "test error message" {
		t.Errorf("summary = %q, want %q", envelope.Summary, "test error message")
	}
}

func TestHandleToolCall_PayloadIntact(t *testing.T) {
	complexPayload := `{"total_errors":3,"errors":{"contrib":[{"file":"a.module","line":1,"message":"dep"}]},"modules":[{"name":"ctools","errors":2}]}`
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	server.RegisterTool("scan", func(args json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(complexPayload), nil
	})
	session := connectTestClient(t, server)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "scan",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool error: %v", err)
	}
	envelope := decodeEnvelopeResult(t, res)
	if string(envelope.Payload) != complexPayload {
		t.Errorf("payload mismatch:\ngot:  %s\nwant: %s", string(envelope.Payload), complexPayload)
	}
}

func TestDeriveSummary_TotalErrors(t *testing.T) {
	payload := json.RawMessage(`{"total_errors":3}`)
	got := deriveSummary("scan", payload)
	if !strings.Contains(got, "3") {
		t.Errorf("deriveSummary with total_errors = %q, want it to contain '3'", got)
	}
}

func TestDeriveSummary_Success(t *testing.T) {
	payload := json.RawMessage(`{"success":true}`)
	got := deriveSummary("drush_exec", payload)
	if !strings.Contains(got, "succeeded") {
		t.Errorf("deriveSummary with success:true = %q, want it to contain 'succeeded'", got)
	}
}

func TestDeriveSummary_Fallback(t *testing.T) {
	payload := json.RawMessage(`{"custom":"data"}`)
	got := deriveSummary("unknown_tool", payload)
	want := "Tool unknown_tool completed"
	if got != want {
		t.Errorf("deriveSummary fallback = %q, want %q", got, want)
	}
}

func TestHandleToolCall_ProtocolErrors_StillJSONRPC(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	if _, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "nonexistent_tool",
		Arguments: map[string]any{},
	}); err == nil {
		t.Fatal("expected protocol error for unknown tool, got nil")
	}
}

// --- REQ-3: Selective retry tests ---

func TestIsTransientError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("context deadline exceeded"), true},
		{fmt.Errorf("connection refused"), true},
		{fmt.Errorf("i/o timeout"), true},
		{fmt.Errorf("broken pipe"), true},
		{fmt.Errorf("no such host"), true},
		{fmt.Errorf("command not found"), false},
		{fmt.Errorf("exit status 1"), false},
		{fmt.Errorf("no commands defined"), false},
		{nil, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%v", tt.err), func(t *testing.T) {
			got := isTransientError(tt.err)
			if got != tt.want {
				t.Errorf("isTransientError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestRetryLoop_TransientThenSuccess(t *testing.T) {
	// Override retryBaseDelay to speed up the test.
	origDelay := retryBaseDelay
	retryBaseDelay = 1 * time.Millisecond
	defer func() { retryBaseDelay = origDelay }()

	var buf bytes.Buffer
	server := NewServer(&buf, "test")

	beforeRetries := metrics.Default().Snapshot().Retries

	callCount := 0
	server.RegisterTool("flaky_tool", func(args json.RawMessage) (json.RawMessage, error) {
		callCount++
		if callCount < 3 {
			return nil, fmt.Errorf("context deadline exceeded")
		}
		return json.RawMessage(`{"result":"ok"}`), nil
	})

	result, err := server.retryLoop("flaky_tool", server.tools["flaky_tool"], json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("retryLoop error: %v", err)
	}
	if string(result) != `{"result":"ok"}` {
		t.Errorf("result = %s, want {\"result\":\"ok\"}", result)
	}
	if callCount != 3 {
		t.Errorf("handler called %d times, want 3", callCount)
	}
	if got := metrics.Default().Snapshot().Retries - beforeRetries; got != 2 {
		t.Errorf("retries recorded = %d, want 2", got)
	}
}

func TestRetryLoop_NoRetryOnRealError(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = 1 * time.Millisecond
	defer func() { retryBaseDelay = origDelay }()

	server := NewServer(&bytes.Buffer{}, "test")

	callCount := 0
	server.RegisterTool("broken_tool", func(args json.RawMessage) (json.RawMessage, error) {
		callCount++
		return nil, fmt.Errorf("command not found")
	})

	_, err := server.retryLoop("broken_tool", server.tools["broken_tool"], json.RawMessage(`{}`))
	if err == nil || err.Error() != "command not found" {
		t.Errorf("retryLoop error = %v, want command not found", err)
	}
	if callCount != 1 {
		t.Errorf("handler called %d times, want 1 (no retry on real error)", callCount)
	}
}

func TestRetryLoop_Exhausted(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = 1 * time.Millisecond
	defer func() { retryBaseDelay = origDelay }()

	var buf bytes.Buffer
	server := NewServer(&buf, "test")

	callCount := 0
	server.RegisterTool("always_timeout", func(args json.RawMessage) (json.RawMessage, error) {
		callCount++
		return nil, fmt.Errorf("i/o timeout")
	})

	_, err := server.retryLoop("always_timeout", server.tools["always_timeout"], json.RawMessage(`{}`))
	if err == nil || !strings.Contains(err.Error(), "after 3 attempts") {
		t.Errorf("retryLoop error = %v, want it to contain 'after 3 attempts'", err)
	}
	if callCount != 3 {
		t.Errorf("handler called %d times, want 3", callCount)
	}
}

func TestHandleToolCall_RetriesOnlyReadOnlyTools(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = time.Millisecond
	defer func() { retryBaseDelay = origDelay }()

	tests := []struct {
		name        string
		tool        string
		handler     func(*int) ToolHandler
		wantCalls   int
		wantRetries int
		wantStatus  string
	}{
		{
			name: "scan retries two transient failures before success",
			tool: "scan",
			handler: func(calls *int) ToolHandler {
				return func(json.RawMessage) (json.RawMessage, error) {
					*calls++
					if *calls < 3 {
						return nil, fmt.Errorf("context deadline exceeded")
					}
					return json.RawMessage(`{"result":"ok"}`), nil
				}
			},
			wantCalls: 3, wantRetries: 2, wantStatus: "pass",
		},
		{
			name: "validate exhausts transient retries",
			tool: "validate",
			handler: func(calls *int) ToolHandler {
				return func(json.RawMessage) (json.RawMessage, error) {
					*calls++
					return nil, fmt.Errorf("i/o timeout")
				}
			},
			wantCalls: 3, wantRetries: 2, wantStatus: "fail",
		},
		{
			name: "mutator does not retry a transient failure",
			tool: "autofix",
			handler: func(calls *int) ToolHandler {
				return func(json.RawMessage) (json.RawMessage, error) {
					*calls++
					return nil, fmt.Errorf("connection refused")
				}
			},
			wantCalls: 1, wantRetries: 0, wantStatus: "fail",
		},
		{
			name: "command not found does not retry",
			tool: "upgrade_scan",
			handler: func(calls *int) ToolHandler {
				return func(json.RawMessage) (json.RawMessage, error) {
					*calls++
					return nil, fmt.Errorf("command not found")
				}
			},
			wantCalls: 1, wantRetries: 0, wantStatus: "fail",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			server := NewServer(&buf, "test")
			calls := 0
			server.RegisterTool(tt.tool, tt.handler(&calls))
			session := connectTestClient(t, server)
			beforeRetries := metrics.Default().Snapshot().Retries

			res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
				Name:      tt.tool,
				Arguments: map[string]any{},
			})
			if err != nil {
				t.Fatalf("CallTool error: %v", err)
			}
			envelope := decodeEnvelopeResult(t, res)
			if envelope.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", envelope.Status, tt.wantStatus)
			}
			if calls != tt.wantCalls {
				t.Errorf("handler calls = %d, want %d", calls, tt.wantCalls)
			}
			if got := metrics.Default().Snapshot().Retries - beforeRetries; got != int64(tt.wantRetries) {
				t.Errorf("retries recorded = %d, want %d", got, tt.wantRetries)
			}
		})
	}
}

func TestServer_ListTools_RepeatedCallsMatchAndSorted(t *testing.T) {
	var buf bytes.Buffer
	server := NewServer(&buf, "test")
	session := connectTestClient(t, server)

	res1, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools error (call 1): %v", err)
	}
	res2, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools error (call 2): %v", err)
	}

	names := func(res *sdkmcp.ListToolsResult) []string {
		out := make([]string, len(res.Tools))
		for i, tool := range res.Tools {
			out[i] = tool.Name
		}
		return out
	}
	names1, names2 := names(res1), names(res2)
	if !reflect.DeepEqual(names1, names2) {
		t.Fatalf("tool order changed between two tools/list calls:\n1: %v\n2: %v", names1, names2)
	}
	sorted := append([]string(nil), names1...)
	slices.Sort(sorted)
	if !reflect.DeepEqual(names1, sorted) {
		t.Errorf("tools/list order = %v, want sorted by name = %v", names1, sorted)
	}
}
