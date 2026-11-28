package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covo-agent/internal/evolution"
	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covo-agent/internal/sandbox/ossandbox"
	"github.com/covoyage/covo-agent/internal/security"
	"github.com/covoyage/covonaut/agentcore"
)

type MCPStore struct {
	mu              sync.Mutex
	servers         map[string]*mcpServer
	urlCallbacks    mcpURLCallbacks
	directActive    map[string]bool
	directUnmatched []string
	closed          bool
}

func (s *MCPStore) setDirectStatus(active map[string]bool, unmatched []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make(map[string]bool, len(active))
	for name, ok := range active {
		if ok {
			copied[name] = true
		}
	}
	s.directActive = copied
	s.directUnmatched = append([]string(nil), unmatched...)
}

type mcpDiscoveryGuardKey struct{}

type mcpDiscoveryGuard struct {
	source      toolSearchSource
	fingerprint [32]byte
}

func NewMCPStore() *MCPStore {
	return &MCPStore{servers: make(map[string]*mcpServer)}
}

// SplitMCPToolName parses the stable "mcp__<server>__<tool>" form.
func SplitMCPToolName(name string) (server, tool string, ok bool) {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, "mcp__")
	i := strings.Index(name, "__")
	if i <= 0 || i+2 >= len(name) {
		return "", "", false
	}
	return name[:i], name[i+2:], true
}

func MCPToolName(server, tool string) string {
	return "mcp__" + server + "__" + tool
}

// AutoConnect connects to an MCP server with the given config and stores
// it for use by the mcp tool. Returns the number of tools discovered.
func (s *MCPStore) AutoConnect(ctx context.Context, name, command string, args []string, envVarNames []string, timeoutSec int) (int, error) {
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	connectCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	// Resolve env var names to KEY=VALUE pairs from the current process
	// environment. This allows MCP servers to receive API keys etc.
	// without storing secret values in config.yaml.
	var env []string
	for _, name := range envVarNames {
		if val := os.Getenv(name); val != "" {
			env = append(env, name+"="+val)
		}
	}

	var client mcpClient
	var err error

	client, err = newStdioClient(connectCtx, name, command, args, env)
	if err != nil {
		return 0, fmt.Errorf("stdio connect: %w", err)
	}

	server := &mcpServer{
		config: mcpServerConfig{
			Name:    name,
			Command: command,
			Timeout: timeoutSec,
		},
		client: client, closeConn: client.Close, connected: true,
	}
	if err := server.refreshCatalog(connectCtx, true); err != nil {
		client.Close()
		return 0, fmt.Errorf("list tools: %w", err)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		client.Close()
		return 0, fmt.Errorf("MCP connection owner is closed")
	}
	previous := s.servers[name]
	s.servers[name] = server
	s.mu.Unlock()
	if previous != nil {
		previous.closeConn()
	}

	server.toolsMu.RLock()
	defer server.toolsMu.RUnlock()
	return len(server.tools), nil
}

func (s *MCPStore) AutoConnectConfigured(ctx context.Context, name string, cfg MCPConfig) (int, error) {
	env := make(map[string]string, len(cfg.Env)+len(cfg.EnvValues))
	for _, name := range cfg.Env {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	for name, value := range cfg.EnvValues {
		env[name] = value
	}
	result, err := handleConnect(ctx, s, mcpConnectParams{Name: name, Command: cfg.Command,
		Args: cfg.Args, Env: env, Timeout: cfg.Timeout, Transport: cfg.Transport,
		Endpoint: cfg.Endpoint, Headers: cfg.Headers})
	if err != nil {
		return 0, err
	}
	count, ok := result["tool_count"].(int)
	if !ok {
		return 0, fmt.Errorf("MCP connection returned invalid tool count")
	}
	return count, nil
}

type mcpServer struct {
	config           mcpServerConfig
	closeConn        func()
	client           mcpClient
	toolsMu          sync.RWMutex
	tools            []mcpToolDef
	auditFingerprint string
	connected        bool
	discoveryID      string
	discoveryCache   []toolSearchDefinition
	listedRevision   uint64
	catalogRevision  uint64
	refreshDone      chan struct{}
	retryAfter       time.Time
	refreshErr       error
}

func (s *MCPStore) discoveryNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for name, server := range s.servers {
		if !server.connected || server.client == nil {
			continue
		}
		server.toolsMu.RLock()
		for _, tool := range server.tools {
			if tool.Name != "" && tool.InputSchema != nil {
				names = append(names, MCPToolName(name, tool.Name))
			}
		}
		server.toolsMu.RUnlock()
	}
	return names
}

