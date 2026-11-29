package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/covoyage/covo-agent/internal/outputcapture"
	"github.com/covoyage/covo-agent/internal/safego"
	ossandbox "github.com/covoyage/covo-agent/internal/sandbox/ossandbox"
	"github.com/covoyage/covonaut/agentcore"
)

const (
	maxOutputChars     = 200_000
	finishedTTL        = 30 * time.Minute
	maxProcesses       = 64
	defaultWaitTimeout = 180
)

type ProcessSession struct {
	ID                  string
	Command             string
	CWD                 string
	PID                 int
	process             *os.Process
	stdin               io.WriteCloser
	startedAt           time.Time
	exited              bool
	exitCode            int
	output              *outputcapture.Buffer
	outputDone          bool
	outputDrainTimedOut bool
	outputReadErr       error
	waitErr             error
	waitDone            chan struct{}
	PTY                 bool
	mu                  sync.Mutex
	stdinMu             sync.Mutex
	controlMu           sync.Mutex
	waitOnce            sync.Once
}

type pollState struct {
	count     int
	lastPoll  time.Time
	hasOutput bool
}

// backoffSchedule is the escalating delay (ms) after consecutive no-output polls.
var backoffScheduleMs = []int{5000, 10000, 30000, 60000}

func calculateBackoffMs(consecutiveNoOutputPolls int) int {
	if consecutiveNoOutputPolls < 0 {
		return backoffScheduleMs[0]
	}
	idx := consecutiveNoOutputPolls
	if idx >= len(backoffScheduleMs) {
		idx = len(backoffScheduleMs) - 1
	}
	return backoffScheduleMs[idx]
}

type ProcessStore struct {
	mu         sync.RWMutex
	running    map[string]*ProcessSession
	finished   map[string]*ProcessSession
	counter    int
	pollCounts map[string]*pollState
}

func NewProcessStore() *ProcessStore {
	return &ProcessStore{
		running:    make(map[string]*ProcessSession),
		finished:   make(map[string]*ProcessSession),
		pollCounts: make(map[string]*pollState),
	}
}

func (s *ProcessStore) recordPoll(id string, hasNewOutput bool) (retryMs int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	if hasNewOutput {
		s.pollCounts[id] = &pollState{count: 0, lastPoll: now, hasOutput: true}
		return backoffScheduleMs[0]
	}
	ps := s.pollCounts[id]
	if ps == nil {
		ps = &pollState{}
		s.pollCounts[id] = ps
	}
	retryMs = calculateBackoffMs(ps.count)
	ps.count++
	ps.lastPoll = now
	ps.hasOutput = false
	return retryMs
}

func (s *ProcessStore) resetPoll(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pollCounts, id)
}

func (s *ProcessStore) NextID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counter++
	return fmt.Sprintf("proc-%d", s.counter)
}

