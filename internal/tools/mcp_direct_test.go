package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type directMCPProvider struct {
	requests [][]agentcore.ToolDefinition
	call     bool
}

func (p *directMCPProvider) Complete(_ context.Context, request *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	p.requests = append(p.requests, request.Tools)
	if p.call && len(p.requests) == 1 {
		return &agentcore.ProviderResponse{ToolCalls: []agentcore.ToolCall{{ID: "direct-call", Name: "mcp__server__query", Arguments: "{}"}}}, nil
	}
	return &agentcore.ProviderResponse{Content: "done"}, nil
}
func (*directMCPProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	panic("unexpected streaming")
}

func directMCPFixture(t *testing.T, definitions []mcpToolDef) (*Extension, *catalogMCPClient, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	client := &catalogMCPClient{list: func(context.Context, int64) ([]mcpToolDef, error) { return definitions, nil },
		call: func(context.Context, string, map[string]any) (json.RawMessage, error) {
			calls.Add(1)
			return json.RawMessage(`{"content":[{"type":"text","text":"remote result"}]}`), nil
		}}
	server := &mcpServer{config: mcpServerConfig{Name: "server"}, client: client, connected: true, tools: definitions, catalogRevision: 1}
	store := NewMCPStore()
	store.servers["server"] = server
	extension := &Extension{mcpStore: store, logger: slog.New(slog.DiscardHandler)}
	return extension, client, calls
}

func TestMCPDirectUsesCompleteSentSchemaAndExistingTransport(t *testing.T) {
	extension, _, calls := directMCPFixture(t, []mcpToolDef{catalogTool("query")})
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: []string{"query"}}})
	provider := &directMCPProvider{call: true}
	core := agentcore.New(agentcore.Config{ModelConfig: agentcore.ModelConfig{Provider: provider}, Lifecycle: extension,
		Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore)}})
	defer core.Close()
	if _, err := core.Run(context.Background(), "query remote data"); err != nil || calls.Load() != 1 {
		t.Fatal("direct call did not use the guarded MCP transport", err, calls.Load())
	}
	found := false
	for _, definition := range provider.requests[0] {
		found = found || definition.Name == "mcp__server__query" && definition.Parameters["type"] == "object"
	}
	if !found {
		t.Fatal("model did not receive the full direct schema")
	}
	if _, err := core.InvokeTool(context.Background(), "mcp__server__query", json.RawMessage("{}")); err == nil || !strings.Contains(err.Error(), "schema_required") {
		t.Fatal("standalone direct invocation silently adopted a prior model's review", err)
	}
}

func TestMCPDirectRejectsCatalogChangeDuringApproval(t *testing.T) {
	extension, client, calls := directMCPFixture(t, []mcpToolDef{catalogTool("query")})
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: []string{"query"}}})
	provider := &directMCPProvider{call: true}
	core := agentcore.New(agentcore.Config{ModelConfig: agentcore.ModelConfig{Provider: provider}, Lifecycle: extension,
		Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore)}, ExecutionConfig: agentcore.ExecutionConfig{GlobalBefore: []agentcore.BeforeHook{
			func(_ context.Context, hook *agentcore.HookContext) error {
				if hook.ToolName == "mcp" {
					client.revision.Add(1)
				}
				return nil
			},
		}}})
	defer core.Close()
	if _, err := core.Run(context.Background(), "query"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("direct MCP bypassed post-approval source/revision validation")
	}
	stale := false
	for _, message := range core.State().Messages() {
		stale = stale || strings.Contains(message.Content, "schema_changed")
	}
	if !stale {
		t.Fatal("catalog change was not reported to the model")
	}
}

func TestMCPDirectBudgetsFullDefinitionsAndKeepsDiscovery(t *testing.T) {
	var remote []mcpToolDef
	var names []string
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("query_%02d", i)
		remote = append(remote, catalogTool(name))
		names = append(names, name)
	}
	oversized := catalogTool("oversized")
	oversized.Description = strings.Repeat("中文<&>", 5000)
	remote = append(remote, oversized)
	names = append(names, "oversized", "missing", "*")
	extension, _, _ := directMCPFixture(t, remote)
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: names}})
	provider := &directMCPProvider{}
	core := agentcore.New(agentcore.Config{ModelConfig: agentcore.ModelConfig{Provider: provider}, Lifecycle: extension,
		Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore)}})
	defer core.Close()
	if _, err := core.Run(context.Background(), "inspect"); err != nil {
		t.Fatal(err)
	}
	var direct []agentcore.ToolDefinition
	for _, definition := range provider.requests[0] {
		if strings.HasPrefix(definition.Name, "mcp__") {
			direct = append(direct, definition)
			if definition.Name == "mcp__server__oversized" || definition.Name == "mcp__server__missing" {
				t.Fatal("invalid direct schema was exposed")
			}
		}
	}
	encoded, err := json.Marshal(direct)
	if err != nil || len(direct) != maxDirectMCPTools || len(encoded) > maxDirectMCPBytes {
		t.Fatal("full-definition count/byte budget failed", len(direct), len(encoded), err)
	}
	catalog, err := extension.mcpStore.discoverySnapshot()
	if err != nil || len(catalog) != len(remote) {
		t.Fatal("direct omission removed the deferred discovery path", err)
	}
}

