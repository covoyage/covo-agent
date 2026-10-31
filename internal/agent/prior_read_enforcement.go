package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/covoyage/covo-agent/internal/tools/fileops"
	"github.com/covoyage/covonaut/agentcore"
)

type ReadTracker struct {
	mu           sync.RWMutex
	read         map[string]fileObservation
	workDir      string
	backendMu    sync.RWMutex
	source       func() (any, bool)
	validatePath func(string) error
}

type fileObservation struct {
	version fileops.FileVersion
	source  any
	partial bool
}

func NewReadTracker(workDirs ...string) *ReadTracker {
	cwd := ""
	if len(workDirs) > 0 {
		cwd = workDirs[0]
	}
	return &ReadTracker{
		read: make(map[string]fileObservation), workDir: cwd,
	}
}

// RecordRead is explicit host-side observation, not an after-hook that guesses
// which bytes an earlier tool call returned.
func (t *ReadTracker) RecordRead(filePath string) error {
	path := fileops.CanonicalFilePath(filePath, t.workDir)
	version, err := fileops.CurrentFileVersion(path)
	if err != nil {
		return err
	}
	if !version.Exists {
		return fmt.Errorf("cannot record a missing file: %s", path)
	}
	source, local := t.currentSource()
	if !local {
		return fmt.Errorf("host observation requires a local file backend")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.read[path] = fileObservation{version: version, source: source}
	return nil
}

func (t *ReadTracker) HasRead(filePath string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	observed, found := t.read[fileops.CanonicalFilePath(filePath, t.workDir)]
	return found && observed.version.Exists
}

func (t *ReadTracker) Snapshot() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var files []string
	for f := range t.read {
		files = append(files, f)
	}
	return files
}

func (t *ReadTracker) currentSource() (any, bool) {
	if t.source == nil {
		return nil, true
	}
	return t.source()
}

func (t *ReadTracker) observeBytes(path string, data []byte, partial bool, source any) error {
	t.backendMu.RLock()
	defer t.backendMu.RUnlock()
	current, local := t.currentSource()
	if !local || current != source {
		return fmt.Errorf("file backend changed during read; retry the read")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.read[fileops.CanonicalFilePath(path, t.workDir)] = fileObservation{version: fileops.BytesVersion(data), partial: partial, source: source}
	return nil
}

type readVersionGuard struct {
	tracker *ReadTracker
	source  any
}

func (g *readVersionGuard) ValidatePath(path string) error {
	if g.tracker.validatePath != nil {
		return g.tracker.validatePath(path)
	}
	return nil
}

func (t *ReadTracker) PinVersionGuard() (fileops.VersionGuard, func(), error) {
	t.backendMu.RLock()
	source, local := t.currentSource()
	if !local {
		t.backendMu.RUnlock()
		return nil, nil, fmt.Errorf("versioned structured mutations are unavailable for ACP/editor or remote backends; no disk fallback is allowed")
	}
	return &readVersionGuard{tracker: t, source: source}, t.backendMu.RUnlock, nil
}
func (g *readVersionGuard) Check(path string, version fileops.FileVersion) error {
	t := g.tracker
	key := fileops.CanonicalFilePath(path, t.workDir)
	t.mu.Lock()
	defer t.mu.Unlock()
	observed, found := t.read[key]
	if !found {
		if !version.Exists {
			return nil
		}
		return fmt.Errorf("%q has no observed byte-version baseline; read it with a compatible text read tool before editing", path)
	}
	if observed.source != g.source || observed.version != version {
		delete(t.read, key)
		return fmt.Errorf("%q changed since the observed read/write; reread before retrying", path)
	}
	return nil
}
func (g *readVersionGuard) Commit(path string, version fileops.FileVersion) {
	t := g.tracker
	key := fileops.CanonicalFilePath(path, t.workDir)
	t.mu.Lock()
	defer t.mu.Unlock()
	old := t.read[key]
	t.read[key] = fileObservation{version: version, source: g.source, partial: old.partial}
}
func (g *readVersionGuard) Invalidate(paths []string) {
	t := g.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, path := range paths {
		delete(t.read, fileops.CanonicalFilePath(path, t.workDir))
	}
}

func (t *ReadTracker) PriorReadBeforeHook() agentcore.BeforeHook {
	return func(ctx context.Context, hc *agentcore.HookContext) error {
		paramKey, ok := fileWriteToolNames[hc.ToolName]
		if !ok {
			return nil
		}
		var args map[string]any
		if err := json.Unmarshal(hc.Arguments, &args); err != nil {
			return nil
		}
		path, _ := args[paramKey].(string)
		if path == "" {
			return nil
		}
		// New-file creation is exempt: a file that does not exist yet has no
		// prior content to read, so requiring a read first would make initial
		// creation impossible. Only enforce prior-read when overwriting/editing
		// an existing file.
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			return nil
		}
		if !t.HasRead(path) {
			return fmt.Errorf(
				"%q has not been read in this session yet. "+
					"Read the file first with the read tool before editing — this ensures edits are "+
					"based on actual content, not guesswork. Do NOT use bash/shell redirection "+
					"(>, tee, heredoc) to work around this.",
				path,
			)
		}
		return nil
	}
}

// truncatingRedirectRe matches output-redirection targets that OVERWRITE a file
// (single `>`, optionally with a leading fd number or `&`). Appends (`>>`) are
// intentionally excluded because appending does not depend on prior content.
// Targets that are descriptors/devices (e.g. `2>&1`, `> /dev/null`) do not match
// because the capture group forbids `&` and the /dev/ prefix is filtered later.
var truncatingRedirectRe = regexp.MustCompile(`(?:^|[^>])(?:[0-9]+|&)?>(?:\s*)("[^"]+"|'[^']+'|[^\s>&;|]+)`)

// teeWriteRe matches `tee` invocations that truncate their target file(s). The
// `-a`/`--append` flag is excluded so log appends are not enforced.
var teeWriteRe = regexp.MustCompile(`\btee\b((?:\s+-[a-zA-Z-]+)*)\s+("[^"]+"|'[^']+'|[^\s>&;|]+)`)

// shellWriteTargets returns the file paths a shell command would create or
// overwrite via output redirection or `tee`. It is a heuristic covering the
// common ways an agent might write a file from bash (`echo ... > f`,
// `cat > f <<EOF`, `tee f`), which would otherwise bypass the file-tool
// prior-read enforcement.
func shellWriteTargets(command string) []string {
	var targets []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		raw = strings.Trim(raw, `"'`)
		if raw == "" || strings.HasPrefix(raw, "/dev/") {
			return
		}
		targets = append(targets, raw)
	}
	for _, m := range truncatingRedirectRe.FindAllStringSubmatch(command, -1) {
		add(m[1])
	}
	for _, m := range teeWriteRe.FindAllStringSubmatch(command, -1) {
		if strings.Contains(m[1], "-a") || strings.Contains(m[1], "--append") {
			continue
		}
		add(m[2])
	}
	return targets
}

// ShellWritePriorReadViolation reports the first existing, unread file that the
// given shell command would overwrite. workingDir is used to resolve relative
// paths. New files (not yet on disk) are exempt, mirroring the file-tool hook.
func (t *ReadTracker) ShellWritePriorReadViolation(command, workingDir string) (string, bool) {
	for _, target := range shellWriteTargets(command) {
		path := target
		if !filepath.IsAbs(path) {
			path = filepath.Join(workingDir, path)
		}
		if _, err := os.Stat(path); err != nil {
			continue // missing/unreadable → treat as new-file creation, exempt
		}
		if !t.HasRead(path) {
			return path, true
		}
	}
	return "", false
}
