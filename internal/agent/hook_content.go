package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	hookContentMaxPaths = 64
	hookContentMaxFiles = 4096
	hookContentMaxBytes = 64 * 1024 * 1024
)

func hookContentPaths(entry map[string]any) ([]string, error) {
	value, exists := entry["content_paths"]
	if !exists {
		return nil, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var paths []string
	if err := json.Unmarshal(data, &paths); err != nil {
		return nil, fmt.Errorf("content_paths must be a non-empty array of paths: %w", err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("content_paths must not be empty or null")
	}
	return paths, nil
}

func shellHookSpecFromConfig(entry map[string]any) (*ShellHookSpec, error) {
	event, eventOK := entry["event"].(string)
	command, commandOK := entry["command"].(string)
	if !eventOK || !commandOK {
		return nil, fmt.Errorf("shell hook requires string event and command fields")
	}
	paths, err := hookContentPaths(entry)
	if err != nil {
		return nil, err
	}
	spec := &ShellHookSpec{Event: normalizeEvent(event), Command: command, ContentPaths: paths}
	if matcher, ok := entry["matcher"].(string); ok {
		spec.Matcher = strings.TrimSpace(matcher)
	}
	if timeout, ok := entry["timeout"].(float64); ok {
		spec.Timeout = time.Duration(timeout) * time.Second
	}
	if onFailure, ok := entry["on_failure"].(string); ok && onFailure != "" {
		spec.OnFailure = onFailure
	} else if onFailure, ok := entry["onFailure"].(string); ok && onFailure != "" {
		spec.OnFailure = onFailure
	} else if onFailure, ok := entry["OnFailure"].(string); ok && onFailure != "" {
		spec.OnFailure = onFailure
	}
	spec.Async, _ = entry["async"].(bool)
	return spec, nil
}

func hookConfigWithContent(entry map[string]any, paths json.RawMessage) map[string]any {
	if len(paths) > 0 {
		entry["content_paths"] = paths
	}
	return entry
}

func shellHookKey(spec *ShellHookSpec) string {
	key := fmt.Sprintf("%s:%s:%s", spec.Event, spec.Matcher, spec.Command)
	if spec.OnFailure == HookFailureBlock {
		key += ":block"
	}
	if spec.contentKey != "" {
		key += ":" + spec.contentKey
	}
	return key
}

func (m *ShellHookManager) setWorkDir(workDir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workDir = workDir
}

func (m *ShellHookManager) bindHookContent(spec *ShellHookSpec) error {
	m.mu.Lock()
	root := m.workDir
	m.mu.Unlock()
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	binding, err := json.Marshal(struct{ Root, Event, Command string }{root, spec.Event, spec.Command})
	if err != nil {
		return err
	}
	spec.bindingKey = "binding:" + HookFileDigest(binding)
	if spec.ContentPaths == nil {
		spec.contentRoot, spec.contentKey = "", ""
		return nil
	}
	if len(spec.ContentPaths) == 0 || len(spec.ContentPaths) > hookContentMaxPaths {
		return fmt.Errorf("content_paths must contain 1-%d paths", hookContentMaxPaths)
	}
	paths := make([]string, 0, len(spec.ContentPaths))
	for _, path := range spec.ContentPaths {
		if path == "" {
			return fmt.Errorf("content_paths contains an empty path")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		path = filepath.Clean(path)
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		home, _ := os.UserHomeDir()
		if path == root || resolved == root || filepath.Dir(resolved) == resolved || (home != "" && filepath.Clean(path) == filepath.Clean(home)) {
			return fmt.Errorf("content_paths must name files or scoped directories, not the workspace or filesystem root")
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for i := 1; i < len(paths); i++ {
		if paths[i] == paths[i-1] {
			return fmt.Errorf("content_paths contains duplicate paths")
		}
	}
	identity, err := json.Marshal(struct {
		Root, Event, Matcher, Command string
		Paths                         []string
		Async                         bool
		Timeout                       time.Duration
	}{root, spec.Event, spec.Matcher, spec.Command, paths, spec.Async, hookExecutionTimeout(spec)})
	if err != nil {
		return err
	}
	spec.ContentPaths = paths
	spec.contentRoot = root
	spec.contentKey = HookFileDigest(identity)
	return nil
}

func hookContentDigest(ctx context.Context, paths []string) (string, error) {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	entries := 0
	var total int64
	buffer := make([]byte, 32*1024)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return "", fmt.Errorf("hook content must be a regular file or directory: %s", path)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		if err := encoder.Encode(struct{ Path, Resolved string }{path, resolved}); err != nil {
			return "", err
		}
		parent, name := filepath.Dir(resolved), filepath.Base(resolved)
		if info.IsDir() {
			parent, name = resolved, "."
		}
		root, err := os.OpenRoot(parent)
		if err != nil {
			return "", err
		}
		err = fs.WalkDir(root.FS(), name, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			entries++
			if entries > hookContentMaxFiles {
				return fmt.Errorf("hook content exceeds %d entries", hookContentMaxFiles)
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return fmt.Errorf("hook content contains a symlink or special file: %s", name)
			}
			size := info.Size()
			if info.IsDir() {
				size = 0
			}
			if err := encoder.Encode(struct {
				Name string
				Mode fs.FileMode
				Size int64
			}{name, info.Mode(), size}); err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			if info.Size() > hookContentMaxBytes-total {
				return fmt.Errorf("hook content exceeds %d bytes", hookContentMaxBytes)
			}
			file, err := openHookContentFile(root, name)
			if err != nil {
				return err
			}
			defer file.Close()
			opened, err := file.Stat()
			if err != nil {
				return err
			}
			if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
				return fmt.Errorf("hook content changed while opening: %s", name)
			}
			var read int64
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				n, readErr := file.Read(buffer)
				read += int64(n)
				total += int64(n)
				if total > hookContentMaxBytes {
					return fmt.Errorf("hook content exceeds %d bytes", hookContentMaxBytes)
				}
				if _, err := hash.Write(buffer[:n]); err != nil {
					return err
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					return readErr
				}
			}
			after, err := file.Stat()
			if err != nil {
				return err
			}
			if read != info.Size() || !after.ModTime().Equal(info.ModTime()) || after.Size() != info.Size() || after.Mode() != info.Mode() {
				return fmt.Errorf("hook content changed while reading: %s", name)
			}
			return nil
		})
		closeErr := root.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (m *ShellHookManager) approveHookContent(ctx context.Context, spec *ShellHookSpec) error {
	if m.trust == nil {
		return fmt.Errorf("hook content trust store is unavailable")
	}
	digest, err := hookContentDigest(ctx, spec.ContentPaths)
	if err != nil {
		return err
	}
	return m.trust.grantContent(spec.bindingKey, spec.contentKey, digest)
}

func (m *ShellHookManager) verifyHookBinding(spec *ShellHookSpec) error {
	if spec.bindingKey == "" {
		return nil
	}
	if m.trust == nil {
		return fmt.Errorf("hook content trust store is unavailable")
	}
	binding, err := m.trust.contentGrant(spec.bindingKey)
	if err != nil {
		return err
	}
	if binding == "bound" && spec.contentKey == "" {
		return fmt.Errorf("content_paths binding was removed; explicit approval is required")
	}
	return nil
}

func (m *ShellHookManager) verifyHookContent(ctx context.Context, spec *ShellHookSpec) error {
	if m.trust == nil {
		return fmt.Errorf("hook content trust store is unavailable")
	}
	approved, err := m.trust.contentGrant(spec.contentKey)
	if err != nil {
		return err
	}
	if approved == "" {
		return fmt.Errorf("hook content is not approved; approve this content_paths declaration explicitly")
	}
	digest, err := hookContentDigest(ctx, spec.ContentPaths)
	if err != nil {
		return err
	}
	if digest != approved {
		return fmt.Errorf("hook content changed; renewed approval is required")
	}
	return nil
}

// ApproveHook explicitly approves the current declared content and command.
func (m *ShellHookManager) ApproveHook(spec *ShellHookSpec) error {
	if spec == nil {
		return fmt.Errorf("hook approval requires a specification")
	}
	owned := *spec
	owned.Event = normalizeEvent(owned.Event)
	if err := m.bindHookContent(&owned); err != nil {
		return err
	}
	if owned.contentKey != "" {
		ctx, cancel := context.WithTimeout(context.Background(), hookExecutionTimeout(&owned))
		defer cancel()
		if err := m.approveHookContent(ctx, &owned); err != nil {
			return err
		}
		return nil
	}
	if err := m.recordAllowlist(owned.Event, owned.Command); err != nil {
		return err
	}
	if m.trust == nil {
		return fmt.Errorf("hook content trust store is unavailable")
	}
	return m.trust.grantContent(owned.bindingKey, "", "")
}

func hookContentFailure(spec *ShellHookSpec, err error) *HookResult {
	slog.Warn("shell hook content validation failed", "event", spec.Event, "error", err)
	return &HookResult{Blocked: true, Reason: "Shell hook content validation failed: " + err.Error()}
}