func (s *MCPStore) discoveryCatalog() ([]toolSearchDefinition, error) {
	entries, err := s.discoverySnapshot()
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return nil, fmt.Errorf("encode MCP discovery catalog: %w", err)
	}
	var snapshot []toolSearchDefinition
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&snapshot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (s *MCPStore) discoverySnapshot() ([]toolSearchDefinition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []toolSearchDefinition
	for name, server := range s.servers {
		if !server.connected || server.client == nil {
			continue
		}
		if server.discoveryID == "" {
			server.discoveryID = rand.Text()
		}
		server.toolsMu.RLock()
		if server.discoveryCache != nil {
			entries = append(entries, server.discoveryCache...)
			server.toolsMu.RUnlock()
			continue
		}
		server.toolsMu.RUnlock()
		server.toolsMu.Lock()
		definitions := make([]toolSearchDefinition, 0, len(server.tools))
		for _, tool := range server.tools {
			if tool.Name == "" || tool.InputSchema == nil {
				continue
			}
			definitions = append(definitions, toolSearchDefinition{
				ToolDefinition: agentcore.ToolDefinition{Name: MCPToolName(name, tool.Name), Description: tool.Description, Parameters: tool.InputSchema},
				RetrievalTerms: []string{name, tool.Name},
				Source:         &toolSearchSource{Server: name, Tool: tool.Name, Connection: server.discoveryID, Revision: server.catalogRevision},
				Annotations:    tool.Annotations.clone(),
			})
		}
		encoded, err := json.Marshal(definitions)
		if err != nil {
			server.toolsMu.Unlock()
			return nil, fmt.Errorf("encode MCP discovery catalog: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		var snapshot []toolSearchDefinition
		if err := decoder.Decode(&snapshot); err != nil {
			server.toolsMu.Unlock()
			return nil, err
		}
		server.discoveryCache = snapshot
		entries = append(entries, snapshot...)
		server.toolsMu.Unlock()
	}
	return entries, nil
}

type mcpServerConfig struct {
	Name    string
	Command string
	Args    []string
	Env     []string
	Timeout int
}

// MCPToolAnnotations holds standard MCP tool behavior hints from tools/list.
type MCPToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// IsReadOnly gives readOnlyHint: true precedence over destructiveHint and
// openWorldHint, matching MCP annotation semantics for automatic modes.
func (a *MCPToolAnnotations) IsReadOnly() bool {
	return a != nil && a.ReadOnlyHint != nil && *a.ReadOnlyHint
}

func (a *MCPToolAnnotations) clone() *MCPToolAnnotations {
	if a == nil {
		return nil
	}
	cp := *a
	if a.ReadOnlyHint != nil {
		v := *a.ReadOnlyHint
		cp.ReadOnlyHint = &v
	}
	if a.DestructiveHint != nil {
		v := *a.DestructiveHint
		cp.DestructiveHint = &v
	}
	if a.IdempotentHint != nil {
		v := *a.IdempotentHint
		cp.IdempotentHint = &v
	}
	if a.OpenWorldHint != nil {
		v := *a.OpenWorldHint
		cp.OpenWorldHint = &v
	}
	return &cp
}

type mcpToolDef struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema map[string]any      `json:"input_schema"`
	Annotations *MCPToolAnnotations `json:"annotations,omitempty"`
}

func (definition *mcpToolDef) UnmarshalJSON(data []byte) error {
	var wire struct {
		Name         string              `json:"name"`
		Description  string              `json:"description"`
		InputSchema  map[string]any      `json:"inputSchema"`
		LegacySchema map[string]any      `json:"input_schema"`
		Annotations  *MCPToolAnnotations `json:"annotations"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if wire.InputSchema == nil {
		wire.InputSchema = wire.LegacySchema
	}
	*definition = mcpToolDef{
		Name:        wire.Name,
		Description: wire.Description,
		InputSchema: wire.InputSchema,
		Annotations: wire.Annotations,
	}
	return nil
}

// mcpClient is the interface for MCP transport clients.
type mcpClient interface {
	ListTools(ctx context.Context) ([]mcpToolDef, error)
	CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
	Close()
}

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

type httpClient struct {
	endpoint              string
	httpCli               *http.Client
	sessionID             string
	managedSession        bool
	mu                    sync.Mutex
	reconnectMu           sync.Mutex
	nextID                int64
	closeMu               sync.Mutex
	closed                bool
	sessionExpired        bool
	sessionCtx            context.Context
	sessionCancel         context.CancelFunc
	deletedSessions       map[string]bool
	headers               map[string]string
	toolListRevision      atomic.Uint64
	streamCancel          context.CancelFunc
	protocolVersion       string
	urls                  *mcpURLRouter
	notificationMu        sync.Mutex
	notificationAttempted bool
}

type mcpHTTPSessionExpiredError struct {
	detail string
}

func (e *mcpHTTPSessionExpiredError) Error() string {
	if e.detail != "" {
		return "MCP HTTP session expired (HTTP 404): " + e.detail
	}
	return "MCP HTTP session expired (HTTP 404)"
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *int64           `json:"id,omitempty"`
	Result  *json.RawMessage `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
	Method  string           `json:"method,omitempty"`
}

type rpcError struct {
	Code     int             `json:"code"`
	Message  string          `json:"message"`
	Data     json.RawMessage `json:"data,omitempty"`
	evidence rollout.EvidencePayload
}

func (e *rpcError) Error() string { return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message) }

func (e *rpcError) UnmarshalJSON(data []byte) error {
	var fields struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	e.Code, e.Message = fields.Code, fields.Message
	e.Data = fields.Data
	e.evidence = rollout.CaptureEvidencePayload(data)
	if e.Code == -32042 {
		e.Message = "URL elicitation required"
		e.evidence.Data = nil
		e.evidence.Captured = false
		e.evidence.OmittedReason = "out_of_band_url_interaction"
	}
	return nil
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

// --- HTTP MCP Client ---

func newHTTPClient(ctx context.Context, endpoint string, headers map[string]string) (*httpClient, error) {
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	c := &httpClient{
		endpoint:        strings.TrimRight(endpoint, "/"),
		httpCli:         &http.Client{Timeout: 120 * time.Second},
		headers:         headers,
		sessionCtx:      sessionCtx,
		sessionCancel:   sessionCancel,
		deletedSessions: make(map[string]bool),
		urls:            &mcpURLRouter{},
	}
	if err := c.initialize(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *httpClient) urlRouter() *mcpURLRouter {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.urls == nil {
		c.urls = &mcpURLRouter{}
	}
	return c.urls
}

func (c *httpClient) activeSessionContextLocked() context.Context {
	if c.sessionCtx == nil {
		c.sessionCtx, c.sessionCancel = context.WithCancel(context.Background())
	}
	return c.sessionCtx
}

func (c *httpClient) deleteSessionOnce(sid, proto string) {
	if sid == "" || c.httpCli == nil {
		return
	}
	c.mu.Lock()
	if c.deletedSessions == nil {
		c.deletedSessions = make(map[string]bool)
	}
	if c.deletedSessions[sid] {
		c.mu.Unlock()
		return
	}
	c.deletedSessions[sid] = true
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("Mcp-Session-Id", sid)
	if proto != "" {
		req.Header.Set("Mcp-Protocol-Version", proto)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpCli.Do(req)
	if err == nil && resp != nil {
		resp.Body.Close()
	}
}

func (c *httpClient) expireSession(expiredSID, detail string) error {
	var oldURLs *mcpURLRouter
	expired := false
	c.mu.Lock()
	if !c.closed && expiredSID != "" && c.sessionID == expiredSID {
		if c.deletedSessions == nil {
			c.deletedSessions = make(map[string]bool)
		}
		c.deletedSessions[expiredSID] = true
		c.sessionID = ""
		c.managedSession = false
		c.protocolVersion = ""
		c.sessionExpired = true
		c.notificationAttempted = false
		if c.streamCancel != nil {
			c.streamCancel()
			c.streamCancel = nil
		}
		if c.sessionCancel != nil {
			c.sessionCancel()
		}
		c.sessionCtx, c.sessionCancel = context.WithCancel(context.Background())
		oldURLs = c.urls
		c.urls = &mcpURLRouter{}
		c.toolListRevision.Add(1)
		expired = true
	}
	c.mu.Unlock()
	if oldURLs != nil {
		oldURLs.close()
	}
	if expired || expiredSID != "" {
		return &mcpHTTPSessionExpiredError{detail: detail}
	}
	return fmt.Errorf("HTTP 404: %s", detail)
}

func (c *httpClient) reconnectIfExpired(ctx context.Context) (bool, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, fmt.Errorf("client is closed")
	}
	needReconnect := c.sessionExpired
	c.mu.Unlock()
	if !needReconnect {
		return false, nil
	}

	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false, fmt.Errorf("client is closed")
	}
	if !c.sessionExpired {
		c.mu.Unlock()
		return false, nil
	}
	c.mu.Unlock()

	if err := c.initialize(ctx); err != nil {
		return false, err
	}
	c.mu.Lock()
	if c.closed {
		abandonedSID := ""
		proto := c.protocolVersion
		if c.managedSession {
			abandonedSID = c.sessionID
		}
		c.sessionID = ""
		c.managedSession = false
		c.mu.Unlock()
		c.deleteSessionOnce(abandonedSID, proto)
		return false, fmt.Errorf("client is closed")
	}
	c.sessionExpired = false
	c.mu.Unlock()
	return true, nil
}

func (c *httpClient) initialize(ctx context.Context) (initErr error) {
	var assignedSID, assignedProto string
	defer func() {
		if initErr == nil {
			return
		}
		c.mu.Lock()
		if assignedSID == "" && c.managedSession {
			assignedSID = c.sessionID
		}
		if assignedProto == "" {
			assignedProto = c.protocolVersion
		}
		if assignedSID != "" && c.sessionID == assignedSID {
			c.sessionID = ""
			c.managedSession = false
			if !c.closed {
				c.sessionExpired = true
			}
		}
		if c.streamCancel != nil {
			c.streamCancel()
			c.streamCancel = nil
		}
		c.mu.Unlock()
		if assignedSID != "" {
			c.deleteSessionOnce(assignedSID, assignedProto)
		}
	}()

	params := map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    mcpURLCapabilities(),
		"clientInfo": map[string]string{
			"name":    "covo-agent",
			"version": "1.0",
		},
	}
	result, err := c.call(ctx, "initialize", params)
	c.mu.Lock()
	if c.managedSession {
		assignedSID = c.sessionID
	}
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools struct {
				ListChanged bool `json:"listChanged"`
			} `json:"tools"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(result, &initResult); err != nil {
		return fmt.Errorf("parse initialize result: %w", err)
	}
	assignedProto = initResult.ProtocolVersion
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return fmt.Errorf("client is closed")
	}
	c.protocolVersion = initResult.ProtocolVersion
	urls := c.urls
	if urls == nil {
		urls = &mcpURLRouter{}
		c.urls = urls
	}
	c.mu.Unlock()
	urls.negotiatedVersion(initResult.ProtocolVersion)
	if err := c.sendHTTPNotification(ctx, "notifications/initialized", nil); err != nil {
		return fmt.Errorf("notify initialized: %w", err)
	}
	if initResult.Capabilities.Tools.ListChanged {
		return c.startNotifications(ctx)
	}
	return nil
}

func (c *httpClient) ListTools(ctx context.Context) ([]mcpToolDef, error) {
	recovered, err := c.reconnectIfExpired(ctx)
	if err != nil {
		return nil, err
	}
	tools, err := listMCPTools(ctx, c.call)
	var expiredErr *mcpHTTPSessionExpiredError
	if err != nil && !recovered && errors.As(err, &expiredErr) {
		if _, recErr := c.reconnectIfExpired(ctx); recErr != nil {
			return nil, recErr
		}
		return listMCPTools(ctx, c.call)
	}
	return tools, err
}

func (c *httpClient) ToolListRevision() uint64 { return c.toolListRevision.Load() }

func (c *httpClient) CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	if _, err := c.reconnectIfExpired(ctx); err != nil {
		return nil, err
	}
	callbacks, _ := ctx.Value(mcpURLContextKey{}).(mcpURLCallbacks)
	if callbacks.request != nil {
		if err := c.ensureURLNotifications(ctx); err != nil {
			return nil, err
		}
	}
	urls := c.urlRouter()
	result, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	return result, urls.required(ctx, err)
}

func (c *httpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("client is closed")
	}
	if c.sessionExpired && method != "initialize" {
		c.mu.Unlock()
		return nil, &mcpHTTPSessionExpiredError{detail: "session awaiting recovery"}
	}
	c.nextID++
	id := c.nextID
	sessionID := c.sessionID
	protocolVersion := c.protocolVersion
	if method == "initialize" {
		sessionID = ""
		protocolVersion = ""
	}
	reqSessionCtx := c.activeSessionContextLocked()
	if c.urls == nil {
		c.urls = &mcpURLRouter{}
	}
	urls := c.urls
	c.mu.Unlock()

	reqCtx, cancelReq := context.WithCancel(ctx)
	stopSessionWatch := context.AfterFunc(reqSessionCtx, cancelReq)
	defer func() {
		stopSessionWatch()
		cancelReq()
	}()

	var origin *mcpURLCall
	if method == "tools/call" {
		call, finish := urls.begin(reqCtx, id)
		origin = call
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

	reqBody, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, "POST", c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		httpReq.Header.Set("Mcp-Session-Id", sessionID)
	}
	if protocolVersion != "" {
		httpReq.Header.Set("Mcp-Protocol-Version", protocolVersion)
	}
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := c.httpCli.Do(httpReq)
	if err != nil {
		if reqSessionCtx.Err() != nil && ctx.Err() == nil {
			return nil, &mcpHTTPSessionExpiredError{detail: "in-flight request aborted after session expired"}
		}
		if (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)) && method != "initialize" {
			c.notifyCancellation(id)
		}
		return nil, fmt.Errorf("HTTP POST: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound && sessionID != "" && method != "initialize" {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, c.expireSession(sessionID, strings.TrimSpace(string(body)))
	}

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		if sessionID != "" && sid != sessionID {
			urls.close()
			return nil, fmt.Errorf("MCP response changed the bound session")
		}
		c.mu.Lock()
		c.sessionID = sid
		if method == "initialize" {
			c.managedSession = true
		}
		c.mu.Unlock()
	}
	if resp.StatusCode == http.StatusOK && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		var response rpcResponse
		err := readMCPSSE(resp.Body, func(data []byte) (bool, error) {
			var inbound mcpInbound
			if err := json.Unmarshal(data, &inbound); err != nil {
				return false, err
			}
			if inbound.Method != "" {
				if inbound.hasID() {
					c.respondToServer(inbound, origin)
				} else {
					c.observeNotification(inbound.Method)
					urls.observe(inbound.Method, inbound.Params)
				}
				return false, nil
			}
			var message rpcResponse
			if err := json.Unmarshal(data, &message); err != nil {
				return false, err
			}
			if message.ID == nil {
				return false, fmt.Errorf("MCP response has no ID")
			}
			if *message.ID == id {
				response = message
				return true, nil
			}
			return false, nil
		})
		if err != nil {
			if reqSessionCtx.Err() != nil && ctx.Err() == nil {
				return nil, &mcpHTTPSessionExpiredError{detail: "in-flight stream aborted after session expired"}
			}
			if method != "initialize" && (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)) {
				c.notifyCancellation(id)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("read MCP event stream: %w", err)
		}
		if response.ID == nil {
			return nil, fmt.Errorf("MCP event stream ended without a response")
		}
		if response.Error != nil {
			return nil, response.Error
		}
		if response.Result == nil {
			return json.RawMessage("null"), nil
		}
		return *response.Result, nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if reqSessionCtx.Err() != nil && ctx.Err() == nil {
			return nil, &mcpHTTPSessionExpiredError{detail: "in-flight read aborted after session expired"}
		}
		if (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)) && method != "initialize" {
			c.notifyCancellation(id)
		}
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var rpcResp rpcResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}
	if rpcResp.Method != "" || rpcResp.ID == nil || *rpcResp.ID != id {
		return nil, fmt.Errorf("MCP HTTP response does not match the originating request")
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	if rpcResp.Result == nil {
		return json.RawMessage("null"), nil
	}
	return *rpcResp.Result, nil
}

func (c *httpClient) Close() {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	c.mu.Lock()
	c.closed = true
	sid := ""
	if c.managedSession {
		sid = c.sessionID
	}
	proto := c.protocolVersion
	c.sessionID = ""
	c.managedSession = false
	if c.streamCancel != nil {
		c.streamCancel()
		c.streamCancel = nil
	}
	if c.sessionCancel != nil {
		c.sessionCancel()
	}
	urls := c.urls
	c.mu.Unlock()
	if urls != nil {
		urls.close()
	}
	c.deleteSessionOnce(sid, proto)
}

func (c *httpClient) notifyCancellation(id int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.sendHTTPNotification(ctx, "notifications/cancelled", map[string]any{"requestId": id, "reason": "request cancelled"}); err != nil {
		slog.Warn("MCP cancellation notification failed", "error", security.ErrorSummary(err))
	}
}

func (c *httpClient) sendHTTPNotification(ctx context.Context, method string, params any) error {
	data, err := json.Marshal(rpcRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	return c.postHTTPMessage(ctx, data)
}

func (c *httpClient) postHTTPMessage(ctx context.Context, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.mu.Lock()
	sessionID := c.sessionID
	protocolVersion := c.protocolVersion
	c.mu.Unlock()
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if protocolVersion != "" {
		req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	}
	for name, value := range c.headers {
		req.Header.Set(name, value)
	}
	resp, err := c.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && sessionID != "" {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return c.expireSession(sessionID, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("MCP client message: HTTP %d", resp.StatusCode)
	}
	return nil
}

func buildMCPTool(store *MCPStore) *agentcore.Tool {
	return &agentcore.Tool{
		Name: "mcp",
		Description: strings.Join([]string{
			"Manage MCP (Model Context Protocol) server connections and call their tools.",
			"MCP servers provide additional capabilities like filesystem access, GitHub",
			"operations, database queries, and more.",
			"",
			"Actions:",
			"- connect:   Connect to an MCP server and discover its tools",
			"- disconnect: Disconnect from a server",
			"- list:      List connected servers and their available tools",
			"- call:      Call a specific tool on a connected server",
			"- refresh:   Re-discover tools from a server",
			"",
			"Transport (connect action):",
			"- stdio (default): Spawn a local subprocess (command + args)",
			"- http:           Connect to a remote MCP HTTP endpoint (endpoint URL)",
			"",
			"Example connect (stdio):",
			`  {"action":"connect","name":"fs","command":"npx","args":["-y","@modelcontextprotocol/server-filesystem","/tmp"]}`,
			"",
			"Example connect (http):",
			`  {"action":"connect","name":"remote","transport":"http","endpoint":"http://localhost:3000/mcp","headers":{"Authorization":"Bearer token"}}`,
			"",
			"Example call:",
			`  {"action":"call","server":"fs","tool":"read_file","arguments":{"path":"/tmp/test.txt"}}`,
		}, "\n"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{
					"type":        "string",
					"description": "Operation: connect, disconnect, list, call, refresh",
					"enum":        []string{"connect", "disconnect", "list", "call", "refresh"},
				},
				"name": map[string]any{
					"type":        "string",
					"description": "Server name (required for connect, disconnect, refresh)",
				},
				"transport": map[string]any{
					"type":        "string",
					"description": "Transport: 'stdio' (default) or 'http'",
					"enum":        []string{"stdio", "http"},
				},
				"endpoint": map[string]any{
					"type":        "string",
					"description": "MCP HTTP endpoint URL (required for http transport)",
				},
				"headers": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"description":          "Optional HTTP headers for http transport",
				},
				"command": map[string]any{
					"type":        "string",
					"description": "MCP server command (required for stdio connect, e.g. 'npx', 'uvx')",
				},
				"args": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Command arguments for stdio connect",
				},
				"env": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"description":          "Optional environment variables for the server process",
				},
				"timeout": map[string]any{
					"type":        "integer",
					"description": "Tool call timeout in seconds (default: 120)",
				},
				"server": map[string]any{
					"type":        "string",
					"description": "Server name to call a tool on (required for call)",
				},
				"tool": map[string]any{
					"type":        "string",
					"description": "Tool name to call (required for call)",
				},
				"arguments": map[string]any{
					"type":        "object",
					"description": "Arguments to pass to the tool (required for call)",
				},
			},
			"required": []string{"action"},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			var params struct {
				Action    string            `json:"action"`
				Name      string            `json:"name"`
				Transport string            `json:"transport"`
				Endpoint  string            `json:"endpoint"`
				Headers   map[string]string `json:"headers"`
				Command   string            `json:"command"`
				Args      []string          `json:"args"`
				Env       map[string]string `json:"env"`
				Timeout   int               `json:"timeout"`
				Server    string            `json:"server"`
				Tool      string            `json:"tool"`
				Arguments map[string]any    `json:"arguments"`
			}
			decoder := json.NewDecoder(bytes.NewReader(args))
			decoder.UseNumber()
			if err := decoder.Decode(&params); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}

			if params.Action == "" && strings.Contains(params.Name, "__") {
				params.Action = "call"
			}
			if server, tool, ok := SplitMCPToolName(params.Tool); ok && params.Server == "" {
				params.Server = server
				params.Tool = tool
			}
			if server, tool, ok := SplitMCPToolName(params.Name); ok && params.Action == "call" && params.Server == "" {
				params.Server = server
				params.Tool = tool
			}

			switch params.Action {
			case "connect":
				return handleConnect(ctx, store, params)
			case "disconnect":
				return handleDisconnect(store, params)
			case "list":
				if err := store.refreshCatalogs(ctx); err != nil {
					return nil, err
				}
				return handleList(store)
			case "call":
				return handleCall(ctx, store, params)
			case "refresh":
				return handleRefresh(ctx, store, params)
			default:
				return nil, fmt.Errorf("unknown action: %s", params.Action)
			}
		},
	}
}

type mcpConnectParams struct {
	Action    string            `json:"action"`
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	Endpoint  string            `json:"endpoint"`
	Headers   map[string]string `json:"headers"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Timeout   int               `json:"timeout"`
	Server    string            `json:"server"`
	Tool      string            `json:"tool"`
	Arguments map[string]any    `json:"arguments"`
}

func handleConnect(ctx context.Context, store *MCPStore, params mcpConnectParams) (map[string]any, error) {
	if params.Name == "" {
		return nil, fmt.Errorf("name is required for connect")
	}

	transport := params.Transport
	if transport == "" {
		transport = "stdio"
	}

	timeout := 120
	if params.Timeout > 0 {
		timeout = params.Timeout
	}

	var client mcpClient
	var err error

	switch transport {
	case "http":
		if params.Endpoint == "" {
			return nil, fmt.Errorf("endpoint is required for http transport")
		}
		connectCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		defer cancel()
		client, err = newHTTPClient(connectCtx, params.Endpoint, params.Headers)
		if err != nil {
			return nil, fmt.Errorf("connect to MCP HTTP server %q: %w", params.Name, err)
		}
	case "stdio":
		if params.Command == "" {
			return nil, fmt.Errorf("command is required for stdio transport")
		}
		var env []string
		for k, v := range params.Env {
			env = append(env, fmt.Sprintf("%s=%s", k, v))
		}
		connectCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		defer cancel()
		client, err = newStdioClient(connectCtx, params.Name, params.Command, params.Args, env)
		if err != nil {
			return nil, fmt.Errorf("connect to MCP server %q: %w", params.Name, err)
		}
	default:
		return nil, fmt.Errorf("unknown transport %q (supported: stdio, http)", transport)
	}

	server := &mcpServer{
		config: mcpServerConfig{
			Name:    params.Name,
			Command: params.Command,
			Args:    params.Args,
			Env:     nil,
			Timeout: timeout,
		},
		closeConn: client.Close, client: client, connected: true,
	}
	listCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	if err := server.refreshCatalog(listCtx, true); err != nil {
		client.Close()
		return nil, fmt.Errorf("list tools from %q: %w", params.Name, err)
	}
	store.mu.Lock()
	if store.closed {
		store.mu.Unlock()
		client.Close()
		return nil, fmt.Errorf("MCP connection owner is closed")
	}
	previous := store.servers[params.Name]
	store.servers[params.Name] = server
	store.mu.Unlock()
	if previous != nil {
		previous.closeConn()
	}

	server.toolsMu.RLock()
	defer server.toolsMu.RUnlock()
	var toolNames []string
	for _, t := range server.tools {
		toolNames = append(toolNames, t.Name)
	}

	return map[string]any{
		"status":     "connected",
		"server":     params.Name,
		"transport":  transport,
		"tool_count": len(server.tools),
		"tools":      toolNames,
	}, nil
}

func handleDisconnect(store *MCPStore, params struct {
	Action    string            `json:"action"`
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	Endpoint  string            `json:"endpoint"`
	Headers   map[string]string `json:"headers"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Timeout   int               `json:"timeout"`
	Server    string            `json:"server"`
	Tool      string            `json:"tool"`
	Arguments map[string]any    `json:"arguments"`
}) (any, error) {
	name := params.Name
	if name == "" {
		name = params.Server
	}
	if name == "" {
		return nil, fmt.Errorf("name or server is required for disconnect")
	}

	store.mu.Lock()
	server, ok := store.servers[name]
	if ok {
		delete(store.servers, name)
	}
	store.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("server %q not found", name)
	}

	server.closeConn()
	return map[string]string{"status": "disconnected", "server": name}, nil
}

func handleList(store *MCPStore) (any, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	if len(store.servers) == 0 {
		return map[string]any{
			"status":  "ok",
			"servers": []string{},
			"message": "No MCP servers connected. Use the connect action to connect to one.",
		}, nil
	}

	type toolInfo struct {
		Name        string              `json:"name"`
		Description string              `json:"description,omitempty"`
		InputSchema map[string]any      `json:"input_schema,omitempty"`
		Annotations *MCPToolAnnotations `json:"annotations,omitempty"`
		Direct      bool                `json:"direct,omitempty"`
	}
	type serverInfo struct {
		Name        string     `json:"name"`
		Command     string     `json:"command"`
		ToolCount   int        `json:"tool_count"`
		DirectCount int        `json:"direct_count,omitempty"`
		DirectTools []string   `json:"direct_tools,omitempty"`
		Tools       []toolInfo `json:"tools"`
		Revision    uint64     `json:"revision"`
	}

	var servers []serverInfo
	for _, s := range store.servers {
		s.toolsMu.RLock()
		tools := s.tools
		revision := s.catalogRevision
		s.toolsMu.RUnlock()

		var infos []toolInfo
		var directTools []string
		for _, t := range tools {
			fullName := MCPToolName(s.config.Name, t.Name)
			direct := store.directActive[fullName]
			if direct {
				directTools = append(directTools, fullName)
			}
			infos = append(infos, toolInfo{
				Name:        fullName,
				Description: t.Description,
				InputSchema: t.InputSchema,
				Annotations: t.Annotations.clone(),
				Direct:      direct,
			})
		}
		sort.Strings(directTools)
		servers = append(servers, serverInfo{
			Name:        s.config.Name,
			Command:     s.config.Command,
			ToolCount:   len(tools),
			DirectCount: len(directTools),
			DirectTools: directTools,
			Tools:       infos,
			Revision:    revision,
		})
	}

	resp := map[string]any{
		"status":       "ok",
		"server_count": len(servers),
		"servers":      servers,
	}
	if len(store.directUnmatched) > 0 {
		resp["unmatched_direct_tools"] = append([]string(nil), store.directUnmatched...)
	}
	return resp, nil
}

func handleCall(ctx context.Context, store *MCPStore, params struct {
	Action    string            `json:"action"`
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	Endpoint  string            `json:"endpoint"`
	Headers   map[string]string `json:"headers"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Timeout   int               `json:"timeout"`
	Server    string            `json:"server"`
	Tool      string            `json:"tool"`
	Arguments map[string]any    `json:"arguments"`
}) (any, error) {
	guard, guarded := ctx.Value(mcpDiscoveryGuardKey{}).(mcpDiscoveryGuard)
	if !guarded {
		if server, tool, ok := SplitMCPToolName(params.Tool); ok && (params.Server == "" || strings.HasPrefix(params.Tool, "mcp__")) {
			params.Server = server
			params.Tool = tool
		}
	}
	if params.Server == "" {
		return nil, fmt.Errorf("server is required for call")
	}
	if params.Tool == "" {
		return nil, fmt.Errorf("tool is required for call")
	}

	store.mu.Lock()
	server, ok := store.servers[params.Server]
	store.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("server %q not connected — use connect action first", params.Server)
	}
	if err := server.refreshCatalog(ctx, false); err != nil {
		return nil, err
	}
	store.mu.Lock()
	if store.servers[params.Server] != server {
		store.mu.Unlock()
		return nil, fmt.Errorf("schema_changed: MCP connection was removed or replaced; discover the tool again")
	}
	var checkedGuard *mcpDiscoveryGuard
	if guarded {
		checkedGuard = &guard
	}
	admission, admissionErr := server.admitEvidence(ctx, params.Server, params.Tool, params.Arguments, checkedGuard)
	store.mu.Unlock()
	if admissionErr != nil {
		return nil, admissionErr
	}

	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}

	timeout := server.config.Timeout
	if timeout <= 0 {
		timeout = 120
	}
	if params.Timeout > 0 {
		timeout = params.Timeout
	}

	callCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	store.mu.Lock()
	callbacks := store.urlCallbacks
	store.mu.Unlock()
	callCtx = context.WithValue(callCtx, mcpURLContextKey{}, callbacks)

	evidence, err := rollout.BeginMCPEvidence(ctx, admission)
	if err != nil {
		return nil, err
	}
	result, err := server.client.CallTool(callCtx, params.Tool, params.Arguments)
	var nativeError *rpcError
	var rpcEvidence *rollout.EvidencePayload
	if errors.As(err, &nativeError) && nativeError.evidence.SHA256 != "" {
		rpcEvidence = &nativeError.evidence
	}
	if evidenceErr := evidence.Finish(result, err, rpcEvidence); evidenceErr != nil {
		return nil, errors.Join(err, evidenceErr)
	}
	if err != nil {
		return nil, fmt.Errorf("call tool %q on %q: %w", params.Tool, params.Server, err)
	}

	var toolResult struct {
		Content []struct {
			Type string           `json:"type"`
			Text string           `json:"text,omitempty"`
			Data *json.RawMessage `json:"data,omitempty"`
		} `json:"content"`
		IsError bool `json:"isError,omitempty"`
	}

	output := string(result)
	if err := json.Unmarshal(result, &toolResult); err == nil {
		var textParts []string
		for _, c := range toolResult.Content {
			if c.Text != "" {
				textParts = append(textParts, c.Text)
			}
		}
		if len(textParts) > 0 {
			output = strings.Join(textParts, "\n")
		}
		if toolResult.IsError {
			return map[string]any{
				"status":  "error",
				"output":  output,
				"isError": true,
			}, nil
		}
	}

	return map[string]any{
		"status": "ok",
		"output": output,
	}, nil
}

