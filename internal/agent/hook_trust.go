package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// HookTrustStore records the content digest of a workspace's project hook
// file. When the file changes, previously allowlisted hook commands from that
// workspace must be re-approved.
type HookTrustStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]string // abs workspace -> hex digest
	loadErr error
}

func NewHookTrustStore(homeDir string) *HookTrustStore {
	s := &HookTrustStore{
		path:    filepath.Join(homeDir, "hook-trust.json"),
		entries: make(map[string]string),
	}
	s.load()
	if s.loadErr != nil {
		slog.Warn("hook trust store unavailable", "error", s.loadErr)
	}
	return s
}

func (s *HookTrustStore) load() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !os.IsNotExist(err) {
			s.loadErr = fmt.Errorf("read hook trust: %w", err)
		}
		return
	}
	if err := json.Unmarshal(data, &s.entries); err != nil || s.entries == nil {
		if err == nil {
			err = fmt.Errorf("expected a JSON object")
		}
		s.loadErr = fmt.Errorf("parse hook trust: %w", err)
		s.entries = make(map[string]string)
	}
}

func (s *HookTrustStore) saveLocked() error {
	if s.loadErr != nil {
		return s.loadErr
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".hook-trust-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), s.path)
}

// Digest returns the SHA-256 hex digest of data.
func HookFileDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *HookTrustStore) key(workDir string) string {
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return workDir
	}
	return abs
}

// Granted returns the last recorded digest for workDir.
func (s *HookTrustStore) Granted(workDir string) (digest string, ok bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	digest, ok = s.entries[s.key(workDir)]
	return digest, ok
}

// Matches reports whether workDir is trusted for digest.
func (s *HookTrustStore) Matches(workDir, digest string) bool {
	got, ok := s.Granted(workDir)
	return ok && digest != "" && got == digest
}

// Grant records digest as the trusted project-hook snapshot for workDir.
func (s *HookTrustStore) Grant(workDir, digest string) error {
	if s == nil {
		return nil
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grantLocked(abs, digest)
}

func (s *HookTrustStore) grantLocked(key, digest string) error {
	previous, existed := s.entries[key]
	s.entries[key] = digest
	if err := s.saveLocked(); err != nil {
		if existed {
			s.entries[key] = previous
		} else {
			delete(s.entries, key)
		}
		return err
	}
	return nil
}

func (s *HookTrustStore) contentGrant(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return "", s.loadErr
	}
	return s.entries["content:"+key], nil
}

func (s *HookTrustStore) grantContent(bindingKey, key, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.entries
	s.entries = maps.Clone(previous)
	binding := "unbound"
	if key != "" {
		binding = "bound"
		s.entries["content:"+key] = digest
	}
	s.entries["content:"+bindingKey] = binding
	if err := s.saveLocked(); err != nil {
		s.entries = previous
		return err
	}
	return nil
}

// Revoke drops trust for workDir.
func (s *HookTrustStore) Revoke(workDir string) error {
	if s == nil {
		return nil
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		abs = workDir
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, abs)
	return s.saveLocked()
}