func (s *ProcessStore) Spawn(command string, cwd string, usePTY bool) (*ProcessSession, error) {
	if command == "" {
		return nil, fmt.Errorf("command is required")
	}

	resolvedCwd := cwd
	if resolvedCwd == "" {
		resolvedCwd, _ = os.Getwd()
	}
	if strings.HasPrefix(resolvedCwd, "~") {
		home, _ := os.UserHomeDir()
		resolvedCwd = strings.Replace(resolvedCwd, "~", home, 1)
	}

	shell, ok := os.LookupEnv("SHELL")
	if !ok {
		shell = "/bin/bash"
	}
	cmd := exec.Command(shell, "-c", command)
	cmd.Dir = resolvedCwd

	// Apply child process network restriction if the OS-level sandbox requires it.
	if err := ossandbox.PrepareChildCommand(context.Background(), cmd); err != nil {
		return nil, fmt.Errorf("prepare child process: %w", err)
	}

	id := s.NextID()
	session := &ProcessSession{
		ID:        id,
		Command:   command,
		CWD:       resolvedCwd,
		startedAt: time.Now(),
		waitDone:  make(chan struct{}),
		PTY:       usePTY,
		output:    outputcapture.New(maxOutputChars),
	}
	var reader io.ReadCloser

	if usePTY {
		ensurePTYTerm(cmd)
		ptmx, err := startPTY(cmd)
		if err != nil {
			return nil, fmt.Errorf("start pty: %w", err)
		}
		session.PID = cmd.Process.Pid
		session.process = cmd.Process
		session.stdin = ptmx
		reader = ptmx
	} else {
		stdout, writer, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("create stdout pipe: %w", err)
		}
		cmd.Stdout, cmd.Stderr = writer, writer

		stdin, err := cmd.StdinPipe()
		if err != nil {
			stdout.Close()
			writer.Close()
			return nil, fmt.Errorf("create stdin pipe: %w", err)
		}

		configureProcessGroup(cmd)

		if err := cmd.Start(); err != nil {
			stdout.Close()
			writer.Close()
			stdin.Close()
			return nil, fmt.Errorf("start command: %w", err)
		}
		session.PID = cmd.Process.Pid
		session.process = cmd.Process
		session.stdin = stdin
		writer.Close()
		reader = stdout
	}

	s.mu.Lock()
	s.pruneIfNeeded()
	s.running[id] = session
	s.mu.Unlock()
	safego.SafeGo(func() { s.readerLoop(session, cmd, reader) }, nil)

	return session, nil
}

func ensurePTYTerm(cmd *exec.Cmd) {
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	for _, e := range env {
		if strings.HasPrefix(e, "TERM=") {
			return
		}
	}
	cmd.Env = append(env, "TERM=xterm-256color")
}

func (s *ProcessStore) readerLoop(session *ProcessSession, cmd *exec.Cmd, stdout io.ReadCloser) {
	readDone := make(chan error, 1)
	go func() { _, err := io.Copy(session.output, stdout); readDone <- err }()
	waitErr := cmd.Wait()
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	session.mu.Lock()
	session.exited = true
	session.exitCode = exitCode
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			session.waitErr = waitErr
		}
	}
	session.mu.Unlock()
	timer := time.NewTimer(outputcapture.DrainTimeoutSeconds * time.Second)
	defer timer.Stop()
	var readErr error
	drainTimedOut := false
	select {
	case readErr = <-readDone:
	case <-timer.C:
		drainTimedOut = true
		stdout.Close()
		readErr = <-readDone
	}
	stdout.Close()
	if (drainTimedOut && errors.Is(readErr, os.ErrClosed)) || (session.PTY && errors.Is(readErr, syscall.EIO)) {
		readErr = nil
	}
	session.mu.Lock()
	session.outputDone = true
	session.outputDrainTimedOut = drainTimedOut
	session.outputReadErr = readErr
	session.mu.Unlock()
	s.moveToFinished(session)
	session.waitOnce.Do(func() { close(session.waitDone) })
}

func (session *ProcessSession) snapshot(limit int) outputcapture.Snapshot {
	if session.output == nil {
		return outputcapture.Snapshot{}
	}
	return session.output.Snapshot(limit)
}

func (session *ProcessSession) addOutputMetadata(result map[string]any, snapshot outputcapture.Snapshot) {
	result["output_bytes"] = snapshot.TotalBytes
	result["retained_bytes"] = snapshot.RetainedBytes
	result["omitted_bytes"] = snapshot.OmittedBytes
	result["truncated"] = snapshot.OmittedBytes > 0
	result["output_complete"] = session.exited && session.outputDone && !session.outputDrainTimedOut && session.outputReadErr == nil
	result["output_drain_timed_out"] = session.outputDrainTimedOut
	if session.outputReadErr != nil {
		result["output_error"] = session.outputReadErr.Error()
	}
	if session.waitErr != nil {
		result["process_error"] = session.waitErr.Error()
	}
}

func (s *ProcessStore) moveToFinished(session *ProcessSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, session.ID)
	s.finished[session.ID] = session
	s.pruneIfNeeded()
}

