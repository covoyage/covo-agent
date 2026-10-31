package acp

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covonaut/agentcore"
	"gopkg.in/yaml.v3"
)

func TestHostedMCPForbiddenSubprocess(t *testing.T) {
	if os.Getenv("COVO_TEST_HOSTED_MCP_CHILD") != "1" {
		return
	}
	if err := os.WriteFile(os.Getenv("COVO_TEST_HOSTED_MCP_MARKER"), []byte("executed"), 0600); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestACPProjectConfigCannotStartMCPOnCreateOrRestore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("COVO_PROFILE", "")
	previous := cli.ActiveProfileName()
	cli.SetActiveProfile("")
	t.Cleanup(func() { cli.SetActiveProfile(previous) })
	const provider = "hosted-config-fixture"
	cli.RegisterProvider(&cli.ProviderRegistration{Type: provider, Name: provider, DefaultModel: "mock",
		Factory: func() (agentcore.Provider, error) { return &transitionACPProvider{}, nil }})
	t.Cleanup(func() { cli.UnregisterProvider(provider) })
	t.Setenv("PROVIDER", provider)
	t.Setenv("MODEL", "mock")
	work := t.TempDir()
	t.Chdir(t.TempDir()) // ACP client cwd differs from the server process cwd.
	marker := filepath.Join(t.TempDir(), "project-process-started")
	t.Setenv("COVO_TEST_HOSTED_MCP_CHILD", "1")
	t.Setenv("COVO_TEST_HOSTED_MCP_MARKER", marker)
	data, err := yaml.Marshal(map[string]any{
		"mcp_servers": map[string]any{"project": map[string]any{
			"command": os.Args[0], "args": []string{"-test.run=^TestHostedMCPForbiddenSubprocess$"},
			"env": []string{"COVO_TEST_HOSTED_MCP_CHILD", "COVO_TEST_HOSTED_MCP_MARKER"}, "timeout": 1,
		}},
		"skills": map[string]any{"config": map[string]string{"TOKEN": "project-config-must-not-leak"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".covo-agent.yaml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	factory := newCovoAgentFactory(t.TempDir(), slog.New(slog.DiscardHandler))
	for attempt := 0; attempt < 2; attempt++ {
		instance, err := factory.CreateAgent(context.Background(), "hosted-source-session", work, "", "")
		if err != nil {
			t.Fatal(err)
		}
		owned := instance.(*covoAgentInstance)
		if len(owned.runtime.Current().BaseConfig().MCPServers) != 0 || owned.config.Skills != nil {
			owned.Close()
			t.Fatal("ACP creation/restoration received project execution configuration")
		}
		// Exercise the live settings callback, not just the initial snapshot.
		if values := owned.runtime.Current().BaseConfig().SkillConfigGet(); values != nil {
			owned.Close()
			t.Fatal("skill settings reload bypassed hosted configuration policy")
		}
		if attempt == 0 {
			owned.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "restore this hosted session"})
			if err := owned.Core().SaveState(context.Background(), "hosted-source-session"); err != nil {
				owned.Close()
				t.Fatal(err)
			}
		} else {
			restored := false
			for _, message := range owned.Core().State().Messages() {
				restored = restored || message.Content == "restore this hosted session"
			}
			if !restored {
				owned.Close()
				t.Fatal("test did not restore persisted ACP history")
			}
		}
		owned.Close()
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("project MCP process was started", err)
		}
	}
}
