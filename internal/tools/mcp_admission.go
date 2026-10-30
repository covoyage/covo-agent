package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covonaut/agentcore"
)

// Call admission pins the checked contract, not a lock held over remote I/O.
func (server *mcpServer) validateGuard(serverName, toolName string, arguments map[string]any, guard mcpDiscoveryGuard) error {
	server.toolsMu.RLock()
	defer server.toolsMu.RUnlock()
	return server.validateGuardLocked(serverName, toolName, arguments, guard)
}

func (server *mcpServer) validateGuardLocked(serverName, toolName string, arguments map[string]any, guard mcpDiscoveryGuard) error {
	if guard.source.Server != serverName || guard.source.Tool != toolName || guard.source.Connection != server.discoveryID {
		return fmt.Errorf("schema_changed: MCP connection was removed or replaced; discover the tool again")
	}
	if guard.source.Revision != server.catalogRevision || server.listedRevision != mcpClientRevision(server.client) {
		return fmt.Errorf("schema_changed: MCP catalog changed; discover the tool again")
	}
	for _, definition := range server.tools {
		if definition.Name != toolName {
			continue
		}
		encoded, err := json.Marshal(definition.InputSchema)
		if err != nil {
			return err
		}
		fingerprint, err := toolSchemaFingerprint(MCPToolName(serverName, toolName), encoded, &guard.source)
		if err != nil {
			return err
		}
		if fingerprint != guard.fingerprint {
			return fmt.Errorf("schema_changed: MCP parameter contract changed; discover the tool again")
		}
		encodedArguments, err := json.Marshal(arguments)
		if err != nil {
			return err
		}
		return agentcore.ValidateToolArguments(&agentcore.Tool{Parameters: definition.InputSchema}, string(encodedArguments))
	}
	return fmt.Errorf("schema_changed: MCP tool was removed; discover available tools again")
}

// Keep validation and its evidence snapshot on the same catalog revision.
func (server *mcpServer) admitEvidence(ctx context.Context, serverName, toolName string, arguments map[string]any, guard *mcpDiscoveryGuard) (rollout.MCPCallMetadata, error) {
	server.toolsMu.Lock()
	defer server.toolsMu.Unlock()
	if guard != nil {
		if err := server.validateGuardLocked(serverName, toolName, arguments, *guard); err != nil {
			return rollout.MCPCallMetadata{}, err
		}
	}
	if !rollout.MCPEvidenceEnabled(ctx) {
		return rollout.MCPCallMetadata{}, nil
	}
	if server.discoveryID == "" {
		server.discoveryID = rand.Text()
	}
	metadata := rollout.MCPCallMetadata{Server: serverName, Tool: toolName, Connection: server.discoveryID, CatalogRevision: server.catalogRevision, Reviewed: guard != nil}
	if arguments == nil {
		arguments = map[string]any{}
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return metadata, fmt.Errorf("encode MCP evidence arguments: %w", err)
	}
	metadata.Arguments = rollout.CaptureEvidencePayload(data)
	for _, definition := range server.tools {
		if definition.Name != toolName {
			continue
		}
		data, err := json.Marshal(definition)
		if err != nil {
			return metadata, fmt.Errorf("encode admitted MCP contract: %w", err)
		}
		payload := rollout.CaptureEvidencePayload(data)
		metadata.Contract = &payload
		schema, err := json.Marshal(definition.InputSchema)
		if err != nil {
			return metadata, err
		}
		source := toolSearchSource{Server: serverName, Tool: toolName, Connection: server.discoveryID, Revision: server.catalogRevision}
		fingerprint, err := toolSchemaFingerprint(MCPToolName(serverName, toolName), schema, &source)
		if err != nil {
			return metadata, err
		}
		metadata.SchemaFingerprint = hex.EncodeToString(fingerprint[:])
		break
	}
	return metadata, nil
}
