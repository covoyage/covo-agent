package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/evolution"
	"github.com/covoyage/covonaut/skill"
)

func TestEcosystemSkillRoots(t *testing.T) {
	base := filepath.FromSlash("/proj")

	t.Run("default includes all ecosystems", func(t *testing.T) {
		roots := ecosystemSkillRoots(base)
		want := []string{
			filepath.Join(base, ".agents", "skills"),
			filepath.Join(base, ".claude", "skills"),
			filepath.Join(base, ".codex", "skills"),
			filepath.Join(base, ".opencode", "skills"),
		}
		if len(roots) != len(want) {
			t.Fatalf("got %d roots, want %d: %v", len(roots), len(want), roots)
		}
		for i := range want {
			if roots[i] != want[i] {
				t.Errorf("root[%d] = %q, want %q", i, roots[i], want[i])
			}
		}
	})

	t.Run("master disable returns nil", func(t *testing.T) {
		t.Setenv("COVO_DISABLE_EXTERNAL_SKILLS", "true")
		if roots := ecosystemSkillRoots(base); roots != nil {
			t.Errorf("expected nil when disabled, got %v", roots)
		}
	})

	t.Run("per-source disable skips that ecosystem", func(t *testing.T) {
		t.Setenv("COVO_DISABLE_CLAUDE_SKILLS", "true")
		t.Setenv("COVO_DISABLE_OPENCODE_SKILLS", "1")
		roots := ecosystemSkillRoots(base)
		for _, r := range roots {
			eco := filepath.Base(filepath.Dir(r))
			if eco == ".claude" || eco == ".opencode" {
				t.Errorf("disabled ecosystem leaked into roots: %q", r)
			}
		}
		if len(roots) != 2 {
			t.Errorf("expected 2 roots after disabling claude+opencode, got %d: %v", len(roots), roots)
		}
	})

	t.Run("empty base returns nil", func(t *testing.T) {
		if roots := ecosystemSkillRoots(""); roots != nil {
			t.Errorf("expected nil for empty base, got %v", roots)
		}
	})
}

func TestSkillLoadPathsOrder(t *testing.T) {
	t.Setenv("COVO_DISABLE_EXTERNAL_SKILLS", "true")
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := filepath.FromSlash("/proj")
	covo := filepath.FromSlash("/home/u/.covo-agent/skills")
	extra := filepath.FromSlash("/extra/skills")
	paths := skillLoadPaths(covo, work, []string{extra})
	want := []string{
		filepath.Join(work, "skills"),
		covo,
		extra,
	}
	if len(paths) != len(want) {
		t.Fatalf("got %d paths, want %d: %v", len(paths), len(want), paths)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Errorf("path[%d] = %q, want %q", i, paths[i], want[i])
		}
	}
}

func TestSkillLoadPathsWorkspaceBeatsManaged(t *testing.T) {
	t.Setenv("COVO_DISABLE_EXTERNAL_SKILLS", "true")
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := filepath.FromSlash("/repo")
	covo := filepath.FromSlash("/managed/skills")
	paths := skillLoadPaths(covo, work, nil)
	if len(paths) < 2 {
		t.Fatalf("expected workspace then managed, got %v", paths)
	}
	if paths[0] != filepath.Join(work, "skills") {
		t.Errorf("workspace skills should win collisions, got first=%q", paths[0])
	}
	if paths[len(paths)-1] != covo {
		t.Errorf("managed dir should be last among built-in roots, got %v", paths)
	}
}

func TestWorkspaceSkillPermissionsAndSymlinkContainment(t *testing.T) {
	osHome := t.TempDir()
	t.Setenv("HOME", osHome)
	covoHome := t.TempDir()
	workDir := t.TempDir()
	extraRoot := t.TempDir()
	outsideDir := t.TempDir()

	// Workspace-only excludes personal $HOME ecosystems while keeping extraWorkspaceRoots and managed skills.
	paths := skillLoadPathsForWorkspace(filepath.Join(covoHome, "skills"), workDir, []string{extraRoot}, true, nil)
	hasExtra := false
	for _, p := range paths {
		if strings.HasPrefix(p, osHome+string(filepath.Separator)) {
			t.Fatalf("workspace-only skill paths leaked personal HOME root: %q", p)
		}
		if p == filepath.Join(extraRoot, "skills") {
			hasExtra = true
		}
	}
	if !hasExtra {
		t.Fatalf("expected extraWorkspaceRoots skills dir in %v", paths)
	}

	// Write allowed, policy-denied, and symlink-escaping skills in workspace.
	writeSkill := func(file, name string) {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\nname: " + name + "\ndescription: desc\n---\nbody for " + name + "\n"
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	allowedSkill := filepath.Join(workDir, "skills", "allowed", "SKILL.md")
	deniedSkill := filepath.Join(workDir, "skills", "restricted", "SKILL.md")
	outsideFile := filepath.Join(outsideDir, "secret.md")
	writeSkill(allowedSkill, "allowed")
	writeSkill(deniedSkill, "restricted")
	writeSkill(outsideFile, "escaped")

	escapedDir := filepath.Join(workDir, "skills", "escaped")
	if err := os.MkdirAll(escapedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(escapedDir, "SKILL.md")); err != nil {
		t.Skip(err)
	}

	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	policyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(policyDir, "policy.yaml"), []byte("paths:\n  deny:\n    - \"Read(skills/restricted/**)\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sys := approval.NewSystem(approval.Config{StorageDir: t.TempDir(), NonInteractive: true})
	if err := sys.LoadPolicyFromDirs(policyDir); err != nil {
		t.Fatal(err)
	}

	ca := &CovoAgent{
		homeDir:             covoHome,
		workDir:             workDir,
		extraWorkspaceRoots: []string{extraRoot},
		workspaceOnly:       true,
		trustedSkillRoots:   []string{filepath.Join(covoHome, "skills")},
		approvalSystem:      sys,
	}

	sm := evolution.NewSkillManager(filepath.Join(covoHome, "skills"), nil)
	sm.SetExtraRoots([]string{filepath.Join(workDir, "skills")})
	sm.SetReadCheck(ca.checkSkillRead)

	if content, err := sm.Read("allowed"); err != nil || !strings.Contains(content, "body for allowed") {
		t.Fatalf("allowed skill read failed: content=%q err=%v", content, err)
	}
	if _, err := sm.Read("restricted"); err == nil || !strings.Contains(err.Error(), "path policy") {
		t.Fatalf("expected path policy denial for restricted skill, got %v", err)
	}
	if _, err := sm.Read("escaped"); err == nil {
		t.Fatal("expected symlink-escaping skill read to fail")
	}

	listed, err := sm.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Name != "allowed" {
		t.Fatalf("expected List() to include only allowed skill, got %+v", listed)
	}

	loaded, _, err := skill.Load(filepath.Join(workDir, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	kept := filterLoadedSkillsWithPolicy(loaded, nil, runtime.GOOS, ca.checkSkillRead)
	if len(kept) != 1 || kept[0].Name != "allowed" {
		t.Fatalf("expected filterLoadedSkillsWithPolicy to keep only allowed skill, got %+v", kept)
	}
}