func (s *ProcessStore) Get(id string) *ProcessSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if session, ok := s.running[id]; ok {
		return session
	}
	return s.finished[id]
}

func (s *ProcessStore) List() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []map[string]any
	now := time.Now()

	for _, session := range s.running {
		session.mu.Lock()
		entry := s.sessionToMap(session, now)
		session.mu.Unlock()
		result = append(result, entry)
	}
	for _, session := range s.finished {
		session.mu.Lock()
		entry := s.sessionToMap(session, now)
		session.mu.Unlock()
		result = append(result, entry)
	}
	return result
}

func (s *ProcessStore) sessionToMap(session *ProcessSession, now time.Time) map[string]any {
	entry := map[string]any{
		"session_id":     session.ID,
		"command":        session.Command[:min(len(session.Command), 200)],
		"cwd":            session.CWD,
		"pid":            session.PID,
		"started_at":     session.startedAt.Format(time.RFC3339),
		"uptime_seconds": int(now.Sub(session.startedAt).Seconds()),
		"status":         map[bool]string{true: "exited", false: "running"}[session.exited],
		"pty":            session.PTY,
	}
	if session.exited {
		entry["exit_code"] = session.exitCode
		entry["output_preview"] = session.snapshot(200).Text
	}
	session.addOutputMetadata(entry, session.snapshot(200))
	return entry
}

func notFoundResult(id string) map[string]any {
	return map[string]any{"status": "not_found", "error": fmt.Sprintf("No process with ID %s", id)}
}

func (s *ProcessStore) Poll(id string) map[string]any {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id)
	}

	session.mu.Lock()
	exited := session.exited
	outputDone := session.outputDone
	exitCode := session.exitCode
	snapshot := session.snapshot(1000)
	draining := exited && !outputDone
	newOutput := snapshot.TotalBytes > 0 && (!exited || draining)
	metadata := make(map[string]any)
	session.addOutputMetadata(metadata, snapshot)
	session.mu.Unlock()

	var retryMs int
	if exited && !draining {
		s.resetPoll(id)
	} else {
		retryMs = s.recordPoll(id, newOutput)
	}

	result := map[string]any{
		"session_id":     session.ID,
		"command":        session.Command,
		"status":         map[bool]string{true: "exited", false: "running"}[exited],
		"pid":            session.PID,
		"uptime_seconds": int(time.Since(session.startedAt).Seconds()),
		"pty":            session.PTY,
		"output_preview": snapshot.Text,
	}
	if exited {
		result["exit_code"] = exitCode
	}
	if draining {
		result["draining"] = true
	}
	if (!exited || draining) && retryMs > 0 {
		result["retry_in_ms"] = retryMs
	}
	for key, value := range metadata {
		result[key] = value
	}
	return result
}

func (s *ProcessStore) ReadLog(id string, offset, limit int) map[string]any {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id)
	}

	session.mu.Lock()
	defer session.mu.Unlock()

	if offset < 0 || limit < 0 {
		return map[string]any{"status": "error", "error": "offset and limit must not be negative"}
	}
	snapshot := session.snapshot(maxOutputChars)
	lines := strings.Split(snapshot.Text, "\n")
	totalLines := len(lines)

	var selected []string
	if offset == 0 && limit > 0 {
		start := totalLines - limit
		if start < 0 {
			start = 0
		}
		selected = lines[start:]
	} else {
		if offset >= totalLines {
			selected = []string{}
		} else {
			end := offset + min(limit, totalLines-offset)
			selected = lines[offset:end]
		}
	}

	result := map[string]any{
		"session_id":  session.ID,
		"status":      map[bool]string{true: "exited", false: "running"}[session.exited],
		"output":      strings.Join(selected, "\n"),
		"total_lines": totalLines,
		"showing":     fmt.Sprintf("%d lines", len(selected)),
	}
	session.addOutputMetadata(result, snapshot)
	return result
}

func (s *ProcessStore) Wait(id string, timeout int) map[string]any {
	res, _ := s.WaitContext(context.Background(), id, timeout)
	return res
}

