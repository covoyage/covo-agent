package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/covoyage/covo-agent/internal/outputcapture"
)

func TestProcessOutputHelper(t *testing.T) {
	switch os.Getenv("COVO_PROCESS_OUTPUT_HELPER") {
	case "flood":
		fmt.Print("HEAD\n")
		block := strings.Repeat("x", 4096)
		for range 128 {
			fmt.Print(block)
		}
		fmt.Print("\nTAIL\n")
		os.Exit(0)
	case "inherited":
		child := exec.Command(os.Args[0], "-test.run=^TestProcessOutputHelper$")
		child.Env = append(os.Environ(), "COVO_PROCESS_OUTPUT_HELPER=hold")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(90)
		}
		if err := os.WriteFile(os.Getenv("COVO_PROCESS_OUTPUT_PID_FILE"), []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			os.Exit(91)
		}
		fmt.Print("ROOT_DONE\n")
		os.Exit(7)
	case "hold":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
}

func outputProcessFixture(t *testing.T, mode string) (*ProcessStore, *ProcessSession) {
	t.Helper()
	store := NewProcessStore()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestProcessOutputHelper$")
	command.Env = append(os.Environ(), "COVO_PROCESS_OUTPUT_HELPER="+mode)
	command.Stdout, command.Stderr = writer, writer
	configureProcessGroup(command)
	if err := command.Start(); err != nil {
		reader.Close()
		writer.Close()
		t.Fatal(err)
	}
	writer.Close()
	session := &ProcessSession{
		ID: "capture", Command: mode, PID: command.Process.Pid, process: command.Process,
		startedAt: time.Now(), output: outputcapture.New(maxOutputChars), waitDone: make(chan struct{}),
	}
	store.running[session.ID] = session
	go store.readerLoop(session, command, reader)
	t.Cleanup(func() {
		session.mu.Lock()
		exited := session.exited
		session.mu.Unlock()
		if !exited {
			_ = terminateProcessTree(session.PID, session.process, 100*time.Millisecond)
		}
		select {
		case <-session.waitDone:
		case <-time.After(4 * time.Second):
			reader.Close()
			t.Error("process capture did not stop")
		}
	})
	return store, session
}

func TestProcessOutputCapAndAllReadSurfaces(t *testing.T) {
	store, session := outputProcessFixture(t, "flood")
	waited := store.Wait(session.ID, 5)
	if waited["status"] != "exited" || waited["exit_code"] != 0 || waited["output_complete"] != true ||
		waited["truncated"] != true || waited["output_drain_timed_out"] != false {
		t.Fatalf("unexpected completion: %+v", waited)
	}
	full := store.ReadLog(session.ID, 0, 1000000)
	if !strings.HasPrefix(full["output"].(string), "HEAD\n") || !strings.HasSuffix(full["output"].(string), "\nTAIL\n") {
		t.Fatal("collector did not retain both head and tail")
	}
	want := int64(len("HEAD\n") + 128*4096 + len("\nTAIL\n"))
	for _, result := range []map[string]any{full, waited, store.Poll(session.ID), store.List()[0]} {
		if result["output_bytes"] != want || result["output_complete"] != true {
			t.Fatalf("output metadata missing or inconsistent: %+v", result)
		}
		retained := result["retained_bytes"].(int)
		omitted := result["omitted_bytes"].(int64)
		if retained > maxOutputChars || int64(retained)+omitted != want {
			t.Fatal("output limit/accounting incorrect")
		}
	}
}

func TestProcessInheritedPipeSeparatesExitAndCaptureStatus(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("COVO_PROCESS_OUTPUT_PID_FILE", pidFile)
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			pid, parseErr := strconv.Atoi(string(data))
			if parseErr == nil {
				if process, findErr := os.FindProcess(pid); findErr == nil {
					_ = process.Kill()
				}
			}
		}
	})
	store, session := outputProcessFixture(t, "inherited")
	start := time.Now()
	result := store.Wait(session.ID, 5)
	if result["status"] != "exited" || result["exit_code"] != 7 || result["output_complete"] != false ||
		result["output_drain_timed_out"] != true || !strings.Contains(result["output"].(string), "ROOT_DONE") ||
		time.Since(start) > 4*time.Second {
		t.Fatalf("root exit/capture status conflated: %+v", result)
	}
}

