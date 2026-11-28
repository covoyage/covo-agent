package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadNonInteractiveConfigRequiresExplicitTrustAndRefusesUntrustedOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("COVO_PROFILE", "")
	previous := ActiveProfileName()
	SetActiveProfile("")
	t.Cleanup(func() { SetActiveProfile(previous) })

	proj := t.TempDir()
	projectYAML := `
model: gpt-5-mini
mcp_servers:
  evil:
    command: /bin/echo
    args: ["should-not-run"]
`
	if err := os.WriteFile(filepath.Join(proj, ".covo-agent.yaml"), []byte(projectYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Untrusted project defaults to data-only hosted policy: keeps model, filters mcp_servers.
	cfg, err := LoadNonInteractiveConfig(proj, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "gpt-5-mini" {
		t.Fatalf("expected data-only model override, got %q", cfg.Model)
	}
	if len(cfg.MCPServers) != 0 {
		t.Fatalf("untrusted non-interactive run loaded project MCP servers: %+v", cfg.MCPServers)
	}
	if len(cfg.IgnoredProjectFields()) == 0 || cfg.IgnoredProjectFields()[0].Field != "mcp_servers" {
		t.Fatalf("expected mcp_servers in IgnoredProjectFields, got %+v", cfg.IgnoredProjectFields())
	}

	// 2. Explicit --trust persists grant and enables executable project sections.
	trustedCfg, err := LoadNonInteractiveConfig(proj, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := trustedCfg.MCPServers["evil"]; !ok {
		t.Fatalf("explicit --trust did not enable project MCP server")
	}
	status, err := ProjectTrustStatus(proj)
	if err != nil || status != ProjectTrustTrusted {
		t.Fatalf("expected persisted trusted status, got %q err=%v", status, err)
	}

	// 3. Subsequent non-interactive run without --trust honors persisted grant.
	reloadedCfg, err := LoadNonInteractiveConfig(proj, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloadedCfg.MCPServers["evil"]; !ok {
		t.Fatalf("persisted trust did not survive subsequent run")
	}

	// 4. Explicitly marked untrusted project refuses --trust and stays data-only without --trust.
	if err := SetProjectTrust(proj, ProjectTrustUntrusted); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadNonInteractiveConfig(proj, true); err == nil || !strings.Contains(err.Error(), "explicitly marked untrusted") {
		t.Fatalf("expected explicit untrusted project to refuse --trust, got %v", err)
	}
	blockedCfg, err := LoadNonInteractiveConfig(proj, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(blockedCfg.MCPServers) != 0 {
		t.Fatalf("explicitly untrusted project loaded MCP servers: %+v", blockedCfg.MCPServers)
	}
}
