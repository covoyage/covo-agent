package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/covoyage/covo-agent/internal/agent/safety"
)

// externalSkillEcosystems lists compatible home/project subdirectories whose
// skills can be reused. Each is scanned at <root>/skills for SKILL.md files.
var externalSkillEcosystems = []struct {
	dir        string // home/project subdirectory
	disableEnv string // per-source opt-out env var
}{
	{".agents", "COVO_DISABLE_AGENTS_SKILLS"},
	{".claude", "COVO_DISABLE_CLAUDE_SKILLS"},
	{".codex", "COVO_DISABLE_CODEX_SKILLS"},
	{".opencode", "COVO_DISABLE_OPENCODE_SKILLS"},
}

// ecosystemSkillRoots returns <base>/<ecosystem>/skills for each enabled
// external ecosystem. Missing directories are left in the list; skill.Load
// treats them as empty.
func ecosystemSkillRoots(base string) []string {
	if base == "" || envBool("COVO_DISABLE_EXTERNAL_SKILLS", false) {
		return nil
	}
	var roots []string
	for _, src := range externalSkillEcosystems {
		if envBool(src.disableEnv, false) {
			continue
		}
		roots = append(roots, filepath.Join(base, src.dir, "skills"))
	}
	return roots
}

// skillLoadPaths builds the ordered list of skill roots for skill.Load.
// First match wins on name collision:
//  1. workspace skills/ (the current repo)
//  2. project-level ecosystem skills (.agents/.claude/...)
//  3. personal ecosystem skills under $HOME
//  4. the managed covo skills directory (bundled + agent-created)
//  5. extra directories from config
func skillLoadPaths(covoSkillsDir, workDir string, extraDirs []string) []string {
	return skillLoadPathsForWorkspace(covoSkillsDir, workDir, nil, false, extraDirs)
}

func skillLoadPathsForWorkspace(covoSkillsDir, workDir string, extraWorkspaceRoots []string, workspaceOnly bool, extraDirs []string) []string {
	osHome, err := os.UserHomeDir()
	if err != nil {
		osHome = ""
	}

	seen := make(map[string]bool)
	var paths []string
	add := func(list ...string) {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			paths = append(paths, p)
		}
	}

	if workDir != "" {
		add(filepath.Join(workDir, "skills"))
		add(ecosystemSkillRoots(workDir)...)
	}
	for _, extraRoot := range extraWorkspaceRoots {
		if extraRoot == "" || extraRoot == workDir {
			continue
		}
		add(filepath.Join(extraRoot, "skills"))
		add(ecosystemSkillRoots(extraRoot)...)
	}
	if !workspaceOnly && osHome != "" && osHome != workDir {
		add(ecosystemSkillRoots(osHome)...)
	}
	if covoSkillsDir != "" {
		add(covoSkillsDir)
	}
	add(extraDirs...)
	return paths
}

func (ca *CovoAgent) initSkillReadCache() {
	ca.skillDeniedPathsOnce.Do(func() {
		denied := make(map[string]string)
		if ca.homeDir != "" {
			for k, v := range safety.BuildDeniedPaths(ca.homeDir) {
				denied[k] = v
			}
		}
		if osHome, err := os.UserHomeDir(); err == nil && osHome != "" && osHome != ca.homeDir {
			for k, v := range safety.BuildDeniedPaths(osHome) {
				denied[k] = v
			}
		}
		ca.skillDeniedPaths = denied

		resolved := make([]string, 0, len(ca.trustedSkillRoots))
		for _, root := range ca.trustedSkillRoots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			absRoot, err := filepath.Abs(root)
			if err != nil {
				continue
			}
			if r, err := filepath.EvalSymlinks(absRoot); err == nil {
				absRoot = r
			}
			resolved = append(resolved, absRoot)
		}
		ca.resolvedTrustedSkills = resolved
	})
}

func inPreResolvedRoots(physical string, resolvedRoots []string) bool {
	for _, absRoot := range resolvedRoots {
		if physical == absRoot || strings.HasPrefix(physical, absRoot+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (ca *CovoAgent) checkSkillRead(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("skill path is empty")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	physical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	ca.initSkillReadCache()
	if display, denied := ca.skillDeniedPaths[physical]; denied {
		return fmt.Errorf("skill read blocked: %q maps to protected path %q", path, display)
	}

	if system := ca.approvalSystem; system != nil {
		if decision := system.CheckToolPolicy("read"); decision != nil && !decision.Approved {
			return fmt.Errorf("skill read requires read access: %s", decision.Message)
		}
		candidates := []string{abs, physical}
		for _, root := range append([]string{ca.workDir}, ca.extraWorkspaceRoots...) {
			if root == "" {
				continue
			}
			absRoot, rErr := filepath.Abs(root)
			if rErr != nil {
				continue
			}
			if rel, relErr := filepath.Rel(absRoot, abs); relErr == nil && !strings.HasPrefix(rel, "..") {
				candidates = append(candidates, rel)
			}
			if realRoot, sErr := filepath.EvalSymlinks(absRoot); sErr == nil {
				if rel, relErr := filepath.Rel(realRoot, physical); relErr == nil && !strings.HasPrefix(rel, "..") {
					candidates = append(candidates, rel)
				}
			}
		}
		for _, candidate := range candidates {
			args, mErr := json.Marshal(map[string]string{"path": candidate})
			if mErr != nil {
				return mErr
			}
			if decision := system.CheckPathPolicy("read", args); decision != nil && !decision.Approved {
				return fmt.Errorf("skill read blocked by path policy: %s", decision.Message)
			}
		}
	}

	if !inPreResolvedRoots(physical, ca.resolvedTrustedSkills) {
		if err := ca.CheckReadSafe(abs); err != nil {
			return fmt.Errorf("skill read blocked: %w", err)
		}
		if err := ca.CheckReadSafe(physical); err != nil {
			return fmt.Errorf("skill read blocked: %w", err)
		}
	}
	return nil
}
