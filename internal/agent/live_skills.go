package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/covoyage/covonaut/skill"
)

type skillRootStat struct {
	modUnixNano int64
	size        int64
}

type liveSkillCache struct {
	mu          sync.Mutex
	paths       []string
	disabled    []string
	goos        string
	checkRead   func(string) error
	lastStat    map[string]skillRootStat
	rawSkills   []skill.Skill
	rawDiags    []skill.Diagnostic
	filtered    []skill.Skill
	initialized bool
}

func newLiveSkillCache(paths, disabled []string, goos string, checkRead func(string) error) *liveSkillCache {
	return &liveSkillCache{
		paths:     append([]string(nil), paths...),
		disabled:  append([]string(nil), disabled...),
		goos:      goos,
		checkRead: checkRead,
	}
}

func snapshotSkillFileStats(roots []string) map[string]skillRootStat {
	stats := make(map[string]skillRootStat)
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			stats[root] = skillRootStat{modUnixNano: info.ModTime().UnixNano(), size: info.Size()}
			continue
		}
		var walk func(dir string, depth int)
		walk = func(dir string, depth int) {
			if depth > 3 {
				return
			}
			skillFile := filepath.Join(dir, "SKILL.md")
			if fi, err := os.Stat(skillFile); err == nil && !fi.IsDir() {
				stats[skillFile] = skillRootStat{modUnixNano: fi.ModTime().UnixNano(), size: fi.Size()}
				return
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range entries {
				name := e.Name()
				if !e.IsDir() || strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "__pycache__" {
					continue
				}
				walk(filepath.Join(dir, name), depth+1)
			}
		}
		walk(root, 0)
	}
	return stats
}

func skillStatsEqual(a, b map[string]skillRootStat) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// Refresh rescans skill roots using a stat-keyed cache, reloading SKILL.md
// files only when files were added, removed, or modified.
func (c *liveSkillCache) Refresh() (raw []skill.Skill, filtered []skill.Skill, diags []skill.Diagnostic) {
	currentStats := snapshotSkillFileStats(c.paths)

	c.mu.Lock()
	if c.initialized && skillStatsEqual(c.lastStat, currentStats) {
		raw = append([]skill.Skill(nil), c.rawSkills...)
		filtered = append([]skill.Skill(nil), c.filtered...)
		diags = append([]skill.Diagnostic(nil), c.rawDiags...)
		c.mu.Unlock()
		return raw, filtered, diags
	}
	c.mu.Unlock()

	loaded, loadedDiags, _ := skill.Load(c.paths...)
	kept := filterLoadedSkillsWithPolicy(loaded, c.disabled, c.goos, c.checkRead)
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Name < kept[j].Name })

	c.mu.Lock()
	c.lastStat = currentStats
	c.rawSkills = append([]skill.Skill(nil), loaded...)
	c.rawDiags = append([]skill.Diagnostic(nil), loadedDiags...)
	c.filtered = append([]skill.Skill(nil), kept...)
	c.initialized = true
	c.mu.Unlock()

	return loaded, kept, loadedDiags
}
