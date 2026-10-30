package logutil

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/fslock"
)

const (
	LiveLogName       = "covo-agent.log"
	datedLogLayout    = "covo-agent-2006-01-02.log"
	DefaultRetainDays = 7
	MaxFileBytes      = 8 * 1024 * 1024
	MaxTotalBytes     = 64 * 1024 * 1024
)

// now is replaced in tests.
var now = time.Now

// File appends to ~/.covo-agent/covo-agent.log and rotates it to a dated
// sibling at local midnight. Dated files older than retainDays are deleted.
type File struct {
	dir        string
	retainDays int
	mu         sync.Mutex
	file       *os.File
	day        string
	size       int64
	closed     bool
}

// ResolveRetainDays returns the log retention in days.
// Priority: COVO_LOG_RETAIN_DAYS, then cfgDays, then 7. Values < 1 fall back to 7.
func ResolveRetainDays(cfgDays int) int {
	if v := strings.TrimSpace(os.Getenv("COVO_LOG_RETAIN_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	if cfgDays > 0 {
		return cfgDays
	}
	return DefaultRetainDays
}

// AppLogPath is the live log file under homeDir.
func AppLogPath(homeDir string) string {
	return filepath.Join(homeDir, LiveLogName)
}

// OpenAppLog opens a rotating writer for the application log.
func OpenAppLog(homeDir string, retainDays int) (*File, error) {
	if retainDays < 1 {
		retainDays = DefaultRetainDays
	}
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		return nil, fmt.Errorf("create log dir: %w", err)
	}
	unlock, err := lockLogDirectory(homeDir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	f := &File{dir: homeDir, retainDays: retainDays}
	if err := f.reopenLocked(now()); err != nil {
		return nil, err
	}
	if err := f.pruneLocked(now()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (f *File) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	unlock, err := lockLogDirectory(f.dir)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if f.file != nil {
		current, err := os.Stat(filepath.Join(f.dir, LiveLogName))
		if err != nil && !os.IsNotExist(err) {
			return 0, err
		}
		opened, statErr := f.file.Stat()
		if statErr != nil {
			return 0, statErr
		}
		if current == nil || !os.SameFile(opened, current) {
			if err := f.file.Close(); err != nil {
				return 0, err
			}
			f.file = nil
		} else {
			f.size = current.Size()
		}
	}
	t := now()
	if f.file != nil && t.Format("2006-01-02") != f.day {
		if err := f.rotateLocked(true); err != nil {
			return 0, err
		}
	}
	if f.file == nil {
		if err := f.reopenLocked(t); err != nil {
			return 0, err
		}
		if err := f.pruneLocked(t); err != nil {
			return 0, err
		}
	}
	written := 0
	for len(p) > 0 {
		if f.size >= MaxFileBytes {
			if err := f.rotateLocked(false); err != nil {
				return written, err
			}
			if err := f.reopenLocked(t); err != nil {
				return written, err
			}
			if err := f.pruneLocked(t); err != nil {
				return written, err
			}
		}
		length := min(int64(len(p)), MaxFileBytes-f.size)
		n, err := f.file.Write(p[:length])
		f.size += int64(n)
		written += n
		p = p[n:]
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.file == nil {
		return nil
	}
	err := f.file.Close()
	f.file = nil
	return err
}

func (f *File) reopenLocked(t time.Time) error {
	today := t.Format("2006-01-02")
	live := filepath.Join(f.dir, LiveLogName)
	if info, err := os.Stat(live); err == nil && !info.IsDir() {
		f.size = info.Size()
		f.day = info.ModTime().In(t.Location()).Format("2006-01-02")
		if day := info.ModTime().In(t.Location()).Format("2006-01-02"); day != today {
			if err := f.rotateLocked(true); err != nil {
				return err
			}
		} else if f.size > MaxFileBytes {
			if err := f.rotateLocked(false); err != nil {
				return err
			}
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	file, err := openLogFile(live)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	f.file = file
	f.day = today
	info, err := file.Stat()
	if err != nil {
		file.Close()
		f.file = nil
		return err
	}
	f.size = info.Size()
	return nil
}

func (f *File) rotateLocked(daily bool) error {
	if f.file != nil {
		err := f.file.Close()
		f.file = nil
		if err != nil {
			return err
		}
	}
	var archive *os.File
	var err error
	if daily {
		archive, err = os.OpenFile(filepath.Join(f.dir, timeFromDay(f.day).Format(datedLogLayout)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil && !os.IsExist(err) {
			return err
		}
	}
	if archive == nil {
		archive, err = os.CreateTemp(f.dir, "covo-agent-"+f.day+"-*.log")
		if err != nil {
			return err
		}
	}
	path := archive.Name()
	committed := false
	defer func() {
		archive.Close()
		if !committed {
			os.Remove(path)
		}
	}()
	live := filepath.Join(f.dir, LiveLogName)
	if f.size > MaxFileBytes {
		source, err := os.Open(live)
		if err != nil {
			return err
		}
		defer source.Close()
		if _, err := source.Seek(-MaxFileBytes, io.SeekEnd); err != nil {
			return err
		}
		if _, err := io.CopyN(archive, source, MaxFileBytes); err != nil {
			return err
		}
		source.Close()
		if err := archive.Close(); err != nil {
			return err
		}
		if err := os.Remove(live); err != nil {
			return err
		}
	} else {
		if err := archive.Close(); err != nil {
			return err
		}
		if err := os.Rename(live, path); err != nil {
			return err
		}
	}
	committed = true
	f.size = 0
	return nil
}

func (f *File) pruneLocked(t time.Time) error {
	y, m, d := t.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	cutoff := today.AddDate(0, 0, 1-f.retainDays)
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return err
	}
	type archive struct {
		path string
		info os.FileInfo
		day  time.Time
	}
	var archives []archive
	var total int64
	for _, ent := range entries {
		name := ent.Name()
		day, ok := parseDatedLogName(name)
		if !ok {
			continue
		}
		path := filepath.Join(f.dir, name)
		info, err := ent.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if day.Before(cutoff) {
			if err := os.Remove(path); err != nil {
				return err
			}
		} else {
			if info.Size() > MaxFileBytes {
				if err := f.trimArchive(path); err != nil {
					return err
				}
				info, err = os.Stat(path)
				if err != nil {
					return err
				}
			}
			total += info.Size()
			archives = append(archives, archive{path, info, day})
		}
	}
	sort.Slice(archives, func(i, j int) bool {
		if !archives[i].day.Equal(archives[j].day) {
			return archives[i].day.Before(archives[j].day)
		}
		if archives[i].info.ModTime().Equal(archives[j].info.ModTime()) {
			return archives[i].path < archives[j].path
		}
		return archives[i].info.ModTime().Before(archives[j].info.ModTime())
	})
	for _, archive := range archives {
		if total+MaxFileBytes <= MaxTotalBytes {
			break
		}
		if err := os.Remove(archive.path); err != nil {
			return err
		}
		total -= archive.info.Size()
	}
	return nil
}

func lockLogDirectory(dir string) (func(), error) {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		var unlock func()
		unlock, err = fslock.Acquire(filepath.Join(dir, ".covo-agent-log.lock"))
		if err == nil {
			return unlock, nil
		}
		if attempt < 4 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return nil, fmt.Errorf("lock diagnostic log directory: %w", err)
}

func (f *File) trimArchive(path string) error {
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if _, err := source.Seek(-MaxFileBytes, io.SeekEnd); err != nil {
		return err
	}
	tail, err := os.CreateTemp(f.dir, ".covo-log-tail-*")
	if err != nil {
		return err
	}
	defer os.Remove(tail.Name())
	defer tail.Close()
	if _, err := io.CopyN(tail, source, MaxFileBytes); err != nil {
		return err
	}
	source.Close()
	if err := tail.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(tail.Name(), info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	return os.Rename(tail.Name(), path)
}

func timeFromDay(day string) time.Time {
	t, err := time.ParseInLocation("2006-01-02", day, time.Local)
	if err != nil {
		return now()
	}
	return t
}

func parseDatedLogName(name string) (time.Time, bool) {
	const prefix = "covo-agent-"
	const suffix = ".log"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return time.Time{}, false
	}
	day := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
	if len(day) > 10 {
		if day[10] != '-' || len(day) == 11 {
			return time.Time{}, false
		}
		for _, r := range day[11:] {
			if r < '0' || r > '9' {
				return time.Time{}, false
			}
		}
		day = day[:10]
	}
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

var _ io.WriteCloser = (*File)(nil)
