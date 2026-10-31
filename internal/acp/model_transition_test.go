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
	"github.com/covoyage/covonaut/agentcore"
)

type transitionACPProvider struct{ fail bool }

func (p *transitionACPProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	if p.fail {
		return nil, errors.New("summary unavailable")
	}
	return &agentcore.ProviderResponse{Content: `{"active_task":"preserved human task"}`}, nil
}
func (*transitionACPProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	out := make(chan agentcore.StreamDelta, 1)
	out <- agentcore.StreamDelta{Done: true, Content: "done"}
	close(out)
	return out, nil
}

type transitionEditorFS struct{}

func (transitionEditorFS) ReadTextFile(string) ([]byte, error) {
	return []byte("unsaved editor content"), nil
}
func (transitionEditorFS) WriteTextFile(string, []byte) error { return nil }

func TestACPReplacementPreservesHistoryPermissionsAndEditorBackend(t *testing.T) {
	work := t.TempDir()
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{Mode: agent.ModeGeneral, Provider: &transitionACPProvider{}, ProviderName: "mock", Model: "old", HomeDir: t.TempDir(), WorkingDir: work, ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	instance := newCovoAgentInstance(ca, &cli.Config{})
	defer instance.Close()
	ca.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "preserve this history"})
	instance.SetPermissionRequester(func(_ string, name string, _ any) bool { return name != "bash" })
	instance.SetFileSystem(transitionEditorFS{})
	err = instance.Rebuild("general", "new-target")
	if _, supported := any(ca.Core()).(interface {
		PreviewModelRequest(context.Context, []agentcore.Message) (*agentcore.ProviderRequest, error)
	}); !supported {
		if !errors.Is(err, agent.ErrModelTransitionSDK) || instance.Core() != ca.Core() {
			t.Fatal("old SDK did not reject unsupported ACP replacement")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if instance.Model() != "new-target" || instance.Core() == ca.Core() || instance.Core().State().Messages()[0].Content != "preserve this history" {
		t.Fatal("ACP replacement did not preserve history")
	}
	called := false
	instance.Core().RegisterTools(&agentcore.Tool{Name: "bash", Parameters: map[string]any{"type": "object"}, Func: func(context.Context, json.RawMessage) (any, error) { called = true; return "executed", nil }})
	if _, err := instance.Core().InvokeTool(context.Background(), "bash", json.RawMessage(`{"command":"echo anything"}`)); err == nil || called {
		t.Fatal("replacement dropped the ACP permission callback")
	}
	path := filepath.Join(work, "buffer.txt")
	if err := os.WriteFile(path, []byte("disk content"), 0600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"path": path})
	text, err := instance.Core().InvokeTool(context.Background(), "read", args)
	if err != nil || !strings.Contains(text, "unsaved editor content") {
		t.Fatalf("replacement dropped the editor backend: %q %v", text, err)
	}
	instance.busy.Store(true)
	if err := instance.Rebuild("general", "another"); err == nil || instance.Model() != "new-target" {
		t.Fatal("busy ACP switch was accepted")
	}
	instance.busy.Store(false)
}

func TestACPFailedCompactionRetainsOriginalAgentAndHistory(t *testing.T) {
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{Mode: agent.ModeGeneral, Provider: &transitionACPProvider{fail: true}, ProviderName: "mock", Model: "old", HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler), ModelContextLength: 1000000})
	if err != nil {
		t.Fatal(err)
	}
	instance := newCovoAgentInstance(ca, &cli.Config{})
	defer instance.Close()
	for range 24 {
		ca.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: strings.Repeat("preserve old ", 3000)})
	}
	if err := instance.Rebuild("general", "unknown-target"); err == nil {
		t.Fatal("failed ACP compression reported success")
	}
	if instance.Core() != ca.Core() || instance.Model() != "old" || len(ca.State().Messages()) != 24 {
		t.Fatal("failed ACP transition discarded old state")
	}
}