func (s *ProcessStore) WaitContext(ctx context.Context, id string, timeout int) (map[string]any, error) {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id), nil
	}

	if timeout <= 0 {
		timeout = defaultWaitTimeout
	}

	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()

	select {
	case <-session.waitDone:
		session.mu.Lock()
		defer session.mu.Unlock()
		snapshot := session.snapshot(2000)
		result := map[string]any{
			"status":    "exited",
			"exit_code": session.exitCode,
			"output":    snapshot.Text,
		}
		session.addOutputMetadata(result, snapshot)
		return result, nil
	case <-ctx.Done():
		session.mu.Lock()
		defer session.mu.Unlock()
		snapshot := session.snapshot(1000)
		result := map[string]any{
			"status":         "cancelled",
			"output":         snapshot.Text,
			"process_exited": session.exited,
		}
		if session.exited {
			result["exit_code"] = session.exitCode
		}
		session.addOutputMetadata(result, snapshot)
		return result, ctx.Err()
	case <-timer.C:
		session.mu.Lock()
		defer session.mu.Unlock()
		snapshot := session.snapshot(1000)
		result := map[string]any{
			"status":         "timeout",
			"output":         snapshot.Text,
			"timeout_note":   fmt.Sprintf("Waited %ds for process completion and output drain", timeout),
			"process_exited": session.exited,
		}
		if session.exited {
			result["exit_code"] = session.exitCode
		}
		session.addOutputMetadata(result, snapshot)
		return result, nil
	}
}

func (s *ProcessStore) Kill(id string) map[string]any {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id)
	}
	session.controlMu.Lock()
	defer session.controlMu.Unlock()

	session.mu.Lock()
	if session.exited {
		session.mu.Unlock()
		return map[string]any{"status": "already_exited", "exit_code": session.exitCode}
	}
	proc := session.process
	session.mu.Unlock()

	terminationErr := terminateProcessTree(session.PID, proc, 3*time.Second)

	result := map[string]any{"status": "killed", "session_id": session.ID}
	if terminationErr != nil {
		result["status"] = "error"
		result["warning"] = terminationErr.Error()
	}
	return result
}

// Close terminates all still-running background processes managed by the store.
func (s *ProcessStore) Close() {
	if s == nil {
		return
	}
	s.mu.RLock()
	ids := make([]string, 0, len(s.running))
	for id := range s.running {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	for _, id := range ids {
		s.Kill(id)
	}
}

func (s *ProcessStore) WriteStdin(id string, data string) map[string]any {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id)
	}

	session.stdinMu.Lock()
	defer session.stdinMu.Unlock()
	session.mu.Lock()
	if session.exited {
		session.mu.Unlock()
		return map[string]any{"status": "already_exited", "error": "Process has already finished"}
	}
	stdin := session.stdin
	session.mu.Unlock()
	if stdin == nil {
		return map[string]any{"status": "error", "error": "Stdin not available"}
	}

	if n, err := stdin.Write([]byte(data)); err != nil {
		return map[string]any{"status": "error", "error": err.Error()}
	} else if n != len(data) {
		return map[string]any{"status": "error", "error": io.ErrShortWrite.Error()}
	}
	return map[string]any{"status": "ok", "bytes_written": len(data)}
}

func (s *ProcessStore) SubmitStdin(id string, data string) map[string]any {
	return s.WriteStdin(id, data+"\n")
}

