package cli

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

type ConfigSource struct {
	Path       string
	Project    bool
	Executable bool
}

type IgnoredConfigField struct {
	Source string
	Field  string
}

func (cfg *Config) ConfigSources() []ConfigSource {
	return append([]ConfigSource(nil), cfg.sources...)
}

func (cfg *Config) IgnoredProjectFields() []IgnoredConfigField {
	return append([]IgnoredConfigField(nil), cfg.ignoredProjectFields...)
}

func (cfg *Config) Reload() (*Config, error) {
	if cfg != nil && cfg.hosted {
		stored, err := cfg.ReloadStored()
		if err != nil {
			return nil, err
		}
		return mergeProjectConfig(stored, cfg.projectDir, true)
	}
	return LoadConfig()
}

// ReloadStored excludes project overlays and retains the original profile.
func (cfg *Config) ReloadStored() (*Config, error) {
	if cfg == nil || cfg.savePath == "" {
		return loadGlobalConfig()
	}
	return loadConfigFile(cfg.savePath)
}

func (cfg *Config) SaveStored() error {
	if cfg == nil || cfg.savePath == "" {
		return fmt.Errorf("configuration has no stored source")
	}
	return saveConfigFile(cfg, cfg.savePath)
}

// Hosted project configuration is data-only. New top-level fields are denied
// until explicitly classified, rather than inheriting execution authority.
var hostedProjectFields = map[string]bool{
	"provider": true, "model": true, "mode": true,
	"scoped_models": true, "model_config": true, "display": true, "tools": true,
}

func LoadHostedConfig(workDir string) (*Config, error) {
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve hosted configuration directory: %w", err)
		}
	}
	return loadConfigLayers(workDir, true)
}

func loadConfigLayers(workDir string, hosted bool) (*Config, error) {
	cfg, err := loadGlobalConfig()
	if err != nil {
		return nil, err
	}
	return mergeProjectConfig(cfg, workDir, hosted)
}

func mergeProjectConfig(cfg *Config, workDir string, hosted bool) (*Config, error) {
	workDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("resolve configuration directory: %w", err)
	}
	cfg.hosted, cfg.projectDir = hosted, workDir
	path, err := FindProjectConfigPath(workDir)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read project config %q: %w", path, err)
	}
	document, err := configDocument(data)
	if err != nil {
		return nil, fmt.Errorf("parse project config %q: %w", path, err)
	}
	// Validate the raw document before filtering so duplicate keys cannot hide
	// a second executable section behind an allowed entry.
	var raw map[string]any
	if err := document.Decode(&raw); err != nil {
		return nil, friendlyYAMLError(err, string(data), path)
	}
	var ignored []IgnoredConfigField
	if hosted {
		root := document.Content[0]
		kept := make([]*yaml.Node, 0, len(root.Content))
		for i := 0; i < len(root.Content); i += 2 {
			key := root.Content[i].Value
			if hostedProjectFields[key] {
				kept = append(kept, root.Content[i], root.Content[i+1])
			} else {
				ignored = append(ignored, IgnoredConfigField{Source: path, Field: key})
				slog.Warn("hosted project configuration field ignored", "source", path, "field", key)
			}
		}
		root.Content = kept
	}
	filtered, err := yaml.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("encode project config %q: %w", path, err)
	}
	// Project files are sparse overrides, not a second set of defaults.
	project := &Config{}
	if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(filtered))), project); err != nil {
		return nil, friendlyYAMLError(err, string(data), path)
	}
	project.sources = []ConfigSource{{Path: path, Project: true, Executable: !hosted}}
	project.ignoredProjectFields = ignored
	return MergeConfig(cfg, project), nil
}

func cloneMCPServers(servers map[string]MCPServerConfig) map[string]MCPServerConfig {
	if servers == nil {
		return nil
	}
	copy := make(map[string]MCPServerConfig, len(servers))
	for name, server := range servers {
		server.Args = append([]string(nil), server.Args...)
		server.Env = append([]string(nil), server.Env...)
		server.AlwaysDirectTools = append([]string(nil), server.AlwaysDirectTools...)
		copy[name] = server
	}
	return copy
}