func TestMCPDirectStillRequiresTransportApproval(t *testing.T) {
	extension, _, calls := directMCPFixture(t, []mcpToolDef{catalogTool("query")})
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: []string{"query"}}})
	core := agentcore.New(agentcore.Config{ModelConfig: agentcore.ModelConfig{Provider: &directMCPProvider{call: true}}, Lifecycle: extension,
		Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore)}, ExecutionConfig: agentcore.ExecutionConfig{GlobalBefore: []agentcore.BeforeHook{
			func(_ context.Context, hook *agentcore.HookContext) error {
				if hook.ToolName == "mcp" {
					return fmt.Errorf("approval denied")
				}
				return nil
			},
		}}})
	defer core.Close()
	if _, err := core.Run(context.Background(), "query"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("direct model visibility authorized MCP execution")
	}
}

func TestMCPDirectReconciliationDoesNotReplaceLocalTools(t *testing.T) {
	extension, _, _ := directMCPFixture(t, []mcpToolDef{catalogTool("query")})
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: []string{"query"}}})
	local := &agentcore.Tool{Name: "mcp__server__query", Description: "local binding"}
	core := agentcore.New(agentcore.Config{Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore), local}})
	defer core.Close()
	if err := extension.BeforeTurn(context.Background(), &agentcore.AgentRunContext{Agent: core}); err != nil {
		t.Fatal(err)
	}
	current, _ := core.GetTool(local.Name)
	if current != local {
		t.Fatal("direct selection stole a registered local name")
	}
}

func TestMCPListCountsAndMarksAlwaysDirectTools(t *testing.T) {
	extension, _, _ := directMCPFixture(t, []mcpToolDef{catalogTool("query"), catalogTool("write")})
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: []string{"query"}}})
	core := agentcore.New(agentcore.Config{Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore)}})
	defer core.Close()
	if err := extension.BeforeTurn(context.Background(), &agentcore.AgentRunContext{Agent: core}); err != nil {
		t.Fatal(err)
	}
	listed, err := handleList(extension.mcpStore)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"direct_count":1`) ||
		!strings.Contains(string(encoded), `"direct_tools":["mcp__server__query"]`) ||
		!strings.Contains(string(encoded), `"direct":true`) {
		t.Fatalf("mcp list did not count or mark always-direct tools: %s", encoded)
	}
}

func TestMCPStderrWriterLogsRedactedDebugAndRetainsTail(t *testing.T) {
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := newMCPStderrWriter("docs", logger)
	_, _ = w.Write([]byte("booting server\n   \nAuthorization: Bearer super-secret-token-12345\nready"))
	tail := w.Tail()

	logged := buf.String()
	if !strings.Contains(logged, `msg="mcp server stderr"`) || !strings.Contains(logged, "server=docs") || !strings.Contains(logged, "booting server") || !strings.Contains(logged, "ready") {
		t.Fatalf("expected debug stderr logs, got: %s", logged)
	}
	if strings.Contains(logged, "super-secret-token-12345") || strings.Contains(tail, "super-secret-token-12345") {
		t.Fatalf("stderr output leaked secret: log=%s tail=%s", logged, tail)
	}
	if !strings.Contains(tail, "booting server") || !strings.Contains(tail, "ready") {
		t.Fatalf("expected stderr tail lines, got: %q", tail)
	}
}

func TestMCPListReportsUnmatchedAlwaysDirectTools(t *testing.T) {
	extension, _, _ := directMCPFixture(t, []mcpToolDef{catalogTool("query")})
	extension.setDirectMCPSelections(map[string]MCPConfig{"server": {AlwaysDirectTools: []string{"query", "qurey"}}})
	core := agentcore.New(agentcore.Config{Tools: []*agentcore.Tool{buildMCPTool(extension.mcpStore)}})
	defer core.Close()
	if err := extension.BeforeTurn(context.Background(), &agentcore.AgentRunContext{Agent: core}); err != nil {
		t.Fatal(err)
	}
	listed, err := handleList(extension.mcpStore)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"unmatched_direct_tools":["mcp__server__qurey"]`) {
		t.Fatalf("expected unmatched_direct_tools in mcp list, got: %s", encoded)
	}
}


