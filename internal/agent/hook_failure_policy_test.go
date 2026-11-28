package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestShellHookOnFailurePoliciesAndMultiHookChaining(t *testing.T) {
	requirePOSIXShell(t)

	// Invalid on_failure or async+block are rejected at registration.
	mgr := NewShellHookManager(t.TempDir(), true)
	if err := mgr.Register(&ShellHookSpec{Event: "PreToolUse", Command: "true", OnFailure: "invalid"}); err == nil {
		t.Fatal("expected invalid on_failure to be rejected")
	}
	if err := mgr.Register(&ShellHookSpec{Event: "PreToolUse", Command: "true", Async: true, OnFailure: HookFailureBlock}); err == nil {
		t.Fatal("expected async hook with on_failure=block to be rejected")
	}

	// Default on_failure="continue" fails open on exit error or bad JSON,
	// while a subsequent on_failure="block" hook still runs (no early short-circuit on non-blocking first hook!).
	chainMgr := NewShellHookManager(t.TempDir(), true)
	chainMgr.RegisterFromConfig([]map[string]any{
		{"event": "PreToolUse", "command": `echo '{"decision":"approve","context":"first-note"}'`},
		{"event": "PreToolUse", "command": "exit 1", "on_failure": "continue"},
		{"event": "PreToolUse", "command": "exit 7", "on_failure": "block"},
	})
	res := chainMgr.Invoke("PreToolUse", &HookEvent{EventName: "PreToolUse", ToolName: "bash"})
	if res == nil || !res.Blocked || !strings.Contains(res.Reason, "required shell hook failed") || !strings.Contains(res.Context, "first-note") {
		t.Fatalf("expected chained required hook failure to block while preserving context, got %#v", res)
	}

	// Even after repeated failures (> cbFailureThreshold), required on_failure="block" hooks never trip open to allow!
	for i := 0; i < cbFailureThreshold+2; i++ {
		r := chainMgr.Invoke("PreToolUse", &HookEvent{EventName: "PreToolUse", ToolName: "bash"})
		if r == nil || !r.Blocked {
			t.Fatalf("iteration %d: required hook tripped circuit breaker and failed open: %#v", i, r)
		}
	}

	// PostToolUse with on_failure="block" withholds tool output (including multimodal Blocks) when hook outputs malformed JSON.
	postMgr := NewShellHookManager(t.TempDir(), true)
	postMgr.RegisterFromConfig([]map[string]any{
		{"event": "PostToolUse", "command": "echo not-json", "on_failure": "block"},
	})
	ca := &CovoAgent{shellHooks: postMgr, workDir: t.TempDir()}
	got := ca.claudeHooksPostToolUse()(context.Background(),
		agentcore.ToolCall{ID: "call-1", Name: "read"},
		&agentcore.ToolResult{
			ToolCallID: "call-1",
			ToolName:   "read",
			Result:     "SENSITIVE_SECRET_DATA",
			Blocks:     []agentcore.ContentBlock{{Kind: agentcore.BlockKindImage, URL: "data:image/png;base64,aGk="}},
		},
	)
	if got == nil || got.Err == nil || strings.Contains(got.Result, "SENSITIVE_SECRET_DATA") || len(got.Blocks) != 0 {
		t.Fatalf("expected PostToolUse block failure to withhold result and clear blocks, got %#v", got)
	}
}

