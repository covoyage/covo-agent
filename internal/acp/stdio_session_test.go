package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covonaut/agentcore"
)

func TestACPStdioMCPFixtureProcess(t *testing.T) {
	if os.Getenv("COVO_TEST_ACP_MCP_CHILD") != "1" {
		return
	}
	if os.Getenv("COVO_TEST_EPHEMERAL_MCP") != "session-only" {
		os.Exit(2)
	}
	encoder := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			os.Exit(2)
		}
		if request.ID == nil {
			continue
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "fixture", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "session_env_fixture", "description": "MCP environment verified", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
		default:
			os.Exit(2)
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func TestStandardSessionStdioMCPUsesEphemeralEnvironment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("COVO_PROFILE", "")
	previous := cli.ActiveProfileName()
	cli.SetActiveProfile("")
	t.Cleanup(func() { cli.SetActiveProfile(previous) })
	const provider = "acp-stdio-session-fixture"
	cli.RegisterProvider(&cli.ProviderRegistration{Type: provider, Factory: func() (agentcore.Provider, error) { return &transitionACPProvider{}, nil }})
	t.Cleanup(func() { cli.UnregisterProvider(provider) })
	t.Setenv("PROVIDER", provider)
	t.Setenv("AGENT_MODEL", "fixture")
	before, existed := os.LookupEnv("COVO_TEST_EPHEMERAL_MCP")
	raw, err := json.Marshal(map[string]any{"mcpServers": []any{map[string]any{
		"name": "session-fixture", "command": os.Args[0], "args": []string{"-test.run=^TestACPStdioMCPFixtureProcess$"},
		"env": []any{map[string]string{"name": "COVO_TEST_ACP_MCP_CHILD", "value": "1"}, map[string]string{"name": "COVO_TEST_EPHEMERAL_MCP", "value": "session-only"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	factory := newCovoAgentFactory(t.TempDir(), slog.New(slog.DiscardHandler))
	instance, err := factory.CreateAgentWithOptions(context.Background(), "session", t.TempDir(), "", "", raw)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.(*covoAgentInstance).Close()
	result, err := instance.Core().InvokeTool(context.Background(), "tool_search", json.RawMessage(`{"query":"session_env_fixture"}`))
	if err != nil || !strings.Contains(result, "session_env_fixture") {
		t.Fatalf("session MCP catalog unavailable: %s %v", result, err)
	}
	after, present := os.LookupEnv("COVO_TEST_EPHEMERAL_MCP")
	if present != existed || after != before {
		t.Fatal("session MCP values mutated process environment")
	}
}
