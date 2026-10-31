package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

var hintFilenames = []string{
	"AGENTS.md", "agents.md",
	"CLAUDE.md", "claude.md",
	".cursorrules",
}

const maxHintBytes = 8000
const maxAncestorWalk = 5

var pathArgKeys = map[string]bool{
	"path":          true,
	"file_path":     true,
	"workdir":       true,
	"cwd":           true,
	"source":        true,
	"dest":          true,
	"workspace_dir": true,
}

var commandTools = map[string]bool{
	"terminal": true,
	"bash":     true,
	"process":  true,
}

type SubdirectoryHintTracker struct {
	mu         sync.Mutex
	workingDir string
	loadedDirs map[string]bool
	canRead    func(string) error
	reports    map[string]InstructionSourceInspect
}

func NewSubdirectoryHintTracker(workingDir string) *SubdirectoryHintTracker {
	abs, err := filepath.Abs(workingDir)
	if err != nil {
		slog.Warn("instruction workspace could not be resolved", "path", workingDir, "error", err)
		abs = filepath.Clean(workingDir)
	}
	if physical, err := filepath.EvalSymlinks(abs); err == nil {
		abs = physical
	}
	t := &SubdirectoryHintTracker{
		workingDir: abs,
		loadedDirs: make(map[string]bool),
		reports:    make(map[string]InstructionSourceInspect),
	}
	t.loadedDirs[abs] = true
	return t
}

func (t *SubdirectoryHintTracker) CheckToolCall(toolName string, toolArgs map[string]any) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	dirs := t.extractDirectories(toolName, toolArgs)
	var sources []instructionSource
	for _, d := range dirs {
		if source, ok := t.loadHintsForDirectory(d); ok {
			sources = append(sources, source)
		}
	}
	parts, reports := renderInstructionSources(sources, maxHintBytes, maxHintBytes, projectInstructionFrame, identityInstructionOuter)
	for _, report := range reports {
		t.reports[report.Name] = report
		if report.RenderedBytes == 0 {
			delete(t.loadedDirs, filepath.Dir(filepath.Join(t.workingDir, report.Name)))
		}
	}
	return strings.Join(parts, "\n\n")
}

func (t *SubdirectoryHintTracker) extractDirectories(toolName string, args map[string]any) []string {
	candidates := make(map[string]bool)

	for key, val := range args {
		if !pathArgKeys[key] && !strings.HasPrefix(key, "mutation_target_") {
			continue
		}
		strVal, ok := val.(string)
		if !ok || strings.TrimSpace(strVal) == "" {
			continue
		}
		t.addPathCandidate(strVal, candidates)
	}

	if commandTools[toolName] {
		cmd, ok := args["command"]
		if ok {
			cmdStr, ok := cmd.(string)
			if ok {
				t.extractPathsFromCommand(cmdStr, candidates)
			}
		}
	}

	result := make([]string, 0, len(candidates))
	for d := range candidates {
		result = append(result, d)
	}
	sort.Strings(result)
	return result
}

func (t *SubdirectoryHintTracker) addPathCandidate(rawPath string, candidates map[string]bool) {
	if strings.HasPrefix(rawPath, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			rawPath = filepath.Join(home, rawPath[1:])
		}
	}

	p := rawPath
	if !filepath.IsAbs(p) {
		p = filepath.Join(t.workingDir, p)
	}

	p, err := filepath.Abs(p)
	if err != nil {
		return
	}

	for {
		info, statErr := os.Stat(p)
		if statErr == nil {
			if !info.IsDir() {
				p = filepath.Dir(p)
			}
			break
		}
		parent := filepath.Dir(p)
		if parent == p {
			return
		}
		p = parent
	}
	p, err = filepath.EvalSymlinks(p)
	if err != nil {
		return
	}

	for i := 0; i < maxAncestorWalk; i++ {
		if p == t.workingDir {
			break
		}
		if t.isValidSubdir(p) {
			candidates[p] = true
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
}

func (t *SubdirectoryHintTracker) extractPathsFromCommand(cmd string, candidates map[string]bool) {
	tokens := strings.Fields(cmd)
	for _, token := range tokens {
		if strings.HasPrefix(token, "-") {
			continue
		}
		if !strings.Contains(token, "/") && !strings.Contains(token, ".") {
			continue
		}
		if strings.HasPrefix(token, "http://") || strings.HasPrefix(token, "https://") || strings.HasPrefix(token, "git@") {
			continue
		}
		t.addPathCandidate(token, candidates)
	}
}

func (t *SubdirectoryHintTracker) isValidSubdir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	rel, err := filepath.Rel(t.workingDir, path)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func (t *SubdirectoryHintTracker) loadHintsForDirectory(directory string) (instructionSource, bool) {
	if t.loadedDirs[directory] {
		return instructionSource{}, false
	}
	for _, filename := range hintFilenames {
		hintPath := filepath.Join(directory, filename)
		if _, err := os.Lstat(hintPath); os.IsNotExist(err) {
			continue
		}
		relPath, err := filepath.Rel(t.workingDir, hintPath)
		if err != nil {
			relPath = hintPath
		}
		physical, err := filepath.EvalSymlinks(hintPath)
		if err == nil {
			rel, relErr := filepath.Rel(t.workingDir, physical)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				err = fmt.Errorf("instruction source is outside the workspace")
			}
		}
		if err == nil && t.canRead != nil {
			err = t.canRead(hintPath)
		}
		if err != nil {
			report := InstructionSourceInspect{Source: "directory", Name: relPath, Status: "blocked", Reason: err.Error(), LimitBytes: maxHintBytes}
			t.reports[relPath] = report
			slog.Warn("directory instruction source skipped", "path", hintPath, "error", err)
			return instructionSource{}, false
		}
		source, exists := readInstructionSource("directory", relPath, hintPath)
		if !exists {
			continue
		}
		if source.info.Status == "empty" {
			continue
		}
		NewPromptBuilder(nil, t.workingDir).scanInstructionSource(&source)
		if source.info.Status != "" {
			source.info.LimitBytes = maxHintBytes
			t.reports[relPath] = source.info
			return instructionSource{}, false
		}
		t.loadedDirs[directory] = true
		return source, true
	}
	t.loadedDirs[directory] = true
	return instructionSource{}, false
}
