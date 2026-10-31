package agent

import (
	"fmt"
	"os"
	"sync/atomic"

	"github.com/covoyage/covo-agent/internal/tools/fileops"
	sdktools "github.com/covoyage/covonaut/tools"
)

// ACPFileSystem is the editor-backed filesystem an ACP client provides so the
// read/write tools can see unsaved buffers. Structurally matches covonaut's
// acp.ACPFileSystem (kept local to avoid importing the acp package here).
type ACPFileSystem interface {
	ReadTextFile(path string) ([]byte, error)
	WriteTextFile(path string, content []byte) error
}

// fileBackend is the set of filesystem operations the read/write tools need.
type fileBackend interface {
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, content []byte) error
	Stat(path string) (os.FileInfo, error)
	MkdirAll(path string, perm os.FileMode) error
}

type localFileBackend struct{}

func (localFileBackend) ReadFile(p string) ([]byte, error)         { return os.ReadFile(p) }
func (localFileBackend) WriteFile(p string, c []byte) error        { return os.WriteFile(p, c, 0644) }
func (localFileBackend) Stat(p string) (os.FileInfo, error)        { return os.Stat(p) }
func (localFileBackend) MkdirAll(p string, perm os.FileMode) error { return os.MkdirAll(p, perm) }

// swappableFS implements covonaut tools.ReadOperations and WriteFileOperations,
// delegating to a backend that can be swapped at runtime (e.g. to an ACP/editor
// backend). Default is the local filesystem.
type swappableFS struct {
	backend atomic.Pointer[fileBackend]
	tracker *ReadTracker
}

func newSwappableFS() *swappableFS {
	s := &swappableFS{}
	var b fileBackend = localFileBackend{}
	s.backend.Store(&b)
	return s
}

func (s *swappableFS) cur() fileBackend { return *s.backend.Load() }

func (s *swappableFS) set(b fileBackend) {
	if s.tracker != nil {
		s.tracker.backendMu.Lock()
		defer s.tracker.backendMu.Unlock()
		s.tracker.mu.Lock()
		clear(s.tracker.read)
		s.tracker.mu.Unlock()
	}
	s.backend.Store(&b)
}

func (s *swappableFS) bindTracker(tracker *ReadTracker) {
	s.tracker = tracker
	tracker.source = func() (any, bool) {
		ref := s.backend.Load()
		_, local := (*ref).(localFileBackend)
		return ref, local
	}
}

type pinnedReadFS struct {
	backend fileBackend
	ref     *fileBackend
	tracker *ReadTracker
	local   bool
}

func (p *pinnedReadFS) ReadFile(path string) ([]byte, error)  { return p.backend.ReadFile(path) }
func (p *pinnedReadFS) Stat(path string) (os.FileInfo, error) { return p.backend.Stat(path) }
func (p *pinnedReadFS) ObserveTextRead(path string, data []byte, partial bool) error {
	if p.tracker == nil || !p.local {
		return nil
	}
	return p.tracker.observeBytes(path, data, partial, p.ref)
}
func (s *swappableFS) SnapshotReadOperations() sdktools.ReadOperations {
	ref := s.backend.Load()
	_, local := (*ref).(localFileBackend)
	return &pinnedReadFS{backend: *ref, ref: ref, tracker: s.tracker, local: local}
}

// ReadOperations
func (s *swappableFS) ReadFile(p string) ([]byte, error)  { return s.cur().ReadFile(p) }
func (s *swappableFS) Stat(p string) (os.FileInfo, error) { return s.cur().Stat(p) }

// WriteFileOperations (ReadFile/Stat shared above)
func (s *swappableFS) WriteFile(p string, c []byte) error {
	ref := s.backend.Load()
	if s.tracker != nil {
		if _, local := (*ref).(localFileBackend); !local {
			return fmt.Errorf("versioned write requires a local backend; no editor/remote fallback")
		}
	}
	err := (*ref).WriteFile(p, c)
	if s.tracker != nil {
		guard := &readVersionGuard{tracker: s.tracker, source: ref}
		if err != nil {
			guard.Invalidate([]string{p})
		} else {
			guard.Commit(p, fileops.BytesVersion(c))
		}
	}
	return err
}
func (s *swappableFS) MkdirAll(p string, perm os.FileMode) error { return s.cur().MkdirAll(p, perm) }

func (s *swappableFS) Access(p string) error {
	_, err := s.cur().Stat(p)
	return err
}

// acpFileBackend routes text reads/writes through the ACP client (editor),
// falling back to the local filesystem for stat/mkdir and on error (e.g. binary
// files the editor cannot return as text).
type acpFileBackend struct {
	fs    ACPFileSystem
	local fileBackend
}

func (a *acpFileBackend) ReadFile(p string) ([]byte, error) {
	if b, err := a.fs.ReadTextFile(p); err == nil {
		return b, nil
	}
	return a.local.ReadFile(p)
}

func (a *acpFileBackend) WriteFile(p string, c []byte) error {
	if err := a.fs.WriteTextFile(p, c); err == nil {
		return nil
	}
	return a.local.WriteFile(p, c)
}

func (a *acpFileBackend) Stat(p string) (os.FileInfo, error)        { return a.local.Stat(p) }
func (a *acpFileBackend) MkdirAll(p string, perm os.FileMode) error { return a.local.MkdirAll(p, perm) }

// SetFileBackend selects editor reads. Version-protected structured mutations
// reject this non-versioned backend. Nil restores local reads and mutations.
func (ca *CovoAgent) SetFileBackend(fs ACPFileSystem) {
	if ca.fsOps == nil {
		return
	}
	if fs == nil {
		ca.fsOps.set(localFileBackend{})
		return
	}
	ca.fsOps.set(&acpFileBackend{fs: fs, local: localFileBackend{}})
}
