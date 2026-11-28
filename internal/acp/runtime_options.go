package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/covoyage/covo-agent/internal/cli"
	agenttools "github.com/covoyage/covo-agent/internal/tools"
	acplib "github.com/covoyage/covonaut/acp"
)

const hostBriefBytes = 16000

type hostRuntimeOptions struct {
	Model                 string   `json:"model,omitempty"`
	Mode                  string   `json:"mode,omitempty"`
	SystemPrompt          string   `json:"systemPrompt,omitempty"`
	AdditionalDirectories []string `json:"-"`
	Effort                string   `json:"-"`
}

type hostMCPServer struct {
	Name    string           `json:"name"`
	Type    string           `json:"type,omitempty"`
	Command string           `json:"command,omitempty"`
	Args    []string         `json:"args,omitempty"`
	Env     []hostNamedValue `json:"env,omitempty"`
	URL     string           `json:"url,omitempty"`
	Headers []hostNamedValue `json:"headers,omitempty"`
}

type hostNamedValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func parseHostOptions(raw json.RawMessage, global map[string]agenttools.MCPConfig) (hostRuntimeOptions, map[string]agenttools.MCPConfig, error) {
	var wire struct {
		MCPServers            []hostMCPServer            `json:"mcpServers,omitempty"`
		Meta                  map[string]json.RawMessage `json:"_meta,omitempty"`
		AdditionalDirectories []string                   `json:"additionalDirectories,omitempty"`
		Effort                string                     `json:"effort,omitempty"`
	}
	var options hostRuntimeOptions
	if len(raw) == 0 {
		return options, global, nil
	}
	if !utf8.Valid(raw) {
		return options, nil, fmt.Errorf("host session configuration is not valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return options, nil, fmt.Errorf("invalid host session configuration: %w", err)
	}
	if value, ok := wire.Meta["covo"]; ok {
		decoder := json.NewDecoder(bytes.NewReader(value))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&options); err != nil {
			return options, nil, fmt.Errorf("invalid covo session options: %w", err)
		}
	}
	if len(options.SystemPrompt) > hostBriefBytes {
		return options, nil, fmt.Errorf("host runtime brief exceeds %d UTF-8 bytes; refusing to truncate", hostBriefBytes)
	}
	options.AdditionalDirectories = append([]string(nil), wire.AdditionalDirectories...)
	options.Effort = wire.Effort
	servers := make(map[string]agenttools.MCPConfig, len(global)+len(wire.MCPServers))
	for name, server := range global {
		servers[name] = server
	}
	for _, server := range wire.MCPServers {
		if strings.TrimSpace(server.Name) == "" {
			return options, nil, fmt.Errorf("host MCP server name is required")
		}
		if _, exists := servers[server.Name]; exists {
			return options, nil, fmt.Errorf("host MCP server %q collides with an existing server", server.Name)
		}
		cfg := agenttools.MCPConfig{Command: server.Command, Args: append([]string(nil), server.Args...), Strict: true}
		switch server.Type {
		case "", "stdio":
			if server.Command == "" || server.URL != "" || len(server.Headers) != 0 {
				return options, nil, fmt.Errorf("invalid stdio MCP server %q", server.Name)
			}
			env, err := namedValues(server.Env, false)
			if err != nil {
				return options, nil, fmt.Errorf("MCP %q environment: %w", server.Name, err)
			}
			cfg.EnvValues = env
		case "http":
			if server.URL == "" || server.Command != "" || len(server.Env) != 0 || len(server.Args) != 0 {
				return options, nil, fmt.Errorf("invalid HTTP MCP server %q", server.Name)
			}
			headers, err := namedValues(server.Headers, true)
			if err != nil {
				return options, nil, fmt.Errorf("MCP %q headers: %w", server.Name, err)
			}
			cfg.Transport, cfg.Endpoint, cfg.Headers = "http", server.URL, headers
		default:
			return options, nil, fmt.Errorf("unsupported host MCP transport %q", server.Type)
		}
		servers[server.Name] = cfg
	}
	return options, servers, nil
}

func namedValues(values []hostNamedValue, header bool) (map[string]string, error) {
	result := make(map[string]string, len(values))
	for _, pair := range values {
		key := pair.Name
		if key == "" || strings.ContainsAny(key, "=\x00\r\n") || strings.ContainsAny(pair.Value, "\x00") {
			return nil, fmt.Errorf("invalid name/value")
		}
		if header {
			key = strings.ToLower(key)
			if strings.ContainsAny(pair.Value, "\r\n") {
				return nil, fmt.Errorf("invalid header value")
			}
		}
		if _, exists := result[key]; exists {
			return nil, fmt.Errorf("duplicate name %q", key)
		}
		result[key] = pair.Value
	}
	return result, nil
}

func resolveACPModel(id, defaultProvider string) (string, string, error) {
	provider, model := defaultProvider, id
	if prefix, value, qualified := strings.Cut(id, ":"); qualified {
		provider, model = prefix, value
		if _, ok := cli.GetProviderRegistration(provider); !ok {
			return "", "", fmt.Errorf("unknown ACP provider %q", provider)
		}
	}
	if strings.TrimSpace(model) == "" {
		return "", "", fmt.Errorf("ACP model is required")
	}
	return provider, model, nil
}

func configuredACPModels(cfg *cli.Config) []acplib.ModelInfo {
	seen := make(map[string]bool)
	var result []acplib.ModelInfo
	add := func(provider, model string) {
		if model == "" {
			return
		}

		id := provider + ":" + model
		if !seen[id] {
			seen[id] = true
			result = append(result, acplib.ModelInfo{ModelID: id, Name: id})
		}
	}
	provider := cli.ResolveProvider(cfg)
	add(provider, cli.ResolveModel(cfg))
	for _, name := range cli.RegisteredProviderTypes() {
		if cli.HasProviderConfiguredFor(name) {
			add(name, cli.DefaultModel(name))
		}
	}
	for _, cp := range cfg.CustomProviders {
		for _, model := range cp.Models {
			add(cp.TypeName(), model.ID)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ModelID < result[j].ModelID })
	return result
}

func (*covoAgentFactory) SessionOptionsEqual(a, b json.RawMessage) (bool, error) {
	normalize := func(raw json.RawMessage) (any, error) {
		var wire struct {
			MCPServers            []hostMCPServer            `json:"mcpServers"`
			Meta                  map[string]json.RawMessage `json:"_meta"`
			AdditionalDirectories []string                   `json:"additionalDirectories"`
			Effort                string                     `json:"effort"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &wire); err != nil {
				return nil, err
			}
		}
		var host hostRuntimeOptions
		if value, ok := wire.Meta["covo"]; ok {
			if err := json.Unmarshal(value, &host); err != nil {
				return nil, err
			}
		}
		if len(wire.MCPServers) == 0 {
			wire.MCPServers = nil
		}
		sort.Slice(wire.MCPServers, func(i, j int) bool { return wire.MCPServers[i].Name < wire.MCPServers[j].Name })
		for i := range wire.MCPServers {
			server := &wire.MCPServers[i]
			sort.Slice(server.Env, func(i, j int) bool { return server.Env[i].Name < server.Env[j].Name })
			sort.Slice(server.Headers, func(i, j int) bool { return server.Headers[i].Name < server.Headers[j].Name })
		}
		return struct {
			Servers     []hostMCPServer
			Host        hostRuntimeOptions
			Directories []string
			Effort      string
		}{wire.MCPServers, host, wire.AdditionalDirectories, wire.Effort}, nil
	}
	left, err := normalize(a)
	if err != nil {
		return false, err
	}
	right, err := normalize(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(left, right), nil
}
