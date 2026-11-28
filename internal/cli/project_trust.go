package cli

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

const (
	ProjectTrustTrusted   = "trusted"
	ProjectTrustUntrusted = "untrusted"
)

type projectTrustFile struct {
	Projects map[string]string `json:"projects"`
}

func projectTrustPath() (string, error) {
	homeDir, err := EnsureHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, "project-trust.json"), nil
}

func canonicalProjectPath(workDir string) (string, error) {
	if strings.TrimSpace(workDir) == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve project directory: %w", err)
		}
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("resolve project directory %q: %w", workDir, err)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	return abs, nil
}

func loadProjectTrustMap() (map[string]string, error) {
	path, err := projectTrustPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read project trust %q: %w", path, err)
	}
	var tf projectTrustFile
	if err := json.Unmarshal(data, &tf); err != nil {
		return nil, fmt.Errorf("parse project trust %q: %w", path, err)
	}
	if tf.Projects == nil {
		tf.Projects = map[string]string{}
	}
	return tf.Projects, nil
}

func saveProjectTrustMap(projects map[string]string) error {
	path, err := projectTrustPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(projectTrustFile{Projects: projects}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "project-trust-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// ProjectTrustStatus returns "trusted", "untrusted", or "" (unknown) for workDir.
func ProjectTrustStatus(workDir string) (string, error) {
	canon, err := canonicalProjectPath(workDir)
	if err != nil {
		return "", err
	}
	projects, err := loadProjectTrustMap()
	if err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(projects[canon])), nil
}

// SetProjectTrust persists "trusted" or "untrusted" for workDir (empty clears it).
func SetProjectTrust(workDir, status string) error {
	canon, err := canonicalProjectPath(workDir)
	if err != nil {
		return err
	}
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "" && status != ProjectTrustTrusted && status != ProjectTrustUntrusted {
		return fmt.Errorf("invalid project trust status %q", status)
	}
	projects, err := loadProjectTrustMap()
	if err != nil {
		return err
	}
	if status == "" {
		delete(projects, canon)
	} else {
		projects[canon] = status
	}
	return saveProjectTrustMap(projects)
}

// LoadNonInteractiveConfig loads configuration for non-interactive runs
// (`exec`, `-p/--print`, `review`). Untrusted repositories default to the
// data-only hosted policy so project MCP servers, custom providers, hooks,
// and environment overrides stay disabled until explicitly trusted via
// `--trust` (or previously saved in project-trust.json). Explicitly untrusted
// projects refuse `--trust` until the untrusted entry is removed.
func LoadNonInteractiveConfig(workDir string, explicitTrust bool) (*Config, error) {
	canon, err := canonicalProjectPath(workDir)
	if err != nil {
		return nil, err
	}
	status, err := ProjectTrustStatus(canon)
	if err != nil {
		return nil, err
	}
	if status == ProjectTrustUntrusted {
		if explicitTrust {
			return nil, fmt.Errorf("project %q is explicitly marked untrusted; remove its untrusted entry from project-trust.json before passing --trust", canon)
		}
		return loadNonInteractiveHosted(canon)
	}
	if explicitTrust {
		if status != ProjectTrustTrusted {
			if err := SetProjectTrust(canon, ProjectTrustTrusted); err != nil {
				return nil, fmt.Errorf("save project trust for %q: %w", canon, err)
			}
		}
		return loadConfigLayers(canon, false)
	}
	if status == ProjectTrustTrusted {
		return loadConfigLayers(canon, false)
	}
	return loadNonInteractiveHosted(canon)
}

func loadNonInteractiveHosted(workDir string) (*Config, error) {
	cfg, err := LoadHostedConfig(workDir)
	if err != nil {
		return nil, err
	}
	if ignored := cfg.IgnoredProjectFields(); len(ignored) > 0 {
		fields := make([]string, 0, len(ignored))
		for _, item := range ignored {
			fields = append(fields, item.Field)
		}
		slog.Warn("non-interactive run disabled untrusted project configuration fields; re-run with --trust to enable them",
			"project", workDir, "fields", strings.Join(fields, ","))
	}
	return cfg, nil
}