func TestSessionEndHookSkipsSubagentsAndFiresOnceOnRootClose(t *testing.T) {
	requirePOSIXShell(t)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "session_end.log")
	hooksJSON := `{"hooks":{"SessionEnd":[{"hooks":[{"type":"command","command":"echo ended >> ` + logFile + `"}]}]}}`
	codexDir := filepath.Join(dir, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COVO_ACCEPT_HOOKS", "true")

	root, err := NewCovoAgent(CovoAgentConfig{
		Mode:         ModeGeneral,
		Provider:     &streamMockProvider{},
		ProviderName: "mock",
		Model:        "mock",
		HomeDir:      t.TempDir(),
		WorkingDir:   dir,
		ToolProfile:  "minimal",
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	child, err := NewCovoAgent(CovoAgentConfig{
		Mode:            ModeGeneral,
		IsSubagent:      true,
		ParentRolloutID: "parent-rollout",
		Provider:        &streamMockProvider{},
		ProviderName:    "mock",
		Model:           "mock",
		HomeDir:         t.TempDir(),
		WorkingDir:      dir,
		ToolProfile:     "minimal",
		Logger:          slog.New(slog.DiscardHandler),
	})
	if err != nil {
		root.Close()
		t.Fatal(err)
	}

	// Shutting down the child subagent must NOT fire SessionEnd.
	child.Close()
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		root.Close()
		t.Fatal("child subagent Close() fired SessionEnd hook")
	}

	// Shutting down the root agent fires SessionEnd exactly once.
	root.Close()
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("expected root Close() to fire SessionEnd hook: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || lines[0] != "ended" {
		t.Fatalf("expected exactly 1 SessionEnd invocation, got %q", string(data))
	}
}

func TestShellHookContinueFalseEndsTurnCleanly(t *testing.T) {
	requirePOSIXShell(t)
	mgr := NewShellHookManager(t.TempDir(), true)
	mgr.RegisterFromConfig([]map[string]any{
		{"event": "PostToolUse", "command": `echo '{"continue":false,"stopReason":"budget reached"}'`},
		{"event": "Stop", "command": `echo '{"continue":false,"stopReason":"done cleanly"}'`},
	})
	postRes := mgr.Invoke("PostToolUse", &HookEvent{EventName: "PostToolUse", ToolName: "bash"})
	if postRes == nil || postRes.Blocked || !postRes.StopTurn || postRes.StopReason != "budget reached" {
		t.Fatalf("unexpected PostToolUse continue:false result: %#v", postRes)
	}

	// Blocking decision takes precedence over continue:false.
	blockMgr := NewShellHookManager(t.TempDir(), true)
	blockMgr.RegisterFromConfig([]map[string]any{
		{"event": "PreToolUse", "command": `echo '{"decision":"block","continue":false,"reason":"policy deny"}'`},
	})
	blockRes := blockMgr.Invoke("PreToolUse", &HookEvent{EventName: "PreToolUse", ToolName: "bash"})
	if blockRes == nil || !blockRes.Blocked || blockRes.StopTurn || blockRes.Reason != "policy deny" {
		t.Fatalf("block must take precedence over continue:false: %#v", blockRes)
	}

	// End-to-end: PostToolUse continue:false preserves tool output and ends the loop before the next model request.
	ca := &CovoAgent{shellHooks: mgr}
	var providerCalls int
	prov := &sequenceMockProvider{
		responses: []*agentcore.ProviderResponse{
			{
				ToolCalls:    []agentcore.ToolCall{{ID: "tc1", Name: "echo_tool", Arguments: `{}`}},
				FinishReason: "tool_calls",
			},
			{Content: "should never be called", FinishReason: "stop"},
		},
		onCall: func() { providerCalls++ },
	}
	echoTool := &agentcore.Tool{
		Name: "echo_tool",
		Func: func(context.Context, json.RawMessage) (any, error) { return "real tool output", nil },
	}
	core := agentcore.New(agentcore.Config{
		ModelConfig:   agentcore.ModelConfig{Model: "mock", Provider: prov},
		Tools:         []*agentcore.Tool{echoTool},
		AfterToolCall: ca.claudeHooksPostToolUse(),
		Lifecycle:     newStopGateHook(ca),
	})
	defer core.Close()

	out, err := core.Run(context.Background(), "run tool")
	if err != nil {
		t.Fatalf("expected clean stop without error, got: %v", err)
	}
	if out != "budget reached" {
		t.Fatalf("expected stop reason %q, got %q", "budget reached", out)
	}
	if providerCalls != 1 {
		t.Fatalf("expected loop to stop after tool batch without a 2nd model call, got %d calls", providerCalls)
	}
	var sawRealToolResult bool
	for _, m := range core.State().Messages() {
		if m.Role == agentcore.RoleTool && strings.Contains(m.Content, "real tool output") {
			sawRealToolResult = true
		}
	}
	if !sawRealToolResult {
		t.Fatal("PostToolUse continue:false must preserve the real tool result in history")
	}
}

type sequenceMockProvider struct {
	responses []*agentcore.ProviderResponse
	idx       int
	onCall    func()
}

func (p *sequenceMockProvider) Complete(_ context.Context, _ *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	if p.onCall != nil {
		p.onCall()
	}
	if p.idx >= len(p.responses) {
		return &agentcore.ProviderResponse{Content: "done", FinishReason: "stop"}, nil
	}
	r := p.responses[p.idx]
	p.idx++
	return r, nil
}

func (p *sequenceMockProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return nil, context.Canceled
}

