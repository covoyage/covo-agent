package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covo-agent/internal/evolution"
	"github.com/covoyage/covo-agent/internal/sandbox/ossandbox"
	"github.com/covoyage/covo-agent/internal/security"
)

type stdioClient struct {
	cmd              *exec.Cmd
	stdin            io.WriteCloser
	scanner          *bufio.Scanner
	stderr           *mcpStderrWriter
	mu               sync.Mutex
	writeMu          sync.Mutex
	pending          map[int64]chan<- rpcResponse
	nextID           int64
	closeMu          sync.Mutex
	closed           bool
	toolListRevision atomic.Uint64
	urls             mcpURLRouter
}

const (
	mcpStderrMaxLineBytes = 4096
	mcpStderrTailLines    = 5
	mcpStderrTailMaxChars = 512
)

// mcpStderrWriter forwards local stdio MCP server stderr lines to debug logs
// after redaction and keeps a small tail ring for startup diagnostics.
type mcpStderrWriter struct {
	mu     sync.Mutex
	server string
	logger *slog.Logger
	buf    []byte
	tail   []string
}

func newMCPStderrWriter(server string, logger *slog.Logger) *mcpStderrWriter {
	return &mcpStderrWriter{server: server, logger: logger}
}

func (w *mcpStderrWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range p {
		if b == '\n' {
			w.emitLocked(string(w.buf))
			w.buf = w.buf[:0]
			continue
		}
		w.buf = append(w.buf, b)
		if len(w.buf) >= mcpStderrMaxLineBytes {
			w.emitLocked(string(w.buf))
			w.buf = w.buf[:0]
		}
	}
	return len(p), nil
}

func (w *mcpStderrWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emitLocked(string(w.buf))
		w.buf = w.buf[:0]
	}
}

func (w *mcpStderrWriter) emitLocked(raw string) {
	line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
	if line == "" {
		return
	}
	redacted := security.RedactDiagnostic(line)
	if redacted == "" {
		return
	}
	logger := w.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Debug("mcp server stderr", "server", w.server, "output", redacted)
	if len(w.tail) >= mcpStderrTailLines {
		copy(w.tail, w.tail[1:])
		w.tail[len(w.tail)-1] = redacted
	} else {
		w.tail = append(w.tail, redacted)
	}
}

func (w *mcpStderrWriter) Tail() string {
	w.Flush()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.tail) == 0 {
		return ""
	}
	joined := strings.Join(w.tail, " | ")
	if runes := []rune(joined); len(runes) > mcpStderrTailMaxChars {
		return string(runes[:mcpStderrTailMaxChars]) + "..."
	}
	return joined
}

var safeEnvPrefixes = []string{
	"PATH", "HOME", "USER", "LANG", "LC_", "TERM", "TMPDIR", "TMP", "TEMP",
	"SHELL", "LOGNAME", "XDG_",
}

func buildSafeEnv(extra []string) []string {
	extraSet := make(map[string]bool)
	for _, e := range extra {
		name, _, _ := strings.Cut(e, "=")
		extraSet[name] = true
	}
	var env []string
	for _, e := range os.Environ() {
		name, _, _ := strings.Cut(e, "=")
		if extraSet[name] {
			continue // will be appended below with user value
		}
		upper := strings.ToUpper(name)
		for _, p := range safeEnvPrefixes {
			if strings.HasPrefix(upper, p) {
				env = append(env, e)
				break
			}
		}
	}
	env = append(env, extra...)
	return env
}

func newStdioClient(ctx context.Context, serverName, command string, args, env []string) (*stdioClient, error) {
	if err := evolution.CheckMCPCommandMalware(command, args); err != nil {
		return nil, err
	}
	if _, err := exec.LookPath(command); err != nil {
		return nil, fmt.Errorf("command not found: %s", command)
	}

	cmd := exec.Command(command, args...)
	cmd.Env = buildSafeEnv(env)
	if err := ossandbox.PrepareChildCommand(ctx, cmd); err != nil {
		return nil, fmt.Errorf("prepare MCP process: %w", err)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrWriter := newMCPStderrWriter(serverName, nil)
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command, err)
	}

	c := &stdioClient{
		cmd:     cmd,
		stdin:   stdin,
		scanner: bufio.NewScanner(stdout),
		stderr:  stderrWriter,
		pending: make(map[int64]chan<- rpcResponse),
	}
	c.scanner.Buffer(nil, 10*1024*1024)

	go c.readLoop()

	if err := c.initialize(ctx); err != nil {
		c.Close()
		if tail := c.stderrTail(); tail != "" {
			return nil, fmt.Errorf("%w (stderr: %s)", err, tail)
		}
		return nil, err
	}
	return c, nil
}

