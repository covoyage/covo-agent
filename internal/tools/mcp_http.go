package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covo-agent/internal/security"
)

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

// --- HTTP MCP Client ---

func newHTTPClient(ctx context.Context, endpoint string, headers map[string]string) (*httpClient, error) {
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	c := &httpClient{
		endpoint:        strings.TrimRight(endpoint, "/"),
		httpCli:         newMCPHTTPClient(),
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

func newMCPHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 120 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			if !mcpSameOrigin(via[len(via)-1].URL, req.URL) {
				return fmt.Errorf("MCP HTTP redirect to a different origin is not allowed")
			}
			if len(via) >= 10 {
				return fmt.Errorf("MCP HTTP stopped after 10 redirects")
			}
			return nil
		},
	}
}

func mcpSameOrigin(first, second *url.URL) bool {
	if first == nil || second == nil {
		return false
	}
	normalize := func(value *url.URL) (string, string, string, bool) {
		if value.Hostname() == "" || value.Opaque != "" {
			return "", "", "", false
		}
		scheme := strings.ToLower(value.Scheme)
		port := value.Port()
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			port = ""
		}
		return scheme, strings.ToLower(value.Hostname()), port, true
	}
	firstScheme, firstHost, firstPort, firstOK := normalize(first)
	secondScheme, secondHost, secondPort, secondOK := normalize(second)
	return firstOK && secondOK && firstScheme == secondScheme && firstHost == secondHost && firstPort == secondPort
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
