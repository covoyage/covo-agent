package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const mcpRefreshCooldown = 5 * time.Second

func mcpClientRevision(client mcpClient) uint64 {
	if versioned, ok := client.(interface{ ToolListRevision() uint64 }); ok {
		return versioned.ToolListRevision()
	}
	return 0
}

func listMCPTools(ctx context.Context, call func(context.Context, string, any) (json.RawMessage, error)) ([]mcpToolDef, error) {
	var tools []mcpToolDef
	var params any
	cursors := make(map[string]bool)
	for page := 0; page < 1000; page++ {
		raw, err := call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var result struct {
			Tools      []mcpToolDef `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, fmt.Errorf("parse tools/list: %w", err)
		}
		tools = append(tools, result.Tools...)
		if result.NextCursor == "" {
			return tools, nil
		}
		if cursors[result.NextCursor] {
			return nil, fmt.Errorf("MCP tools/list repeated a pagination cursor")
		}
		cursors[result.NextCursor] = true
		params = map[string]any{"cursor": result.NextCursor}
	}
	return nil, fmt.Errorf("MCP tools/list exceeded 1000 pages")
}

func (server *mcpServer) refreshCatalog(ctx context.Context, force bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		server.toolsMu.RLock()
		current := server.listedRevision == mcpClientRevision(server.client)
		server.toolsMu.RUnlock()
		if !force && current {
			return nil
		}
		server.toolsMu.Lock()
		if pending := server.refreshDone; pending != nil {
			server.toolsMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-pending:
				server.toolsMu.RLock()
				err := server.refreshErr
				server.toolsMu.RUnlock()
				if err != nil {
					return fmt.Errorf("refresh MCP catalog: %w", err)
				}
				// Concurrent explicit refreshes share the completed publication.
				force = false
				continue
			}
		}
		if !force && server.listedRevision == mcpClientRevision(server.client) {
			server.toolsMu.Unlock()
			return nil
		}
		if !force && time.Now().Before(server.retryAfter) {
			err := server.refreshErr
			server.toolsMu.Unlock()
			return fmt.Errorf("MCP catalog refresh is cooling down: %w", err)
		}
		done := make(chan struct{})
		server.refreshDone = done
		server.toolsMu.Unlock()

		timeout := server.config.Timeout
		if timeout <= 0 {
			timeout = 120
		}
		refreshCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		tools, revision, err := server.stableToolList(refreshCtx)
		cancel()
		server.toolsMu.Lock()
		if err == nil && revision != mcpClientRevision(server.client) {
			err = fmt.Errorf("MCP tool list changed before catalog publication")
		}
		if err == nil {
			fingerprint, fingerprintErr := mcpDefinitionFingerprint(tools)
			if fingerprintErr != nil {
				err = fingerprintErr
			} else {
				initial := server.tools == nil && server.catalogRevision == 0 && server.auditFingerprint == ""
				if server.auditFingerprint == "" {
					server.auditFingerprint, err = mcpDefinitionFingerprint(server.tools)
				}
				if err == nil {
					server.tools = tools
					server.listedRevision = revision
					server.catalogRevision++
					server.discoveryCache = nil
					server.refreshErr = nil
					server.retryAfter = time.Time{}
					if initial {
						server.auditFingerprint = fingerprint
					}
				}
			}
		}
		if err != nil {
			server.refreshErr = err
			server.retryAfter = time.Now().Add(mcpRefreshCooldown)
		}
		server.refreshDone = nil
		close(done)
		server.toolsMu.Unlock()
		if err != nil {
			return fmt.Errorf("refresh MCP catalog: %w", err)
		}
		return nil
	}
}

func (server *mcpServer) stableToolList(ctx context.Context) ([]mcpToolDef, uint64, error) {
	for attempt := 0; attempt < 2; attempt++ {
		revision := mcpClientRevision(server.client)
		tools, err := server.client.ListTools(ctx)
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if revision != mcpClientRevision(server.client) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		names := make(map[string]bool)
		for _, tool := range tools {
			if tool.Name == "" || names[tool.Name] {
				return nil, 0, fmt.Errorf("MCP tools/list contains an empty or duplicate tool name")
			}
			names[tool.Name] = true
		}
		return tools, revision, nil
	}
	return nil, 0, fmt.Errorf("MCP tool list changed during catalog refresh; retry after cooldown")
}

func (s *MCPStore) refreshCatalogs(ctx context.Context) error {
	s.mu.Lock()
	servers := make(map[string]*mcpServer, len(s.servers))
	for name, server := range s.servers {
		if server.connected && server.client != nil {
			servers[name] = server
		}
	}
	s.mu.Unlock()
	for name, server := range servers {
		if err := server.refreshCatalog(ctx, false); err != nil {
			return fmt.Errorf("MCP server %q: %w", name, err)
		}
	}
	return nil
}
