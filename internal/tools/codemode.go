package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/covoyage/covo-agent/internal/codemode"
	"github.com/covoyage/covo-agent/internal/toolbinding"
	"github.com/covoyage/covonaut/agentcore"
)

// BuildRunCodeToolWithRegistry creates the run_code tool with access to
// the agent's tool registry for SDK generation and tool execution.
func BuildRunCodeToolWithRegistry(agent *agentcore.Agent) *agentcore.Tool {
	return &agentcore.Tool{
		Name: "run_code",
		Description: strings.Join([]string{
			"Execute a complete Go program with access to all agent tools.",
			"",
			"The code runs in a sandboxed subprocess. Available tool functions:",
			"  ToolCall(name, args) → (any, error)    — call any tool, returns raw result",
			"  ToolCallMap(name, args) → (map, error)  — call any tool, returns map",
			"  ToolCallStr(name, args) → (string, error) — call any tool, returns string",
			"  ToolCallBytes(name, args) → ([]byte, error) — call any tool, returns bytes",
			"",
			"args is a map[string]any, e.g. map[string]any{\"command\": \"ls -la\"}",
			"",
			"Example (find all TODOs in Go files):",
			"  result, err := ToolCallMap(\"search_files\", map[string]any{",
			"      \"pattern\": \"TODO\",",
			"      \"include\": \"*.go\",",
			"  })",
			"  fmt.Println(result)",
			"",
			"Use this when you need to compose multiple tool calls with control flow,",
			"loops, or intermediate processing — instead of making individual tool calls.",
			"Nested ToolCall runs the same hooks and approval path as a direct tool call.",
			"stdout and diagnostic stderr each retain at most 100 KiB (head and tail).",
			"Check truncated, omitted_bytes, output_complete and output_drain_timed_out separately from exit_code.",
		}, "\n"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{
					"type":        "string",
					"description": "Go source code to execute. Use ToolCall/ToolCallMap/ToolCallStr to invoke tools.",
				},
				"timeout": map[string]any{
					"type":        "integer",
					"description": "Timeout in seconds. Default: 60, max: 300.",
					"minimum":     1,
					"maximum":     300,
				},
			},
			"required": []string{"code"},
		},
		Func: func(runCtx context.Context, args json.RawMessage) (any, error) {
			var params struct {
				Code    string `json:"code"`
				Timeout int    `json:"timeout"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}
			if strings.TrimSpace(params.Code) == "" {
				return nil, fmt.Errorf("code is required")
			}

			timeout := time.Duration(params.Timeout) * time.Second
			if timeout <= 0 {
				timeout = 60 * time.Second
			}
			if timeout > 300*time.Second {
				timeout = 300 * time.Second
			}

			if agent == nil {
				return nil, fmt.Errorf("agent not ready")
			}

			// Build tool info list from the agent's registry
			defs, err := toolbinding.Definitions(runCtx, agent)
			if err != nil {
				return nil, err
			}
			tools := codemode.ToolsFromDefinitions(defs)

			// maxToolCalls 0 selects codemode.DefaultMaxToolCalls (100):
			// nested calls re-enter the approval chain, so a runaway loop
			// must not be able to spam it indefinitely.
			result, err := codemode.Execute(runCtx, tools, params.Code, nestedRunCodeExecutor(agent), timeout, 0)
			if result == nil {
				return nil, err
			}
			status := "ok"
			if result.TimedOut {
				status = "timed_out"
			} else if err != nil || result.ExitCode != 0 {
				status = "error"
			}
			output := map[string]any{
				"status":                 status,
				"output":                 result.Output,
				"exit_code":              result.ExitCode,
				"duration":               result.Duration,
				"timed_out":              result.TimedOut,
				"output_bytes":           result.OutputBytes,
				"retained_bytes":         result.RetainedBytes,
				"omitted_bytes":          result.OmittedBytes,
				"stdout_bytes":           result.StdoutBytes,
				"stderr_bytes":           result.StderrBytes,
				"truncated":              result.Truncated,
				"output_complete":        result.OutputComplete,
				"output_drain_timed_out": result.OutputDrainTimedOut,
			}
			if err != nil {
				output["error"] = err.Error()
				return output, fmt.Errorf("run_code failed (exit_code=%d, output_complete=%t, output_drain_timed_out=%t, omitted_bytes=%d): %w\nRetained output:\n%s",
					result.ExitCode, result.OutputComplete, result.OutputDrainTimedOut, result.OmittedBytes, err, result.Output)
			}
			return output, nil
		},
	}
}

func nestedRunCodeExecutor(agent *agentcore.Agent) func(context.Context, string, json.RawMessage) (any, error) {
	return func(ctx context.Context, name string, toolArgs json.RawMessage) (any, error) {
		if name == "run_code" {
			return nil, fmt.Errorf("run_code cannot invoke itself")
		}
		if agent == nil {
			return nil, fmt.Errorf("agent not ready")
		}
		if _, ok := toolbinding.Get(ctx, agent, name); !ok {
			return nil, fmt.Errorf("tool %q is unavailable or its registration changed; review it in the next model step", name)
		}
		// InvokeTool runs the same before/after hooks, plan gate, and
		// approval path as a model-issued call. Do not call Func directly.
		return agent.InvokeTool(ctx, name, toolArgs)
	}
}
