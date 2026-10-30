package logutil

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLogFileAndTotalByteBounds(t *testing.T) {
	dir := t.TempDir()
	unrelated := filepath.Join(dir, "operator.log")
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := OpenAppLog(dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	block := bytes.Repeat([]byte("x"), MaxFileBytes)
	for range MaxTotalBytes/MaxFileBytes + 3 {
		if n, err := file.Write(block); err != nil || n != len(block) {
			t.Fatalf("write: n=%d err=%v", n, err)
		}
		var total int64
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			_, archive := parseDatedLogName(entry.Name())
			if entry.Name() != LiveLogName && !archive {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() > MaxFileBytes {
				t.Fatalf("file %s exceeds limit: %d", entry.Name(), info.Size())
			}
			total += info.Size()
		}
		if total > MaxTotalBytes {
			t.Fatalf("total log bytes %d exceed %d", total, MaxTotalBytes)
		}
	}
	if data, err := os.ReadFile(unrelated); err != nil || string(data) != "keep" {
		t.Fatal("quota cleanup touched unrelated file", err)
	}
}

func TestOversizedExistingLogKeepsNewestTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, LiveLogName)
	data := append(bytes.Repeat([]byte("a"), MaxFileBytes+1), []byte("newest")...)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := OpenAppLog(dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if _, ok := parseDatedLogName(entry.Name()); !ok {
			continue
		}
		tail, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if len(tail) != MaxFileBytes || !bytes.HasSuffix(tail, []byte("newest")) {
			t.Fatal("startup did not preserve the bounded newest tail")
		}
		found = true
	}
	if !found {
		t.Fatal("bounded archive not created")
	}
	if _, err := file.Write([]byte("late")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("write reopened a closed log: %v", err)
	}
}

type blockedLogSink struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	data    bytes.Buffer
}

func (s *blockedLogSink) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.started); <-s.release })
	return s.data.Write(p)
}

func (*blockedLogSink) Close() error { return nil }

func TestAsyncLogQueueDropsExplicitlyWithoutBlocking(t *testing.T) {
	sink := &blockedLogSink{started: make(chan struct{}), release: make(chan struct{})}
	log := newAsyncFile(sink, 1)
	if _, err := log.Write([]byte("in flight\n")); err != nil {
		t.Fatal(err)
	}
	<-sink.started
	if _, err := log.Write([]byte("queued\n")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := log.Write([]byte("drop\n")); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrLogDropped) {
			t.Fatalf("queue drop not explicit: %v", err)
		}
	case <-time.After(time.Second):
		close(sink.release)
		t.Fatal("log write blocked on disk")
	}
	if _, err := log.Write(bytes.Repeat([]byte("x"), MaxRecordBytes+1)); !errors.Is(err, ErrLogDropped) {
		t.Fatal("oversized record did not report a drop")
	}
	close(sink.release)
	if err := log.Close(); !errors.Is(err, ErrLogDropped) {
		t.Fatalf("close did not report lost records: %v", err)
	}
	if !strings.Contains(sink.data.String(), "dropped 2 diagnostic log records") || !strings.Contains(sink.data.String(), "queued\n") {
		t.Fatalf("loss marker or accepted data missing: %s", sink.data.String())
	}
}

func TestAsyncLogCloseIsBoundedAndWorkerCanFinish(t *testing.T) {
	sink := &blockedLogSink{started: make(chan struct{}), release: make(chan struct{})}
	log := newAsyncFile(sink, 1)
	log.closeTimeout = 20 * time.Millisecond
	if _, err := log.Write([]byte("accepted\n")); err != nil {
		t.Fatal(err)
	}
	<-sink.started
	if err := log.Close(); !errors.Is(err, ErrLogCloseTimeout) {
		close(sink.release)
		t.Fatalf("stalled close did not time out: %v", err)
	}
	if _, err := log.Write([]byte("late")); !errors.Is(err, os.ErrClosed) {
		t.Fatal("closed queue accepted data", err)
	}
	close(sink.release)
	if err := log.Close(); err != nil {
		t.Fatalf("drained worker could not finish: %v", err)
	}
	if sink.data.String() != "accepted\n" {
		t.Fatal("accepted log record was not flushed")
	}
}

type failingLogSink struct{}

func (failingLogSink) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func (failingLogSink) Close() error              { return nil }

func TestAsyncLogReportsDiskFailure(t *testing.T) {
	log := newAsyncFile(failingLogSink{}, 2)
	if _, err := log.Write([]byte("record")); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, ErrLogDropped) {
		t.Fatalf("disk error or record loss hidden: %v", err)
	}
}

func TestLogMultipleWritersObserveSharedSizeAndRotation(t *testing.T) {
	dir := t.TempDir()
	first, err := OpenAppLog(dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := OpenAppLog(dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	block := bytes.Repeat([]byte("x"), MaxFileBytes/2)
	for i := 0; i < 6; i++ {
		for _, writer := range []*File{first, second} {
			if _, err := writer.Write(block); err != nil {
				t.Fatal(err)
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, entry := range entries {
		if _, ok := parseDatedLogName(entry.Name()); !ok && entry.Name() != LiveLogName {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() > MaxFileBytes {
			t.Fatalf("shared writer exceeded file limit: %s %v", entry.Name(), err)
		}
		total += info.Size()
	}
	if total != int64(12*len(block)) {
		t.Fatalf("rotation lost records before quota: %d", total)
	}
}

func TestLogRetentionUsesCalendarDaysAcrossTimezones(t *testing.T) {
	for _, offset := range []int{-7 * 3600, 8 * 3600} {
		dir := t.TempDir()
		for _, day := range []string{"2026-10-22", "2026-10-23"} {
			if err := os.WriteFile(filepath.Join(dir, "covo-agent-"+day+".log"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writer := &File{dir: dir, retainDays: 1}
		if err := writer.pruneLocked(time.Date(2026, 10, 23, 12, 0, 0, 0, time.FixedZone("test", offset))); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "covo-agent-2026-10-23.log")); err != nil {
			t.Fatalf("today pruned in timezone %d: %v", offset, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "covo-agent-2026-10-22.log")); !os.IsNotExist(err) {
			t.Fatalf("expired day retained in timezone %d: %v", offset, err)
		}
	}
}
