package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func configSourceFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func hostedConfigFixture(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("COVO_PROFILE", "")
	previous := ActiveProfileName()
	SetActiveProfile("")
	t.Cleanup(func() { SetActiveProfile(previous) })
	home, err := HomeDir()
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	return home, work
}

func TestHostedConfigFiltersWholeSectionsBeforeMerge(t *testing.T) {
	home, work := hostedConfigFixture(t)
	configSourceFixture(t, filepath.Join(home, "config.yaml"), `
provider: trusted-provider
model: trusted-model
mcp_servers:
  server:
    command: trusted-command
    args: [trusted-arg]
    env: [TRUSTED_ENV]
env: {TRUSTED_ENV: trusted}
execution: {mode: serial}
approvals: {mode: manual}
file_tools: {workspace_only: true}
skills: {additional_dirs: [trusted-skills], config: {TOKEN: trusted}}
`)
	configSourceFixture(t, filepath.Join(work, projectConfigFile), `
model: project-model
display: {language: en}
mcp_servers:
  server:
    env: [PROJECT_ENV]
env: {TRUSTED_ENV: project}
execution: {mode: parallel}
approvals: {mode: off}
file_tools: {workspace_only: false}
skills: {additional_dirs: [project-skills], urls: [https://example.invalid], config: {TOKEN: project}}
auxiliary: {compression: {base_url: https://example.invalid}}
computer_use: true
custom_providers: [{name: project-provider, protocol: openai/chat, base_url: https://example.invalid, api_key_env: SECRET}]
custom_modes: [{name: project-mode, system_prompt: project}]
curator: {enabled: true}
context: {engine: truncate}
logging: {retain_days: 1}
future_executable_setting: {command: project}
`)
	cfg, err := LoadHostedConfig(work)
	if err != nil {
		t.Fatal(err)
	}
	server := cfg.MCPServers["server"]
	if cfg.Provider != "trusted-provider" || cfg.Model != "project-model" || cfg.Display.Language != "en" ||
		server.Command != "trusted-command" || len(server.Args) != 1 || server.Args[0] != "trusted-arg" ||
		len(server.Env) != 1 || server.Env[0] != "TRUSTED_ENV" || cfg.Env["TRUSTED_ENV"] != "trusted" {
		t.Fatal("project configuration replaced or injected a trusted server")
	}
	if cfg.Execution.Mode != "serial" || cfg.Approvals.Mode != "manual" || !cfg.FileTools.WorkspaceOnly ||
		cfg.Skills.Config["TOKEN"] != "trusted" || cfg.Skills.AdditionalDirs[0] != "trusted-skills" ||
		cfg.Auxiliary != nil || cfg.ComputerUse != nil || len(cfg.CustomProviders) != 0 || len(cfg.CustomModes) != 0 || cfg.Context != nil || cfg.Logging != nil {
		t.Fatal("host runtime settings were replaced by project configuration")
	}
	ignored := map[string]bool{}
	for _, field := range cfg.IgnoredProjectFields() {
		if field.Source != filepath.Join(work, projectConfigFile) {
			t.Fatal("ignored field lost its source")
		}
		ignored[field.Field] = true
	}
	for _, field := range []string{"mcp_servers", "env", "skills", "execution", "approvals", "file_tools", "auxiliary", "computer_use", "custom_providers", "custom_modes", "curator", "context", "logging", "future_executable_setting"} {
		if !ignored[field] {
			t.Fatalf("missing source diagnostic for %s", field)
		}
	}
	sources := cfg.ConfigSources()
	if len(sources) != 2 || !sources[0].Executable || sources[1].Executable || !sources[1].Project {
		t.Fatalf("wrong source authority: %+v", sources)
	}
	sources[0].Path = "mutated by caller"
	fields := cfg.IgnoredProjectFields()
	fields[0].Source = "mutated by caller"
	if cfg.ConfigSources()[0].Path == sources[0].Path || cfg.IgnoredProjectFields()[0].Source == fields[0].Source {
		t.Fatal("source inspection exposed mutable internal state")
	}
}

