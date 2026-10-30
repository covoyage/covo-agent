package logutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

const (
	LogQueueCapacity = 256
	MaxRecordBytes   = 64 * 1024
	logCloseTimeout  = 2 * time.Second
)

var (
	ErrLogDropped      = errors.New("diagnostic log records dropped")
	ErrLogCloseTimeout = errors.New("diagnostic log flush timed out")
)

// AsyncFile bounds diagnostic buffering; it is not an audit/event store.
type AsyncFile struct {
	mu              sync.Mutex
	writer          io.WriteCloser
	queue           chan []byte
	done            chan struct{}
	closed          bool
	firstErr        error
	droppedRecords  uint64
	droppedBytes    uint64
	reportedRecords uint64
	closeTimeout    time.Duration
}

func OpenAsyncAppLog(homeDir string, retainDays int) (*AsyncFile, error) {
	file, err := OpenAppLog(homeDir, retainDays)
	if err != nil {
		return nil, err
	}
	return newAsyncFile(file, LogQueueCapacity), nil
}

func newAsyncFile(writer io.WriteCloser, capacity int) *AsyncFile {
	f := &AsyncFile{writer: writer, queue: make(chan []byte, capacity), done: make(chan struct{}), closeTimeout: logCloseTimeout}
	go f.run()
	return f
}

func (f *AsyncFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	if len(p) > MaxRecordBytes || len(f.queue) == cap(f.queue) {
		f.droppedRecords++
		f.droppedBytes += uint64(len(p))
		return 0, errors.Join(ErrLogDropped, f.firstErr)
	}
	f.queue <- append([]byte(nil), p...)
	return len(p), nil
}

func (f *AsyncFile) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.firstErr == nil {
		f.firstErr = err
	}
}

func (f *AsyncFile) reportLoss() {
	f.mu.Lock()
	records, bytes := f.droppedRecords, f.droppedBytes
	needed := records != f.reportedRecords
	f.mu.Unlock()
	if !needed {
		return
	}
	marker := fmt.Sprintf("covo-agent cumulative loss: dropped %d diagnostic log records (%d bytes); queue/record limits or writer failure\n", records, bytes)
	n, err := io.WriteString(f.writer, marker)
	if err == nil && n != len(marker) {
		err = io.ErrShortWrite
	}
	if err != nil {
		f.fail(err)
		return
	}
	f.mu.Lock()
	f.reportedRecords = records
	f.mu.Unlock()
}

func (f *AsyncFile) run() {
	defer close(f.done)
	for record := range f.queue {
		f.reportLoss()
		n, err := f.writer.Write(record)
		if err == nil && n != len(record) {
			err = io.ErrShortWrite
		}
		if err != nil {
			f.mu.Lock()
			f.droppedRecords++
			f.droppedBytes += uint64(len(record) - n)
			if f.firstErr == nil {
				f.firstErr = err
			}
			f.mu.Unlock()
		}
	}
	f.reportLoss()
	if err := f.writer.Close(); err != nil {
		f.fail(err)
	}
}

func (f *AsyncFile) Close() error {
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		close(f.queue)
	}
	timeout := f.closeTimeout
	f.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var waitErr error
	select {
	case <-f.done:
	case <-timer.C:
		waitErr = ErrLogCloseTimeout
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var lossErr error
	if f.droppedRecords > 0 {
		lossErr = fmt.Errorf("%w: %d records (%d bytes)", ErrLogDropped, f.droppedRecords, f.droppedBytes)
	}
	return errors.Join(waitErr, lossErr, f.firstErr)
}

// Queue drops are counted and reported by AsyncFile.Close. Native stderr
// must keep draining after a policy drop, rather than disabling its pipe.
type stderrLogWriter struct{ io.Writer }

func (w stderrLogWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if errors.Is(err, ErrLogDropped) {
		return len(p), nil
	}
	return n, err
}
