package acp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/workspace"
	acplib "github.com/covoyage/covonaut/acp"
	"github.com/covoyage/covonaut/agentcore"
)

type effortACPProvider struct{ transitionACPProvider }

func (*effortACPProvider) SupportedThinkingEfforts(string) []string {
	return []string{"low", "high"}
}

func parityACPFactory(t *testing.T) *covoAgentFactory {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("COVO_PROFILE", "")
	t.Setenv("COVO_WORKSPACE_ONLY", "true")
	previous := cli.ActiveProfileName()
	cli.SetActiveProfile("")
	t.Cleanup(func() { cli.SetActiveProfile(previous) })
	const provider = "acp-parity-fixture"
	cli.RegisterProvider(&cli.ProviderRegistration{Type: provider, Factory: func() (agentcore.Provider, error) { return &effortACPProvider{}, nil }})
	t.Cleanup(func() { cli.UnregisterProvider(provider) })
	t.Setenv("PROVIDER", provider)
	t.Setenv("AGENT_MODEL", "fixture")
	t.Setenv("COVO_THINKING_EFFORT", "")
	t.Setenv("COVO_THINKING_DISPLAY", "")
	return newCovoAgentFactory(t.TempDir(), slog.New(slog.DiscardHandler))
}

func TestACPAdditionalDirectoriesPreserveWorkspaceGates(t *testing.T) {
	factory := parityACPFactory(t)
	cwd, extra, outside := t.TempDir(), t.TempDir(), t.TempDir()
	options, err := json.Marshal(map[string]any{"additionalDirectories": []string{extra}})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := factory.CreateAgentWithOptions(t.Context(), "directories", cwd, "", "", options)
	if err != nil {
		t.Fatal(err)
	}
	instance := agent.(*covoAgentInstance)
	defer instance.Close()
	current := instance.runtime.Current()
	if err := current.CheckReadSafe(filepath.Join(extra, "file.txt")); err != nil {
		t.Fatalf("explicit extra root was not activated: %v", err)
	}
	if err := current.CheckReadSafe(filepath.Join(outside, "file.txt")); err == nil {
		t.Fatal("extra roots disabled workspace restriction")
	}
	if err := instance.Rebuild("code", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := instance.runtime.Current().CheckReadSafe(filepath.Join(extra, "file.txt")); err != nil {
		t.Fatal("mode replacement dropped explicit directory grants", err)
	}
	instance.Close()
	restored, err := factory.RestoreAgentWithOptions(t.Context(), "directories", cwd, "", "code", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.(*covoAgentInstance).Close()
	if err := restored.(*covoAgentInstance).runtime.Current().CheckReadSafe(filepath.Join(extra, "file.txt")); err == nil {
		t.Fatal("reconnect without directories silently inherited grants")
	}
}

func TestACPDirectoryValidationUsesExistingLimits(t *testing.T) {
	cwd, extra := t.TempDir(), t.TempDir()
	for _, roots := range [][]string{{"relative"}, {string(filepath.Separator)}, {cwd}, {extra, extra}, {filepath.Join(extra, "missing")}} {
		if _, err := resolveACPDirectories(cwd, roots); err == nil {
			t.Fatalf("invalid additional directories accepted: %v", roots)
		}
	}
	var roots []string
	for range workspace.MaxExtraRoots {
		roots = append(roots, t.TempDir())
	}
	if _, err := resolveACPDirectories(cwd, roots); err != nil {
		t.Fatal("exact additional-directory limit rejected", err)
	}
	roots = append(roots, t.TempDir())
	if _, err := resolveACPDirectories(cwd, roots); err == nil {
		t.Fatal("additional-directory limit exceeded")
	}
}

func TestACPEffortReplacementPreservesHistoryAndPermissions(t *testing.T) {
	factory := parityACPFactory(t)
	agent, err := factory.CreateAgent(t.Context(), "effort", t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	instance := agent.(*covoAgentInstance)
	defer instance.Close()
	if !reflect.DeepEqual(instance.AvailableEfforts(), []string{"default", "low", "high"}) {
		t.Fatal(instance.AvailableEfforts())
	}
	instance.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "preserve this task"})
	instance.SetPermissionRequesterContext(func(context.Context, string, string, any) bool { return false })
	if err := instance.SetEffortContext(t.Context(), "high"); err != nil {
		t.Fatal(err)
	}
	if instance.Effort() != "high" || instance.runtime.Current().Config().Thinking.Effort != agentcore.ThinkingEffortHigh ||
		instance.Core().State().Messages()[0].Content != "preserve this task" {
		t.Fatal("effort did not reach replacement or history was lost")
	}
	called := false
	instance.Core().RegisterTools(&agentcore.Tool{Name: "bash", Parameters: map[string]any{"type": "object"},
		Func: func(context.Context, json.RawMessage) (any, error) { called = true; return "unexpected", nil }})
	if _, err := instance.Core().InvokeTool(t.Context(), "bash", json.RawMessage(`{"command":"echo fixture"}`)); err == nil || called {
		t.Fatal("effort replacement bypassed permission requester")
	}
	for _, value := range []string{"invalid", "medium"} {
		if err := instance.SetEffortContext(t.Context(), value); err == nil || instance.Effort() != "high" {
			t.Fatal("unsupported effort accepted or changed selection")
		}
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := instance.SetEffortContext(cancelled, "low"); !errors.Is(err, context.Canceled) || instance.Effort() != "high" {
		t.Fatal("cancelled effort replacement changed selection", err)
	}
	if err := instance.Rebuild("code", "fixture"); err != nil || instance.Effort() != "high" {
		t.Fatal("mode replacement lost effort", err)
	}
	if err := instance.SetEffortContext(t.Context(), "default"); err != nil || instance.runtime.Current().Config().Thinking.Effort != "" {
		t.Fatal("default effort failed to reset provider override", err)
	}
}

func TestACPForkPersistsIndependentHistoryWithoutHostGrants(t *testing.T) {
	factory := parityACPFactory(t)
	cwd, extra := t.TempDir(), t.TempDir()
	parentOptions, err := json.Marshal(map[string]any{"additionalDirectories": []string{extra}})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := factory.CreateAgentWithOptions(t.Context(), "parent", cwd, "", "", parentOptions)
	if err != nil {
		t.Fatal(err)
	}
	parent := agent.(*covoAgentInstance)
	defer parent.Close()
	parent.SetPermissionRequesterContext(func(context.Context, string, string, any) bool { return true })
	parent.Core().State().ReplaceMessages([]agentcore.Message{
		{Role: agentcore.RoleUser, Content: "human task", Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindImage, URL: "data:image/png;base64,aW1hZ2U="}}},
		{Role: agentcore.RoleUser, Name: "covo_project_context", Content: "private host data"},
		{Role: agentcore.RoleAssistant, Content: "answer"},
	})
	forked, err := factory.ForkAgentWithOptions(t.Context(), "fork", cwd, parent.Model(), parent.Mode(), json.RawMessage(`{"effort":"high"}`), parent.Core().State().Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	child := forked.(*covoAgentInstance)
	defer child.Close()
	messages := child.Core().State().Messages()
	if len(messages) != 2 || messages[0].Content != "human task" || child.Effort() != "high" || child.permission != nil {
		t.Fatal("fork lost history/effort or inherited host permission grants")
	}
	if err := child.runtime.Current().CheckReadSafe(filepath.Join(extra, "secret")); err == nil {
		t.Fatal("fork inherited source directory grants")
	}
	parent.Core().State().ReplaceMessages([]agentcore.Message{{Role: agentcore.RoleUser, Content: "changed parent"}})
	if child.Core().State().Messages()[0].Content != "human task" {
		t.Fatal("fork shares parent history")
	}
	childModel, childMode := child.Model(), child.Mode()
	child.Close()
	restored, err := factory.RestoreAgentWithOptions(t.Context(), "fork", cwd, childModel, childMode, json.RawMessage(`{"effort":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	restoredChild := restored.(*covoAgentInstance)
	if len(restoredChild.Core().State().Messages()) != 2 || !slices.Contains(restoredChild.AvailableEfforts(), restoredChild.Effort()) {
		t.Fatal("fork did not persist rich history/effort")
	}
	restoredChild.Close()
	store := newFileSessionStore(factory.homeDir)
	if err := store.SaveSessionMeta(acplib.SessionMeta{SessionID: "fork", CWD: cwd, Model: parent.Model(), Mode: parent.Mode()}); err != nil {
		t.Fatal(err)
	}
	if err := factory.DeleteAgentSession(t.Context(), "fork"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSessionMeta("fork"); err != nil {
		t.Fatal(err)
	}
	if _, err := factory.RestoreAgentWithOptions(t.Context(), "fork", cwd, "", "", nil); err == nil {
		t.Fatal("deleted history could still be restored")
	} else {
		var missing *missingACPHistory
		if !errors.As(err, &missing) {
			t.Fatal("history deletion returned an unrelated error", err)
		}
	}
	if _, err := store.LoadSessionMeta("fork"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted metadata was retained", err)
	}
}