func (s *ProcessStore) SendKeys(id string, keys string) map[string]any {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id)
	}
	tokens, payload, signals, err := parseSendKeys(keys)
	if err != nil {
		return map[string]any{"status": "error", "error": err.Error()}
	}

	session.mu.Lock()
	if session.exited {
		session.mu.Unlock()
		return map[string]any{"status": "already_exited", "error": "Process has already finished"}
	}
	stdin := session.stdin
	pid := session.PID
	proc := session.process
	usePTY := session.PTY
	session.mu.Unlock()

	var warnings []string
	// Pipe stdin cannot deliver SIGINT/SIGTSTP; signal the process group.
	// A PTY already received the control bytes (C-c / C-z), so skip extra signals.
	if !usePTY {
		for _, sig := range signals {
			if err := signalProcess(pid, proc, sig); err != nil {
				warnings = append(warnings, err.Error())
			}
		}
		filtered := payload[:0]
		for _, value := range payload {
			if value != 0x03 && value != 0x1a {
				filtered = append(filtered, value)
			}
		}
		payload = filtered
	}
	if len(payload) > 0 {
		if stdin == nil {
			warnings = append(warnings, "stdin not available")
		} else {
			session.stdinMu.Lock()
			n, err := stdin.Write(payload)
			session.stdinMu.Unlock()
			if err != nil {
				warnings = append(warnings, err.Error())
			} else if n != len(payload) {
				warnings = append(warnings, io.ErrShortWrite.Error())
			}
		}
	}
	out := map[string]any{
		"status": "ok",
		"keys":   keys,
		"tokens": tokens,
	}
	if len(payload) > 0 {
		out["bytes_written"] = len(payload)
	}
	if len(signals) > 0 {
		out["signals"] = signals
	}
	if len(warnings) > 0 {
		out["warning"] = strings.Join(warnings, "; ")
	}
	return out
}

func (s *ProcessStore) CloseStdin(id string) map[string]any {
	session := s.Get(id)
	if session == nil {
		return notFoundResult(id)
	}

	session.mu.Lock()
	if session.exited {
		session.mu.Unlock()
		return map[string]any{"status": "already_exited", "error": "Process has already finished"}
	}
	if session.stdin == nil {
		session.mu.Unlock()
		return map[string]any{"status": "error", "error": "Stdin not available"}
	}

	stdin := session.stdin
	session.stdin = nil
	session.mu.Unlock()
	if err := stdin.Close(); err != nil {
		return map[string]any{"status": "error", "error": err.Error()}
	}
	return map[string]any{"status": "ok", "message": "stdin closed"}
}

func (s *ProcessStore) pruneIfNeeded() {
	now := time.Now()
	for sid, session := range s.finished {
		if now.Sub(session.startedAt) > finishedTTL {
			delete(s.finished, sid)
		}
	}

	total := len(s.running) + len(s.finished)
	if total >= maxProcesses && len(s.finished) > 0 {
		var oldestID string
		var oldestTime time.Time
		for sid, session := range s.finished {
			if oldestID == "" || session.startedAt.Before(oldestTime) {
				oldestID = sid
				oldestTime = session.startedAt
			}
		}
		if oldestID != "" {
			delete(s.finished, oldestID)
		}
	}
}