func handleRefresh(ctx context.Context, store *MCPStore, params struct {
	Action    string            `json:"action"`
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	Endpoint  string            `json:"endpoint"`
	Headers   map[string]string `json:"headers"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Timeout   int               `json:"timeout"`
	Server    string            `json:"server"`
	Tool      string            `json:"tool"`
	Arguments map[string]any    `json:"arguments"`
}) (any, error) {
	name := params.Name
	if name == "" {
		name = params.Server
	}
	if name == "" {
		return nil, fmt.Errorf("name or server is required for refresh")
	}

	store.mu.Lock()
	server, ok := store.servers[name]
	store.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("server %q not connected", name)
	}

	if err := server.refreshCatalog(ctx, true); err != nil {
		return nil, fmt.Errorf("refresh tools from %q: %w", name, err)
	}
	store.mu.Lock()
	if store.servers[name] != server {
		store.mu.Unlock()
		return nil, fmt.Errorf("schema_changed: MCP connection was replaced during refresh")
	}
	server.toolsMu.RLock()
	store.mu.Unlock()
	defer server.toolsMu.RUnlock()
	var toolNames []string
	for _, t := range server.tools {
		toolNames = append(toolNames, t.Name)
	}

	return map[string]any{
		"status":     "refreshed",
		"server":     name,
		"tool_count": len(server.tools),
		"tools":      toolNames,
		"revision":   server.catalogRevision,
	}, nil
}