func (c *stdioClient) stderrTail() string {
	if c.stderr == nil {
		return ""
	}
	return c.stderr.Tail()
}

func (c *stdioClient) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    mcpURLCapabilities(),
		"clientInfo": map[string]string{
			"name":    "covo-agent",
			"version": "1.0",
		},
	}
	result, err := c.call(ctx, "initialize", params)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}

	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(result, &initResult); err != nil {
		return fmt.Errorf("parse initialize result: %w", err)
	}
	c.urls.negotiatedVersion(initResult.ProtocolVersion)
	return c.sendNotification("notifications/initialized", nil)
}

func (c *stdioClient) ListTools(ctx context.Context) ([]mcpToolDef, error) {
	return listMCPTools(ctx, c.call)
}

func (c *stdioClient) ToolListRevision() uint64 { return c.toolListRevision.Load() }

func (c *stdioClient) CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	// MCP 2025 stdio has no related-request ID. Serialize tool calls so a
	// server request cannot be attached to an arbitrary concurrent invocation.
	release, err := c.urls.serialize(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	result, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	return result, c.urls.required(ctx, err)
}

func (c *stdioClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("client is closed")
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if method == "tools/call" {
		call, finish := c.urls.begin(ctx, id)
		defer finish()
		if paramMap, ok := params.(map[string]any); ok {
			copied := make(map[string]any, len(paramMap)+1)
			for k, v := range paramMap {
				copied[k] = v
			}
			copied["_meta"] = map[string]any{mcpCallIDMetaKey: call.token}
			params = copied
		}
	}

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	req, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	err = c.writeRPC(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}

	timeout := 120 * time.Second

	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("client closed while waiting for response")
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		if resp.Result == nil {
			return json.RawMessage("null"), nil
		}
		return *resp.Result, nil
	case <-ctx.Done():
		if method != "initialize" {
			c.notifyCancellation(id, "request context cancelled")
		}
		return nil, ctx.Err()
	case <-time.After(timeout):
		if method != "initialize" {
			c.notifyCancellation(id, "request timed out")
		}
		return nil, fmt.Errorf("MCP call timeout (%s)", method)
	}
}

func (c *stdioClient) writeRPC(ctx context.Context, data []byte) error {
	done := make(chan error, 1)
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			done <- fmt.Errorf("client is closed")
			return
		}
		_, err := fmt.Fprintf(c.stdin, "%s\n", data)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		c.Close()
		return ctx.Err()
	}
}

func (c *stdioClient) notifyCancellation(id int64, reason string) {
	data, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: "notifications/cancelled", Params: map[string]any{"requestId": id, "reason": reason}})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.writeRPC(ctx, data)
}

func (c *stdioClient) sendNotification(method string, params any) error {
	req, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return c.writeRPC(ctx, req)
}

func (c *stdioClient) readLoop() {
	defer c.urls.close()
	for c.scanner.Scan() {
		line := c.scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var message mcpInbound
		if err := json.Unmarshal(line, &message); err != nil {
			slog.Warn("Invalid MCP stdio message")
			continue
		}
		if message.Method != "" {
			if !message.hasID() {
				if message.Method == "notifications/tools/list_changed" {
					c.toolListRevision.Add(1)
				}
				c.urls.observe(message.Method, message.Params)
			} else {
				call := c.urls.callForMeta(message.Params)
				if call == nil {
					call = c.urls.soleCall()
				}
				c.respondToServer(message, call)
			}
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}

		if resp.ID == nil {
			if resp.Method == "notifications/tools/list_changed" {
				c.toolListRevision.Add(1)
			}
			continue
		}

		c.mu.Lock()
		ch, ok := c.pending[*resp.ID]
		if ok {
			select {
			case ch <- resp:
			default:
			}
		}
		c.mu.Unlock()
	}
}

func (c *stdioClient) Close() {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.urls.close()
		return
	}
	c.closed = true

	// Drain and close all pending channels so waiting callers don't timeout
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()

	c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		c.cmd.Process.Kill()
		c.cmd.Wait()
	}
	if c.stderr != nil {
		c.stderr.Flush()
	}
}
