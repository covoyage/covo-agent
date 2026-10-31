package toolbinding

import (
	"context"
	"errors"

	"github.com/covoyage/covonaut/agentcore"
)

var ErrUnsupportedSDK = errors.New("tool registration identity requires the coordinated covonaut SDK; this dependency cannot safely run covo-agent")

func Supported() bool {
	support, ok := any(new(agentcore.Agent)).(interface{ ToolRegistrationIdentitySupported() bool })
	return ok && support.ToolRegistrationIdentitySupported()
}

func Get(ctx context.Context, agent *agentcore.Agent, name string) (*agentcore.Tool, bool) {
	if bound, ok := any(agent).(interface {
		GetToolForContext(context.Context, string) (*agentcore.Tool, bool)
	}); ok {
		return bound.GetToolForContext(ctx, name)
	}
	return agent.GetTool(name)
}

func Definitions(ctx context.Context, agent *agentcore.Agent) ([]agentcore.ToolDefinition, error) {
	if bound, ok := any(agent).(interface {
		ToolDefinitionsForContext(context.Context) ([]agentcore.ToolDefinition, error)
	}); ok {
		return bound.ToolDefinitionsForContext(ctx)
	}

	var definitions []agentcore.ToolDefinition
	for _, name := range agent.ToolNames() {
		if tool, ok := agent.GetTool(name); ok {
			definitions = append(definitions, tool.Definition())
		}
	}
	return definitions, nil
}

func ModelDefinition(ctx context.Context, agent *agentcore.Agent, name string) (agentcore.ToolDefinition, bool) {
	if bound, supported := any(agent).(interface {
		ModelToolDefinitionForContext(context.Context, string) (agentcore.ToolDefinition, bool)
	}); supported {
		return bound.ModelToolDefinitionForContext(ctx, name)
	}
	return agentcore.ToolDefinition{}, false
}
