package acp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/contextdata"
	agenttools "github.com/covoyage/covo-agent/internal/tools"
	acplib "github.com/covoyage/covonaut/acp"
	"github.com/covoyage/covonaut/agentcore"
)

func TestHostOptionsRejectCollisionsAndPreserveEphemeralValues(t *testing.T) {
	raw := json.RawMessage(`{"mcpServers":[{"name":"host","command":"fixture","env":[{"name":"TOKEN","value":"ephemeral"}]}],"_meta":{"covo":{"model":"openai:test","mode":"code"}}}`)
	options, servers, err := parseHostOptions(raw, nil)
	if err != nil || options.Model != "openai:test" || servers["host"].EnvValues["TOKEN"] != "ephemeral" || !servers["host"].Strict {
		t.Fatal(options, err)
	}
	encoded, err := json.Marshal(servers)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "ephemeral") {
		t.Fatal("MCP secret serialized")
	}
	if _, _, err := parseHostOptions(raw, map[string]agenttools.MCPConfig{"host": {Command: "original"}}); err == nil {
		t.Fatal("collision accepted")
	}
	if _, _, err := parseHostOptions(json.RawMessage(`{"mcpServers":[{"name":"x","type":"sse","url":"https://example.invalid"}]}`), nil); err == nil {
		t.Fatal("unsupported transport accepted")
	}
}

func TestHostBriefExactBudgetAndMalformedMetadataPreservation(t *testing.T) {
	for _, size := range []int{hostBriefBytes, hostBriefBytes + 1} {
		raw, err := json.Marshal(map[string]any{"_meta": map[string]any{"covo": hostRuntimeOptions{SystemPrompt: strings.Repeat("a", size)}}})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = parseHostOptions(raw, nil)
		if (err != nil) != (size > hostBriefBytes) {
			t.Fatal(size, err)
		}
	}
	store := newFileSessionStore(t.TempDir())
	original := []byte("damaged")
	if err := os.WriteFile(store.path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSessionMeta(acplib.SessionMeta{SessionID: "session"}); err == nil {
		t.Fatal("damaged metadata overwritten")
	}
	current, err := os.ReadFile(store.path)
	if err != nil || string(current) != string(original) {
		t.Fatal("metadata changed", err)
	}
}

func TestACPCrossProviderTransitionAndCorrelatedPermission(t *testing.T) {
	const target = "acp-cross-provider-fixture"
	cli.RegisterProvider(&cli.ProviderRegistration{Type: target, Factory: func() (agentcore.Provider, error) { return &transitionACPProvider{}, nil }})
	t.Cleanup(func() { cli.UnregisterProvider(target) })
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{Mode: agent.ModeGeneral, Provider: &transitionACPProvider{}, ProviderName: "old",
		Model: "old-model", HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	instance := newCovoAgentInstance(ca, &cli.Config{})
	instance.qualifiedModels = true
	defer instance.Close()
	ca.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "preserve"})
	if err := instance.Rebuild("general", target+":new-model"); err != nil {
		t.Fatal(err)
	}
	if instance.Model() != target+":new-model" || instance.Core().State().Messages()[0].Content != "preserve" {
		t.Fatal("provider/history mismatch")
	}
	instance.SetPermissionRequesterContext(func(_ context.Context, id, _ string, _ any) bool {
		if id == "" {
			t.Error("approval lost tool call ID")
		}
		return false
	})
	instance.Core().RegisterTools(&agentcore.Tool{Name: "bash", Parameters: map[string]any{"type": "object"}, Func: func(context.Context, json.RawMessage) (any, error) { t.Fatal("denied tool executed"); return nil, nil }})
	_, err = instance.Core().InvokeTool(context.Background(), "bash", json.RawMessage(`{"command":"echo fixture"}`))
	if err == nil {
		t.Fatal("approval denial lost")
	}
	if err := instance.Rebuild("general", "unregistered:bad"); err == nil || instance.Model() != target+":new-model" {
		t.Fatal("unknown provider silently fell back")
	}
}

func TestFileSessionStoreMissingIsDistinct(t *testing.T) {
	store := newFileSessionStore(t.TempDir())
	_, err := store.LoadSessionMeta("missing")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := store.SaveSessionMeta(acplib.SessionMeta{SessionID: "new"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(store.path), "acp_sessions.json")); err != nil {
		t.Fatal(err)
	}
}

func TestACPHostContextDoesNotDuplicateAfterSubdirectoryContext(t *testing.T) {
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{
		Mode: agent.ModeGeneral, Provider: &transitionACPProvider{}, ProviderName: "mock",
		Model: "model", HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal",
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	instance := newCovoAgentInstance(ca, &cli.Config{})
	defer instance.Close()
	instance.hostContext = `{"source":"acp-host","instructions":"host brief v1"}`

	if _, err := instance.Run(context.Background(), "first turn"); err != nil {
		t.Fatal(err)
	}
	subMsg, err := contextdata.NewMessage(contextdata.ProjectName, `<project_instructions path="sub/AGENTS.md">sub rule</project_instructions>`)
	if err != nil {
		t.Fatal(err)
	}
	ca.State().AddMessage(subMsg)

	if _, err := instance.Run(context.Background(), "second turn"); err != nil {
		t.Fatal(err)
	}
	hostCount := 0
	for _, m := range ca.State().Messages() {
		if contextdata.IsACPHostMessage(m) {
			hostCount++
		}
	}
	if hostCount != 1 {
		t.Fatalf("expected 1 ACP host context message after subdirectory context, got %d", hostCount)
	}

	instance.hostContext = `{"source":"acp-host","instructions":"host brief v2"}`
	if _, err := instance.Run(context.Background(), "third turn"); err != nil {
		t.Fatal(err)
	}
	hostCount = 0
	var latest string
	for _, m := range ca.State().Messages() {
		if contextdata.IsACPHostMessage(m) {
			hostCount++
			latest = m.Content
		}
	}
	if hostCount != 2 || latest != instance.hostContext {
		t.Fatalf("updated ACP host context not appended cleanly: count=%d latest=%q", hostCount, latest)
	}
}
