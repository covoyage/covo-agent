package codemode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/covoyage/covo-agent/internal/outputcapture"
	"github.com/covoyage/covo-agent/internal/processgroup"
)

const (
	defaultTimeout = 60 * time.Second
	maxOutputBytes = 100 * 1024 // 100KB

	// DefaultMaxToolCalls caps nested tool invocations per run_code
	// execution when the caller does not specify a limit. Each nested call
	// re-enters the full hook and approval chain, so an unbounded loop would
	// both burn resources and spam approval prompts.
	DefaultMaxToolCalls = 100
)

// ToolExecutor executes a tool by name and must honor context cancellation.
// Go cannot forcibly stop a host callback that ignores its context.
type ToolExecutor func(ctx context.Context, name string, args json.RawMessage) (any, error)

// RunResult holds the outcome of a code execution.
type RunResult struct {
	Output              string `json:"output"`
	ExitCode            int    `json:"exit_code"`
	Duration            string `json:"duration"`
	TimedOut            bool   `json:"timed_out,omitempty"`
	OutputBytes         int64  `json:"output_bytes"`
	RetainedBytes       int    `json:"retained_bytes"`
	OmittedBytes        int64  `json:"omitted_bytes"`
	StdoutBytes         int64  `json:"stdout_bytes"`
	StderrBytes         int64  `json:"stderr_bytes"`
	Truncated           bool   `json:"truncated"`
	OutputComplete      bool   `json:"output_complete"`
	OutputDrainTimedOut bool   `json:"output_drain_timed_out"`
}

// Execute writes a Go program with SDK tool bindings to a temp directory,
// runs it via `go run`, and handles IPC for tool calls.
//
// IPC protocol:
//   - Child writes tool requests to stderr (JSON lines)
//   - Child writes user output to stdout (fmt.Println etc.)
//   - Parent reads requests from stderr pipe, writes responses to stdin
//   - Parent retains bounded prefixes/tails while continuing to drain both streams
//
// maxToolCalls bounds nested tool invocations; values <= 0 select
// DefaultMaxToolCalls. Requests past the limit receive an error response
// instead of executing, letting the program react and exit gracefully.
func Execute(ctx context.Context, tools []ToolInfo, userCode string, executor ToolExecutor, timeout time.Duration, maxToolCalls int) (*RunResult, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if maxToolCalls <= 0 {
		maxToolCalls = DefaultMaxToolCalls
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "codemode-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	sdkCode := GenerateSDK(tools, userCode)

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(sdkCode), 0644); err != nil {
		return nil, fmt.Errorf("write main.go: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module codemode-run\n\ngo 1.21\n"), 0644); err != nil {
		return nil, fmt.Errorf("write go.mod: %w", err)
	}

	cmd := exec.CommandContext(ctx, "go", "run", ".")
	cmd.Dir = dir
	processgroup.Configure(cmd)
	cmd.Cancel = func() error { return processgroup.Kill(cmd) }

	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	defer stdoutReader.Close()
	defer stdoutWriter.Close()
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}
	defer stderrReader.Close()
	defer stderrWriter.Close()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}

	defer stdin.Close()
	cmd.Stdout, cmd.Stderr = stdoutWriter, stderrWriter
	out, diagnostics := outputcapture.New(maxOutputBytes), outputcapture.New(maxOutputBytes)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start go run: %w", err)
	}

	stdoutWriter.Close()
	stderrWriter.Close()
	toolCtx, stopTools := context.WithCancel(ctx)
	defer stopTools()
	type stderrOutcome struct{ pumpErr, drainErr error }
	stdoutDone, stderrDone := make(chan error, 1), make(chan stderrOutcome, 1)
	go func() { _, err := io.Copy(out, stdoutReader); stdoutDone <- err }()
	go func() {
		reader := bufio.NewReaderSize(stderrReader, 4096)
		err := pumpToolCalls(toolCtx, reader, stdin, diagnostics, executor, maxToolCalls)
		var drainErr error
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				cancel()
			}
			_, drainErr = io.Copy(diagnostics, reader)
		}
		stderrDone <- stderrOutcome{err, drainErr}
	}()
	waitErr := cmd.Wait()
	stopTools()
	drainTimer := time.NewTimer(outputcapture.DrainTimeoutSeconds * time.Second)
	defer drainTimer.Stop()
	var stdoutErr, stderrErr, stderrDrainErr error
	timedOutDrain := false
	for stdoutDone != nil || stderrDone != nil {
		select {
		case stdoutErr = <-stdoutDone:
			stdoutDone = nil
		case outcome := <-stderrDone:
			stderrErr, stderrDrainErr = outcome.pumpErr, outcome.drainErr
			stderrDone = nil
		case <-drainTimer.C:
			timedOutDrain = true
			stdoutReader.Close()
			stderrReader.Close()
		}
	}
	if timedOutDrain {
		if errors.Is(stdoutErr, os.ErrClosed) {
			stdoutErr = nil
		}
		if errors.Is(stderrErr, os.ErrClosed) {
			stderrErr = nil
		}
		if errors.Is(stderrDrainErr, os.ErrClosed) {
			stderrDrainErr = nil
		}
	}
	stderrErr = errors.Join(stderrErr, stderrDrainErr)

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	stdout, stderr := out.Snapshot(maxOutputBytes), diagnostics.Snapshot(maxOutputBytes)
	result := &RunResult{
		Output:        strings.TrimSpace(stdout.Text),
		ExitCode:      exitCode,
		Duration:      time.Since(started).String(),
		TimedOut:      errors.Is(ctx.Err(), context.DeadlineExceeded),
		OutputBytes:   stdout.TotalBytes + stderr.TotalBytes,
		RetainedBytes: stdout.RetainedBytes + stderr.RetainedBytes,
		OmittedBytes:  stdout.OmittedBytes + stderr.OmittedBytes,
		StdoutBytes:   stdout.TotalBytes, StderrBytes: stderr.TotalBytes,
		Truncated:           stdout.OmittedBytes+stderr.OmittedBytes > 0,
		OutputComplete:      !timedOutDrain && stdoutErr == nil && stderrErr == nil,
		OutputDrainTimedOut: timedOutDrain,
	}
	if stderr.Text != "" {
		result.Output += "\n--- stderr ---\n" + strings.TrimSpace(stderr.Text)
	}

	if stdoutErr != nil || stderrErr != nil {
		return result, fmt.Errorf("capture run_code output: %w", errors.Join(stdoutErr, stderrErr))
	}
	if result.TimedOut {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			return result, fmt.Errorf("wait for run_code: %w", waitErr)
		}
		if stdout.TotalBytes == 0 && stderr.TotalBytes > 0 {
			return result, fmt.Errorf("compilation failed — fix the code and try again:\n%s", stderr.Text)
		}
	}

	return result, nil
}
