package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/rollout"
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