func BuildProcessTool(store *ProcessStore) *agentcore.Tool {
	return &agentcore.Tool{
		Name: "process",
		Description: strings.Join([]string{
			"Manage background processes (spawned via the 'spawn' action).",
			"Actions:",
			"  'list'  — Show all running and recently-finished processes",
			"  'spawn' — Start a new background process (returns session_id)",
			"  'poll'  — Check status and get latest output",
			"  'log'   — Read retained head/tail output with pagination (offset/limit by lines)",
			"  'wait'  — Block until process exits or timeout",
			"  'kill'  — Terminate a running process (sends SIGTERM, then SIGKILL)",
			"  'write' — Send raw data to process stdin (no newline appended)",
			"  'submit' — Send data + newline to process stdin (for answering prompts)",
			"  'send_keys' — Send key tokens (C-c, Enter, Escape) and control signals",
			"  'close' — Close stdin / send EOF",
			"",
			"Set pty=true on spawn for interactive TUI apps that need a real terminal.",
			"send_keys tokens are space-separated: 'C-c', 'C-d', 'C-z', 'Enter', 'Escape', 'Tab',",
			"or literal text. On a PTY, C-c/C-z are delivered as terminal bytes.",
			"On a pipe, C-c also sends SIGINT to the process group.",
			"",
			"For long-running tasks like dev servers, build watchers, or data processing.",
			"Output retains at most 200,000 bytes per process. Omission notices and byte counts report truncation.",
			"exit_code describes the process; output_complete/output_drain_timed_out describe pipe capture.",
		}, "\n"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"enum":        []string{"list", "spawn", "poll", "log", "wait", "kill", "write", "submit", "send_keys", "close"},
					"description": "Action to perform.",
				},
				"session_id": map[string]any{
					"type":        "string",
					"description": "Process session ID (returned by spawn). Required for all actions except 'list' and 'spawn'.",
				},
				"command": map[string]any{
					"type":        "string",
					"description": "Shell command to run (for 'spawn' action).",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "Working directory (for 'spawn' action). Defaults to current directory.",
				},
				"pty": map[string]any{
					"type":        "boolean",
					"description": "If true, spawn with a PTY (for interactive TUI apps). Unix only.",
				},
				"data": map[string]any{
					"type":        "string",
					"description": "Text to send to process stdin (for 'write' and 'submit' actions).",
				},
				"keys": map[string]any{
					"type":        "string",
					"description": "Key tokens for 'send_keys' (e.g. 'C-c', 'Enter', 'yes Enter').",
				},
				"timeout": map[string]any{
					"type":        "integer",
					"description": "Max seconds to wait (for 'wait' action). Default: 180.",
					"minimum":     1,
				},
				"offset": map[string]any{
					"type":        "integer",
					"description": "Line offset for 'log' action (0-indexed). Default: 0 (last N lines).",
					"minimum":     0,
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Max lines for 'log' action. Default: 200.",
					"minimum":     1,
				},
			},
			"required": []string{"action"},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			var params struct {
				Action    string `json:"action"`
				Keys      string `json:"keys"`
				SessionID string `json:"session_id"`
				Command   string `json:"command"`
				CWD       string `json:"cwd"`
				Data      string `json:"data"`
				PTY       bool   `json:"pty"`
				Timeout   int    `json:"timeout"`
				Offset    int    `json:"offset"`
				Limit     int    `json:"limit"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}

			switch params.Action {
			case "list":
				return map[string]any{"processes": store.List()}, nil

			case "spawn":
				if params.Command == "" {
					return nil, fmt.Errorf("command is required for spawn action")
				}
				session, err := store.Spawn(params.Command, params.CWD, params.PTY)
				if err != nil {
					return nil, fmt.Errorf("spawn failed: %w", err)
				}
				return map[string]any{
					"status":     "spawned",
					"session_id": session.ID,
					"pid":        session.PID,
					"command":    session.Command,
					"pty":        session.PTY,
				}, nil

			case "poll":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for poll action")
				}
				return store.Poll(params.SessionID), nil

			case "log":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for log action")
				}
				if params.Limit <= 0 {
					params.Limit = 200
				}
				return store.ReadLog(params.SessionID, params.Offset, params.Limit), nil

			case "wait":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for wait action")
				}
				return store.WaitContext(ctx, params.SessionID, params.Timeout)

			case "kill":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for kill action")
				}
				result := store.Kill(params.SessionID)
				store.resetPoll(params.SessionID)
				return result, nil

			case "write":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for write action")
				}
				return store.WriteStdin(params.SessionID, params.Data), nil

			case "submit":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for submit action")
				}
				return store.SubmitStdin(params.SessionID, params.Data), nil

			case "send_keys":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for send_keys action")
				}
				if strings.TrimSpace(params.Keys) == "" {
					return nil, fmt.Errorf("keys is required for send_keys action")
				}
				return store.SendKeys(params.SessionID, params.Keys), nil

			case "close":
				if params.SessionID == "" {
					return nil, fmt.Errorf("session_id is required for close action")
				}
				return store.CloseStdin(params.SessionID), nil

			default:
				return nil, fmt.Errorf("unknown action: %s (use: list, spawn, poll, log, wait, kill, write, submit, send_keys, close)", params.Action)
			}
		},
	}
}