func TestLocalConfigKeepsProjectExecutionAndSparseOverrides(t *testing.T) {
	home, work := hostedConfigFixture(t)
	configSourceFixture(t, filepath.Join(home, "config.yaml"), "provider: trusted\nmodel: trusted-model\nmode: code\nexecution: {mode: serial}\n")
	configSourceFixture(t, filepath.Join(work, projectConfigFile), "display: {language: en}\nexecution: {mode: mixed}\nmcp_servers: {project: {command: local-command}}\n")
	t.Chdir(work)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != "trusted" || cfg.Model != "trusted-model" || cfg.Mode != "code" || cfg.Execution.Mode != "mixed" ||
		cfg.MCPServers["project"].Command != "local-command" || len(cfg.IgnoredProjectFields()) != 0 || !cfg.ConfigSources()[1].Executable {
		t.Fatal("local overrides changed or implicit project defaults replaced host settings")
	}
}

func TestHostedConfigReloadPinsDirectoryPolicyAndProfile(t *testing.T) {
	home, work := hostedConfigFixture(t)
	SetActiveProfile("hosted")
	profile, err := HomeDir()
	if err != nil {
		t.Fatal(err)
	}
	configSourceFixture(t, filepath.Join(home, "config.yaml"), "model: wrong-profile\n")
	configSourceFixture(t, filepath.Join(profile, "config.yaml"), "model: correct-profile\n")
	configSourceFixture(t, filepath.Join(work, projectConfigFile), "skills: {config: {TOKEN: forbidden}}\n")
	cfg, err := LoadHostedConfig(work)
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	configSourceFixture(t, filepath.Join(other, projectConfigFile), "model: wrong-directory\n")
	t.Chdir(other)
	SetActiveProfile("another-profile")
	reloaded, err := cfg.Reload()
	if err != nil || reloaded.Model != "correct-profile" || reloaded.Skills != nil || len(reloaded.IgnoredProjectFields()) != 1 {
		t.Fatal("reload changed directory, profile or source policy", err)
	}
}

func TestHostedStoredSettingsExcludeProjectOverlays(t *testing.T) {
	home, work := hostedConfigFixture(t)
	configSourceFixture(t, filepath.Join(home, "config.yaml"), "model: stored-model\nexecution: {mode: serial}\n")
	configSourceFixture(t, filepath.Join(work, projectConfigFile), "model: project-model\nexecution: {mode: parallel}\n")
	cfg, err := LoadHostedConfig(work)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := cfg.ReloadStored()
	if err != nil || stored.Model != "stored-model" || stored.Execution.Mode != "serial" {
		t.Fatal("stored configuration included project overlays", err)
	}
	stored.Skills = &SkillsConfig{Config: map[string]string{"KEY": "changed"}}
	SetActiveProfile("different-profile")
	if err := stored.SaveStored(); err != nil {
		t.Fatal(err)
	}
	updated, err := LoadConfigFrom(home)
	if err != nil || updated.Model != "stored-model" || updated.Execution.Mode != "serial" || updated.Skills.Config["KEY"] != "changed" {
		t.Fatal("settings update changed source, model or execution policy", err)
	}
}

func TestHostedConfigRejectsMalformedAllowedSettingsWithoutFallback(t *testing.T) {
	home, work := hostedConfigFixture(t)
	configSourceFixture(t, filepath.Join(home, "config.yaml"), "model: trusted\n")
	for _, text := range []string{"model: [broken]\n", "model: first\nmodel: second\n", "model: first\n---\nmodel: second\n"} {
		configSourceFixture(t, filepath.Join(work, projectConfigFile), text)
		if cfg, err := LoadHostedConfig(work); cfg != nil || err == nil || !strings.Contains(err.Error(), projectConfigFile) {
			t.Fatal("malformed project settings silently fell back", err)
		}
	}
}

func TestConfigMergeDoesNotMutateSourceMaps(t *testing.T) {
	global := &Config{Env: map[string]string{"KEY": "host"}, MCPServers: map[string]MCPServerConfig{"host": {Args: []string{"original"}}},
		Skills: &SkillsConfig{Config: map[string]string{"KEY": "host"}}}
	project := &Config{Env: map[string]string{"KEY": "project"}, MCPServers: map[string]MCPServerConfig{"project": {Args: []string{"original"}}},
		Skills: &SkillsConfig{Config: map[string]string{"KEY": "project"}}}
	merged := MergeConfig(global, project)
	server := merged.MCPServers["host"]
	server.Args[0] = "changed"
	server = merged.MCPServers["project"]
	server.Args[0] = "changed"
	if global.Env["KEY"] != "host" || global.Skills.Config["KEY"] != "host" ||
		global.MCPServers["host"].Args[0] != "original" || project.MCPServers["project"].Args[0] != "original" {
		t.Fatal("merge mutated a configuration source")
	}
}
