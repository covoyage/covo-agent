package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/covoyage/covo-agent/internal/toolbinding"
	"github.com/covoyage/covonaut/agentcore"
)

const (
	maxDirectMCPTools = 8
	maxDirectMCPBytes = 16000
)

type directMCPBinding struct {
	tool        *agentcore.Tool
	fingerprint [32]byte
}

func (e *Extension) DirectMCPActive(name string) bool {
	e.directMCPMu.Lock()
	defer e.directMCPMu.Unlock()
	_, active := e.directMCPBindings[name]
	return active
}

func DirectMCPNames(servers map[string]MCPConfig) map[string]bool {
	names := make(map[string]bool)
	for server, config := range servers {
		for _, tool := range config.AlwaysDirectTools {
			if strings.TrimSpace(tool) != tool || tool == "" || strings.ContainsAny(tool, "*?[]") {
				continue
			}
			names[MCPToolName(server, tool)] = true
		}
	}
	return names
}

func (e *Extension) setDirectMCPSelections(servers map[string]MCPConfig) {
	e.directMCPMu.Lock()
	defer e.directMCPMu.Unlock()
	e.directMCPSelections = DirectMCPNames(servers)
	if e.directMCPBindings == nil {
		e.directMCPBindings = make(map[string]directMCPBinding)
	}
	for server, config := range servers {
		for _, name := range config.AlwaysDirectTools {
			if !e.directMCPSelections[MCPToolName(server, name)] {
				e.logger.Warn("MCP direct selection ignored: exact tool name required", "server", server, "tool", name)
			}
		}
	}
}

func (e *Extension) BeforeTurn(ctx context.Context, arc *agentcore.AgentRunContext) error {
	e.directMCPMu.Lock()
	defer e.directMCPMu.Unlock()
	if len(e.directMCPSelections) == 0 && len(e.directMCPBindings) == 0 {
		return nil
	}
	if arc == nil || arc.Agent == nil {
		return fmt.Errorf("MCP direct reconciliation has no owning agent")
	}
	core := arc.Agent
	chosen := make(map[string]directMCPBinding)
	var unmatchedDirect []string
	defer func() {
		for name, old := range e.directMCPBindings {
			if _, keep := chosen[name]; !keep {
				if current, found := core.GetTool(name); found && current == old.tool {
					core.UnregisterTools(name)
				}
			}
		}
		e.directMCPBindings = chosen
		activeNames := make(map[string]bool, len(chosen))
		for name := range chosen {
			activeNames[name] = true
		}
		sort.Strings(unmatchedDirect)
		if e.mcpStore != nil {
			e.mcpStore.setDirectStatus(activeNames, unmatchedDirect)
		}
	}()
	if _, found := core.GetTool("mcp"); !found {
		e.logger.Warn("MCP direct selections unavailable: MCP transport is not registered")
		return nil
	}
	if err := e.mcpStore.refreshCatalogs(ctx); err != nil {
		e.logger.Warn("MCP direct selections deferred after catalog failure", "error", err)
		return nil
	}
	catalog, err := e.mcpStore.discoverySnapshot()
	if err != nil {
		e.logger.Warn("MCP direct selections deferred", "error", err)
		return nil
	}
	available := make(map[string]toolSearchDefinition, len(catalog))
	byServer := make(map[string][]string)
	counts := make(map[string]int, len(catalog))
	for _, definition := range catalog {
		counts[definition.Name]++
	}
	for _, definition := range catalog {
		if counts[definition.Name] != 1 {
			e.logger.Warn("MCP direct name collision", "tool", definition.Name)
			continue
		}
		available[definition.Name] = definition
		if definition.Source != nil {
			byServer[definition.Source.Server] = append(byServer[definition.Source.Server], definition.Name)
		}
	}
	for server := range byServer {
		sort.Strings(byServer[server])
	}
	var requested []string
	for name := range e.directMCPSelections {
		requested = append(requested, name)
	}
	sort.Strings(requested)
	allowed := make(map[string]bool)
	if e.toolDiscoveryPolicy == nil {
		for _, name := range requested {
			allowed[name] = true
		}
	} else {
		for _, name := range e.toolDiscoveryPolicy(ctx, append(core.ToolNames(), requested...)) {
			allowed[name] = true
		}
		if !allowed["mcp"] {
			return nil
		}
	}
	var definitions []agentcore.ToolDefinition
	for _, name := range requested {
		if !allowed[name] {
			continue
		}
		definition, found := available[name]
		if !found || definition.Source == nil {
			unmatchedDirect = append(unmatchedDirect, name)
			var sample []string
			if serverName, _, ok := SplitMCPToolName(name); ok {
				candidates := byServer[serverName]
				if len(candidates) > 5 {
					candidates = candidates[:5]
				}
				sample = candidates
			}
			e.logger.Warn("MCP direct selection unavailable; check tool name spelling", "tool", name, "available_sample", sample)
			continue
		}
		if current, found := core.GetTool(name); found && current != e.directMCPBindings[name].tool {
			e.logger.Warn("MCP direct selection conflicts with a local registration", "tool", name)
			continue
		}
		candidate := append(append([]agentcore.ToolDefinition(nil), definitions...), definition.ToolDefinition)
		encoded, err := json.Marshal(candidate)
		if err != nil {
			e.logger.Warn("MCP direct schema could not be encoded", "tool", name, "error", err)
			continue
		}
		if len(candidate) > maxDirectMCPTools || len(encoded) > maxDirectMCPBytes {
			e.logger.Warn("MCP direct selection exceeds complete-schema budget; retain discovery path", "tool", name, "required_bytes", len(encoded))
			continue
		}
		parameters, err := json.Marshal(definition.Parameters)
		if err != nil {
			return err
		}
		fingerprint, err := toolSchemaFingerprint(name, parameters, definition.Source)
		if err != nil {
			return err
		}
		if old, found := e.directMCPBindings[name]; found && old.fingerprint == fingerprint {
			chosen[name] = old
		} else {
			tool := e.directMCPTool(core, definition, fingerprint)
			core.RegisterTools(tool)
			chosen[name] = directMCPBinding{tool: tool, fingerprint: fingerprint}
		}
		definitions = candidate
	}
	return nil
}

func (e *Extension) directMCPTool(core *agentcore.Agent, definition toolSearchDefinition, fingerprint [32]byte) *agentcore.Tool {
	source := *definition.Source
	safe := false
	return &agentcore.Tool{Name: definition.Name, Description: definition.Description, Parameters: definition.Parameters, ConcurrencySafe: &safe,
		Func: func(ctx context.Context, arguments json.RawMessage) (any, error) {
			visible, found := toolbinding.ModelDefinition(ctx, core, definition.Name)
			if !found {
				return nil, fmt.Errorf("schema_required: direct MCP schema was not sent in this model step; use discovery")
			}
			parameters, err := json.Marshal(visible.Parameters)
			if err != nil {
				return nil, err
			}
			visibleFingerprint, err := toolSchemaFingerprint(visible.Name, parameters, &source)
			if err != nil {
				return nil, err
			}
			if visibleFingerprint != fingerprint {
				return nil, fmt.Errorf("schema_changed: direct MCP schema differs from the sent definition")
			}
			ctx = context.WithValue(ctx, mcpDiscoveryGuardKey{}, mcpDiscoveryGuard{source: source, fingerprint: fingerprint})
			envelope, err := json.Marshal(map[string]any{"action": "call", "server": source.Server, "tool": source.Tool, "arguments": json.RawMessage(arguments)})
			if err != nil {
				return nil, err
			}
			return core.InvokeTool(ctx, "mcp", envelope)
		},
	}
}
