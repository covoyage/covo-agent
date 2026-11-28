package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/covoyage/covo-agent/internal/security"
)

func readMCPSSE(reader io.Reader, receive func([]byte) (bool, error)) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, 10*1024*1024)
	var data []string
	size := 0
	deliver := func() (bool, error) {
		if len(data) == 0 {
			return false, nil
		}
		message := strings.Join(data, "\n")
		data = nil
		size = 0
		return receive([]byte(message))
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			done, err := deliver()
			if err != nil || done {
				return err
			}
			continue
		}
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			size += len(value)
			if size > 10*1024*1024 {
				return fmt.Errorf("MCP SSE event exceeds 10 MiB")
			}
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	_, err := deliver()
	return err
}

func (c *httpClient) observeNotification(method string) {
	if method == "notifications/tools/list_changed" {
		c.toolListRevision.Add(1)
	}
}

func (c *httpClient) notificationStream(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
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
		return nil, err
	}
	if resp.StatusCode == http.StatusMethodNotAllowed {
		resp.Body.Close()
		return nil, nil // GET streams are optional; POST responses can still carry notifications.
	}
	if resp.StatusCode == http.StatusNotFound && sessionID != "" {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, c.expireSession(sessionID, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		resp.Body.Close()
		return nil, fmt.Errorf("MCP notification stream requires HTTP 200 text/event-stream, received HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func (c *httpClient) startNotifications(connectCtx context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(connectCtx, cancel)
	resp, err := c.notificationStream(ctx)
	stop()
	if err != nil || resp == nil || ctx.Err() != nil {
		cancel()
		if resp != nil {
			resp.Body.Close()
		}
		if err != nil {
			return fmt.Errorf("open MCP notification stream: %w", err)
		}
		if connectCtx.Err() != nil {
			return connectCtx.Err()
		}
		return nil
	}
	c.mu.Lock()
	c.streamCancel = cancel
	c.mu.Unlock()
	go func() {
		defer cancel()
		for {
			if resp != nil {
				err = readMCPSSE(resp.Body, func(data []byte) (bool, error) {
					var message mcpInbound
					if err := json.Unmarshal(data, &message); err != nil {
						return false, fmt.Errorf("parse MCP notification: %w", err)
					}
					if !message.hasID() {
						c.observeNotification(message.Method)
						c.urlRouter().observe(message.Method, message.Params)
					} else if message.Method != "" {
						// A GET stream has no implicit POST owner; associate only
						// when the server explicitly echoes our call correlation _meta.
						c.respondToServer(message, c.urlRouter().callForMeta(message.Params))
					}

					return false, nil
				})
				resp.Body.Close()
				resp = nil
			}
			if ctx.Err() != nil {
				return
			}
			c.toolListRevision.Add(1)
			if err == nil {
				err = io.EOF
			}
			slog.Warn("MCP notification stream interrupted; reconnecting", "error", security.ErrorSummary(err))
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			// Invalidate catalogs fetched while the stream was disconnected.
			c.toolListRevision.Add(1)
			resp, err = c.notificationStream(ctx)
			if err == nil && resp == nil {
				return
			}
		}
	}()
	return nil
}

func (c *httpClient) ensureURLNotifications(ctx context.Context) error {
	c.notificationMu.Lock()
	defer c.notificationMu.Unlock()
	c.mu.Lock()
	started := c.streamCancel != nil || c.notificationAttempted
	c.mu.Unlock()
	if started {
		return nil
	}
	if err := c.startNotifications(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	c.notificationAttempted = true
	c.mu.Unlock()
	return nil
}

func (c *stdioClient) respondToServer(message mcpInbound, call *mcpURLCall) {
	call, finish := c.urls.bindServerCall(message, call)
	go func() {
		defer finish()
		data, err := c.urls.inbound(message, call)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err == nil {
			err = c.writeRPC(ctx, data)
		}
		if err != nil {
			slog.Warn("MCP stdio server-request response failed", "error", security.ErrorSummary(err))
		}
	}()
}

func (c *httpClient) respondToServer(message mcpInbound, call *mcpURLCall) {
	urls := c.urlRouter()
	call, finish := urls.bindServerCall(message, call)
	go func() {
		defer finish()
		data, err := urls.inbound(message, call)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err == nil {
			err = c.postHTTPMessage(ctx, data)
		}
		if err != nil {
			slog.Warn("MCP HTTP server-request response failed", "error", security.ErrorSummary(err))
		}
	}()
}
