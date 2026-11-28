package acp

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/cli"
)

func TestPlannedPermissionSurvivesRuntimeReplacementAndLegacyReset(t *testing.T) {
	work := t.TempDir()
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{Mode: agent.ModeGeneral, Provider: &transitionACPProvider{}, ProviderName: "mock", Model: "old",
		HomeDir: t.TempDir(), WorkingDir: work, ToolProfile: "full", ToolsetOverride: []string{"full"}, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	instance := newCovoAgentInstance(ca, &cli.Config{})
	defer instance.Close()
	calls := 0
	instance.SetPlannedPermissionRequesterContext(func(_ context.Context, id, name string, _ any, previews json.RawMessage) bool {
		calls++
		if id == "" || name != "write_file" || len(previews) == 0 {
			t.Fatal("replacement lost correlation or planned diffs")
		}
		return false
	})
	if err := instance.Rebuild("general", "new"); err != nil {
		t.Fatal(err)
	}
	_, err = instance.Core().InvokeTool(t.Context(), "write_file", json.RawMessage(`{"path":"file","content":"new"}`))
	if err == nil || calls != 1 {
		t.Fatalf("planned permission lost after rebuild: calls %d error %v", calls, err)
	}
	if _, err := os.Stat(filepath.Join(work, "file")); !os.IsNotExist(err) {
		t.Fatal("denied replacement tool wrote")
	}
	instance.SetPermissionRequesterContext(func(context.Context, string, string, any) bool { return true })
	if _, err := instance.Core().InvokeTool(t.Context(), "write_file", json.RawMessage(`{"path":"file","content":"new"}`)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("legacy setter retained rich approval")
	}
}