func TestProcessUnicodeAndPaginationValidation(t *testing.T) {
	store := NewProcessStore()
	session := &ProcessSession{ID: "unicode", output: outputcapture.New(maxOutputChars)}
	store.running[session.ID] = session
	text := strings.Repeat("中😀", maxOutputChars)
	session.output.Write([]byte(text))
	result := store.Poll(session.ID)
	if !utf8.ValidString(result["output_preview"].(string)) {
		t.Fatal("preview split a Unicode code point")
	}
	for _, args := range [][2]int{{-1, 1}, {0, -1}, {1, int(^uint(0) >> 1)}} {
		result := store.ReadLog(session.ID, args[0], args[1])
		if args[0] < 0 || args[1] < 0 {
			if result["status"] != "error" {
				t.Fatal("negative pagination accepted")
			}
		}
	}
}

type blockedProcessInput struct {
	started chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (input *blockedProcessInput) Write([]byte) (int, error) {
	input.once.Do(func() { close(input.started) })
	<-input.closed
	return 0, os.ErrClosed
}
func (input *blockedProcessInput) Close() error {
	close(input.closed)
	return nil
}

func TestProcessBlockedInputDoesNotBlockPollingOrClose(t *testing.T) {
	store := NewProcessStore()
	input := &blockedProcessInput{started: make(chan struct{}), closed: make(chan struct{})}
	session := &ProcessSession{ID: "blocked", stdin: input, output: outputcapture.New(100)}
	store.running[session.ID] = session
	done := make(chan map[string]any, 1)
	go func() { done <- store.WriteStdin(session.ID, "blocked") }()
	<-input.started
	polled := make(chan struct{})
	go func() { store.Poll(session.ID); close(polled) }()
	select {
	case <-polled:
	case <-time.After(time.Second):
		input.Close()
		t.Fatal("stdin write held the process state lock")
	}
	if result := store.CloseStdin(session.ID); result["status"] != "ok" {
		t.Fatalf("close could not release blocked write: %+v", result)
	}
	select {
	case result := <-done:
		if result["status"] != "error" {
			t.Fatal("blocked write failure was hidden")
		}
	case <-time.After(time.Second):
		t.Fatal("closing stdin did not release writer")
	}
}

func TestProcessPipeKillWhileInputIsBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture; termination fallbacks have Windows-specific tests")
	}
	t.Setenv("SHELL", "/bin/sh")
	store := NewProcessStore()
	session, err := store.Spawn("exec sleep 10", "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Kill(session.ID) })
	done := make(chan map[string]any, 1)
	go func() { done <- store.WriteStdin(session.ID, strings.Repeat("x", 1024*1024)) }()
	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	if result := store.Kill(session.ID); result["status"] != "killed" {
		t.Fatalf("kill blocked/failed under stdin pressure: %+v", result)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("process control was blocked by output/input")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("kill did not unblock stdin writer")
	}
	if result := store.Wait(session.ID, 5); result["status"] != "exited" {
		t.Fatalf("kill did not finalize output drain: %+v", result)
	}
}

func TestProcessWaitContextCancelsPromptlyAndPollReportsDraining(t *testing.T) {
	store := NewProcessStore()
	session := &ProcessSession{
		ID:        "draining",
		Command:   "sleep 60",
		startedAt: time.Now(),
		output:    outputcapture.New(maxOutputChars),
		waitDone:  make(chan struct{}),
		exited:    true,
		exitCode:  0,
	}
	session.output.Write([]byte("partial line\n"))
	store.running[session.ID] = session

	// While exited && !outputDone, Poll explicitly marks draining=true.
	polled := store.Poll(session.ID)
	if polled["status"] != "exited" || polled["draining"] != true || polled["output_complete"] != false {
		t.Fatalf("expected draining poll status, got %+v", polled)
	}

	// WaitContext unblocks immediately when ctx cancels rather than sleeping for the 30s timeout.
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	res, err := store.WaitContext(ctx, session.ID, 30)
	if err != context.Canceled || res["status"] != "cancelled" || time.Since(start) > time.Second {
		t.Fatalf("WaitContext did not cancel promptly: res=%+v err=%v elapsed=%v", res, err, time.Since(start))
	}
}

func TestProcessStoreCloseTerminatesRunningProcesses(t *testing.T) {
	store := NewProcessStore()
	session, err := store.Spawn("sleep 30", t.TempDir(), false)
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}
	store.Close()

	res, err := store.WaitContext(context.Background(), session.ID, 5)
	if err != nil {
		t.Fatalf("WaitContext after Close: %v", err)
	}
	if res["status"] != "exited" {
		t.Fatalf("expected process exited after Close(), got %+v", res)
	}
}

