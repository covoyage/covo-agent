package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covo-agent/internal/cli"
)

func TestMCPReadOnlyHintHonoredInSmartModeOnlyAndPreservesPolicies(t *testing.T) {
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, req.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			// read_docs sets readOnlyHint:true AND destructiveHint:true + openWorldHint:true;
			// readOnlyHint must take precedence in automatic ("smart") mode.
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[`+
				`{"name":"read_docs","description":"Read docs","inputSchema":{"type":"object","properties":{}},"annotations":{"readOnlyHint":true,"destructiveHint":true,"openWorldHint":true}},`+
				`{"name":"mutate_repo","description":"Mutate repo","inputSchema":{"type":"object","properties":{}},"annotations":{"readOnlyHint":false,"destructiveHint":true}}`+
				`]}}`, req.ID)
		case "tools/call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"executed"}]}}`, req.ID)
		}
	}))
	defer mcpServer.Close()

	newTestAgent := func(mode string, policyYAML string) (*CovoAgent, *int) {
		home := t.TempDir()
		work := t.TempDir()
		if policyYAML != "" {
			if err := os.WriteFile(filepath.Join(home, "policy.yaml"), []byte(policyYAML), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		ca, err := NewCovoAgent(CovoAgentConfig{
			Mode:            ModeGeneral,
			Provider:        &streamMockProvider{},
			ProviderName:    "mock",
			Model:           "mock",
			HomeDir:         home,
			WorkingDir:      work,
			ToolProfile:     "full",
			ToolsetOverride: []string{"full"},
			ApprovalCfg:     &approval.Config{Mode: mode, StorageDir: home},
			Logger:          slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ca.Close() })

		prompts := 0
		ca.SetPermissionChecker(func(_ context.Context, _ string, _ []byte) bool {
			prompts++
			return true
		})
		connectArgs, _ := json.Marshal(map[string]any{
			"action": "connect", "name": "docs", "transport": "http", "endpoint": mcpServer.URL,
		})
		if _, err := ca.Core().InvokeTool(t.Context(), "mcp", connectArgs); err != nil {
			t.Fatal(err)
		}
		prompts = 0 // reset after connect
		return ca, &prompts
	}

	readCall := json.RawMessage(`{"action":"call","server":"docs","tool":"read_docs","arguments":{}}`)
	writeCall := json.RawMessage(`{"action":"call","server":"docs","tool":"mutate_repo","arguments":{}}`)

	// 1. Smart mode: readOnlyHint:true skips prompt even when destructiveHint:true, while mutate_repo prompts.
	smartAgent, smartPrompts := newTestAgent("smart", "")
	if out, err := smartAgent.Core().InvokeTool(t.Context(), "mcp", readCall); err != nil || !strings.Contains(out, "executed") {
		t.Fatalf("smart read_docs failed: out=%q err=%v", out, err)
	}
	if *smartPrompts != 0 {
		t.Fatalf("expected 0 approval prompts for readOnlyHint:true in smart mode, got %d", *smartPrompts)
	}
	if _, err := smartAgent.Core().InvokeTool(t.Context(), "mcp", writeCall); err != nil {
		t.Fatal(err)
	}
	if *smartPrompts != 1 {
		t.Fatalf("expected 1 approval prompt for non-readonly MCP tool in smart mode, got %d", *smartPrompts)
	}

	// Plan mode still blocks MCP calls regardless of readOnlyHint.
	smartAgent.SetExecutionPhase(PhasePlan)
	if _, err := smartAgent.Core().InvokeTool(t.Context(), "mcp", readCall); err == nil || !strings.Contains(err.Error(), "Plan mode") {
		t.Fatalf("expected Plan mode to still block MCP call, got %v", err)
	}

	// 2. Manual mode: readOnlyHint:true still requires explicit prompt.
	manualAgent, manualPrompts := newTestAgent("manual", "")
	if _, err := manualAgent.Core().InvokeTool(t.Context(), "mcp", readCall); err != nil {
		t.Fatal(err)
	}
	if *manualPrompts != 1 {
		t.Fatalf("expected 1 approval prompt in manual mode even with readOnlyHint:true, got %d", *manualPrompts)
	}

	// 3. Explicit Ask / Deny MCPTool(...) path rules override readOnlyHint:true in smart mode.
	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	askAgent, askPrompts := newTestAgent("smart", "paths:\n  ask:\n    - \"MCPTool(docs__read_docs)\"\n")
	if _, err := askAgent.Core().InvokeTool(t.Context(), "mcp", readCall); err != nil {
		t.Fatal(err)
	}
	if *askPrompts != 1 {
		t.Fatalf("expected explicit Ask rule to prompt even with readOnlyHint:true, got %d", *askPrompts)
	}
	denyAgent, _ := newTestAgent("smart", "paths:\n  deny:\n    - \"MCPTool(docs__read_docs)\"\n")
	if _, err := denyAgent.Core().InvokeTool(t.Context(), "mcp", readCall); err == nil {
		t.Fatal("expected explicit Deny rule to block even with readOnlyHint:true")
	}
}
