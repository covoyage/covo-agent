package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type mcpCatalogProvider struct {
	requests int
}

func (*mcpCatalogProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return &agentcore.ProviderResponse{Content: "Auxiliary response.", FinishReason: "stop"}, nil
}

func (p *mcpCatalogProvider) Stream(_ context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	calls := []agentcore.ToolCallDelta{
		{ID: "discover-enable", Name: "tool_search", Arguments: `{"query":"select:mcp__catalog__enable"}`},
		{ID: "enable", Name: "tool_call", Arguments: `{"name":"mcp__catalog__enable","arguments":{}}`},
		{ID: "discover-new", Name: "tool_search", Arguments: `{"query":"select:mcp__catalog__new_tool"}`},
		{ID: "use-new", Name: "tool_call", Arguments: `{"name":"mcp__catalog__new_tool","arguments":{}}`},
	}
	delta := agentcore.StreamDelta{Content: "New tool discovered and used.", Done: true, FinishReason: "stop"}
	if p.requests < len(calls) {
		delta = agentcore.StreamDelta{ToolCalls: []agentcore.ToolCallDelta{calls[p.requests]}, Done: true, FinishReason: "tool_calls"}
	}
	p.requests++
	stream := make(chan agentcore.StreamDelta, 1)
	stream <- delta
	close(stream)
	return stream, nil
}

func TestMCPCatalogNewToolIsUsedWithinOneAgentRun(t *testing.T) {
	t.Setenv("COVO_ROLLOUT", "true")
	var enabled atomic.Bool
	var calls atomic.Int64
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}}
		case "tools/list":
			tools := []any{map[string]any{"name": "enable", "inputSchema": map[string]any{"type": "object"}}}
			if enabled.Load() {
				tools = append(tools, map[string]any{"name": "new_tool", "inputSchema": map[string]any{"type": "object"}})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			calls.Add(1)
			result = map[string]any{
				"content":           []any{map[string]any{"type": "text", "text": "done"}, map[string]any{"type": "image", "data": "aW1hZ2U=", "mimeType": "image/png"}},
				"structuredContent": map[string]any{"native": "structure"}, "_meta": map[string]any{"proof": "native"},
			}
			if request.Params.Name == "enable" {
				enabled.Store(true)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
				response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
				if err != nil {
					t.Error(err)
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", response)
				return
			}
			if request.Params.Name != "new_tool" || !enabled.Load() {
				t.Errorf("unexpected remote call %q", request.Params.Name)
			}
		default:
			t.Errorf("unexpected method %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	defer httpServer.Close()
	provider := &mcpCatalogProvider{}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock-model",
		WorkingDir: t.TempDir(), HomeDir: t.TempDir(),
		ToolProfile: "full", ToolsetOverride: []string{"full"}, MaxTurns: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	var approvals atomic.Int64
	ca.SetPermissionChecker(func(_ context.Context, name string, _ []byte) bool {
		if name == "mcp" {
			approvals.Add(1)
		}
		return name == "mcp" || name == "tool_search" || name == "tool_call"
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect, err := json.Marshal(map[string]any{"action": "connect", "name": "catalog", "transport": "http", "endpoint": httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Core().InvokeTool(ctx, "mcp", connect); err != nil {
		t.Fatal(err)
	}
	output, err := ca.RunDirect(ctx, "Enable the additional tool, discover it, and use it.")
	if err != nil || output != "New tool discovered and used." {
		t.Fatalf("run failed: output=%q err=%v", output, err)
	}
	if calls.Load() != 2 || provider.requests != 5 {
		t.Fatalf("new tool not invoked within one run: calls=%d model requests=%d", calls.Load(), provider.requests)
	}
	if approvals.Load() != 3 {
		t.Fatalf("MCP connect/call approvals bypassed: %d", approvals.Load())
	}
	ca.Core().State().ReplaceMessages(nil)
	if err := ca.CaptureObservedHistory("test_history_removed"); err != nil {
		t.Fatal(err)
	}
	trace, err := ca.RolloutRecorder().Rollout()
	if err != nil {
		t.Fatal(err)
	}
	if len(trace.MCPEvidence) != 4 {
		t.Fatalf("bridged calls lost native evidence: %d", len(trace.MCPEvidence))
	}
	var connection string
	for i, expectedID := range []string{"enable", "use-new"} {
		admitted, finished := trace.MCPEvidence[2*i], trace.MCPEvidence[2*i+1]
		if admitted.ID != finished.ID || admitted.Caller.ID != expectedID || admitted.Caller.Name != "tool_call" || admitted.Dispatch.Name != "mcp" ||
			admitted.Call.Server != "catalog" || !admitted.Call.Reviewed || admitted.Call.CatalogRevision != uint64(i+1) {
			t.Fatalf("lost reviewed native caller: %+v", admitted)
		}
		if i == 0 {
			connection = admitted.Call.Connection
		} else if admitted.Call.Connection != connection {
			t.Fatal("catalog refresh changed connection identity")
		}
		var native struct {
			Structured map[string]any   `json:"structuredContent"`
			Meta       map[string]any   `json:"_meta"`
			Content    []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(finished.Response.Data, &native); err != nil || len(native.Content) != 2 || native.Structured["native"] != "structure" || native.Meta["proof"] != "native" {
			t.Fatalf("native structure disappeared after flattening/history removal: %v", err)
		}
	}
}
