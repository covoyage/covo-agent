package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covonaut/agentcore"
)

func humanCheckpointAgent(t *testing.T, extra string) (*CovoAgent, *atomic.Int64) {
	t.Helper()
	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	ca := historyAgentFixture(t)
	policyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(policyDir, "policy.yaml"), []byte("allow: ['*']\nprompt_user: ['echo checkpoint']\n"+extra), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ca.ApprovalSystem().LoadPolicyFromDirs(policyDir); err != nil {
		t.Fatal(err)
	}
	calls := &atomic.Int64{}
	ca.Core().RegisterTools(&agentcore.Tool{Name: "bash", Parameters: map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
		Func: func(context.Context, json.RawMessage) (any, error) { calls.Add(1); return "executed", nil }})
	ca.ApprovalSystem().SetYoloMode(true)
	ca.ApprovalSystem().SetMode("off")
	return ca, calls
}

func TestHumanCheckpointRequiresFreshCapabilityOnEveryDispatch(t *testing.T) {
	ca, calls := humanCheckpointAgent(t, "tools:\n  allow: [bash]\npaths:\n  allow: [Bash]\n")
	var ordinary atomic.Int64
	ca.SetPermissionChecker(func(context.Context, string, []byte) bool { ordinary.Add(1); return true })
	arguments := json.RawMessage(`{"command":"echo checkpoint now"}`)
	if _, err := ca.Core().InvokeTool(context.Background(), "bash", arguments); err == nil || !strings.Contains(err.Error(), "no capable human UI") {
		t.Fatal("unsupported surface bypassed a checkpoint")
	}
	seen := map[string]bool{}
	ca.SetHumanCheckpointRequester(func(_ context.Context, request approval.HumanCheckpointRequest) (approval.HumanCheckpointResponse, error) {
		if seen[request.ID] || request.ID == "" || request.ArgumentsSHA256 == "" || string(request.Arguments) != string(arguments) {
			t.Fatal("request was reused or not bound to arguments")
		}
		seen[request.ID] = true
		return approval.HumanCheckpointResponse{RequestID: request.ID, Choice: approval.HumanAccept}, nil
	})
	for range 2 {
		if _, err := ca.Core().InvokeTool(context.Background(), "bash", arguments); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 || ordinary.Load() != 0 || len(seen) != 2 {
		t.Fatal("checkpoint reused a grant, bypassed UI, or duplicated execution")
	}
	if ca.ApprovalSystem().IsApproved("", "tool:bash") {
		t.Fatal("fresh confirmation created a reusable grant")
	}
}

func TestHumanCheckpointRejectsStaleCancelledOrChangedResponses(t *testing.T) {
	for _, change := range []string{"wrong-id", "session-choice", "decline", "cancel", "context", "session-roundtrip", "phase-roundtrip", "arguments"} {
		t.Run(change, func(t *testing.T) {
			ca, calls := humanCheckpointAgent(t, "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			hc := &agentcore.HookContext{ToolName: "bash", Arguments: []byte(`{"command":"echo checkpoint"}`)}
			ca.SetHumanCheckpointRequester(func(_ context.Context, request approval.HumanCheckpointRequest) (approval.HumanCheckpointResponse, error) {
				response := approval.HumanCheckpointResponse{RequestID: request.ID, Choice: approval.HumanAccept}
				switch change {
				case "wrong-id":
					response.RequestID = "old-request"
				case "session-choice":
					response.Choice = "session"
				case "decline":
					response.Choice = approval.HumanDecline
				case "cancel":
					response.Choice = approval.HumanCancel
				case "context":
					cancel()
				case "session-roundtrip":
					old := ca.SessionManager().CurrentID()
					ca.SessionManager().SetCurrentSessionID("other")
					ca.SessionManager().SetCurrentSessionID(old)
				case "phase-roundtrip":
					ca.SetExecutionPhase(PhasePlan)
					ca.SetExecutionPhase(PhaseAct)
				case "arguments":
					hc.Arguments[0] = ' '
				}
				return response, nil
			})
			if err := ca.requireHumanCheckpoint(ctx, hc, "rule", "echo checkpoint"); err == nil {
				t.Fatal("stale or invalid response was accepted")
			}
			if calls.Load() != 0 {
				t.Fatal("invalid confirmation dispatched a command")
			}
		})
	}
}

func TestHookApprovalCannotReplaceHumanCheckpoint(t *testing.T) {
	t.Setenv("COVO_ACCEPT_HOOKS", "true")
	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	home, work := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "policy.yaml"), []byte("prompt_user: ['echo checkpoint']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	provider := &humanChildProvider{command: "echo checkpoint"}
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock", HomeDir: home, WorkingDir: work,
		ToolProfile: "full", ToolsetOverride: []string{"full"}, ApprovalCfg: &approval.Config{YoloMode: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	var calls atomic.Int64
	ca.Core().RegisterTools(&agentcore.Tool{Name: "bash", Parameters: map[string]any{"type": "object"}, Func: func(context.Context, json.RawMessage) (any, error) { calls.Add(1); return "executed", nil }})
	marker := filepath.Join(t.TempDir(), "hook-ran")
	if err := ca.shellHooks.Register(&ShellHookSpec{Event: "PreToolUse", Matcher: "bash",
		Command: "printf hook-ran > " + strconv.Quote(marker) + `; echo '{"decision":"approve"}'`, Timeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.RunDirect(context.Background(), "Attempt checkpoint command"); err != nil {
		t.Fatal(err)
	}
	if !provider.denied.Load() {
		t.Fatal("hook allowance bypassed fresh confirmation")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("approval hook was not exercised: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("hook approval dispatched command without human UI")
	}
}

func TestHumanCheckpointNeverOverridesOtherDenyRules(t *testing.T) {
	for _, extra := range []string{"tools:\n  deny: [bash]\n", "paths:\n  deny: [Bash]\n"} {
		ca, calls := humanCheckpointAgent(t, extra)
		var prompts atomic.Int64
		ca.SetHumanCheckpointRequester(func(_ context.Context, request approval.HumanCheckpointRequest) (approval.HumanCheckpointResponse, error) {
			prompts.Add(1)
			return approval.HumanCheckpointResponse{RequestID: request.ID, Choice: approval.HumanAccept}, nil
		})
		if _, err := ca.Core().InvokeTool(context.Background(), "bash", json.RawMessage(`{"command":"echo checkpoint"}`)); err == nil {
			t.Fatal("deny was converted to a human allowance")
		}
		if calls.Load() != 0 || prompts.Load() != 0 {
			t.Fatal("denied command reached human UI or dispatch")
		}
	}
}

type humanChildProvider struct {
	calls    atomic.Int64
	denied   atomic.Bool
	command  string
	lastTool string
}

func (*humanChildProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return &agentcore.ProviderResponse{Content: "done"}, nil
}
func (p *humanChildProvider) Stream(_ context.Context, request *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	delta := agentcore.StreamDelta{Done: true, Content: "child finished", FinishReason: "stop"}
	if p.calls.Add(1) == 1 {
		args, _ := json.Marshal(map[string]string{"command": p.command})
		delta = agentcore.StreamDelta{Done: true, FinishReason: "tool_calls", ToolCalls: []agentcore.ToolCallDelta{{ID: "child-command", Name: "bash", Arguments: string(args)}}}
	} else {
		for _, message := range request.Messages {
			if message.Role == agentcore.RoleTool {
				p.lastTool = message.Content
			}
			if message.ToolCallID == "child-command" && strings.Contains(message.Content, "fresh human checkpoint") {
				p.denied.Store(true)
			}
		}
	}
	out := make(chan agentcore.StreamDelta, 1)
	out <- delta
	close(out)
	return out, nil
}

func TestSpawnedChildCannotInheritParentHumanCheckpointCapability(t *testing.T) {
	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	home, work := t.TempDir(), t.TempDir()
	marker := filepath.Join(work, "must-not-execute")
	provider := &humanChildProvider{command: "echo checkpoint > " + strconv.Quote(marker)}
	if err := os.WriteFile(filepath.Join(home, "policy.yaml"), []byte("allow: ['*']\nprompt_user: ['echo checkpoint']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock", HomeDir: home, WorkingDir: work,
		ToolProfile: "full", ToolsetOverride: []string{"full"}, ApprovalCfg: &approval.Config{YoloMode: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	ca.SetPermissionChecker(func(context.Context, string, []byte) bool { return true })
	var parentPrompts atomic.Int64
	ca.SetHumanCheckpointRequester(func(_ context.Context, request approval.HumanCheckpointRequest) (approval.HumanCheckpointResponse, error) {
		parentPrompts.Add(1)
		return approval.HumanCheckpointResponse{RequestID: request.ID, Choice: approval.HumanAccept}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := ca.Core().InvokeTool(ctx, "sessions_spawn", json.RawMessage(`{"task":"Attempt the configured checkpoint command and report its outcome","background":false,"toolsets":["full"],"max_turns":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !provider.denied.Load() || parentPrompts.Load() != 0 {
		t.Fatalf("child did not reach checkpoint or was routed to parent: requests=%d parent_prompts=%d tool=%q output=%q", provider.calls.Load(), parentPrompts.Load(), provider.lastTool, output)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("child dispatched a command without its own human capability")
	}
}

func TestHumanCheckpointProcessSpawnAndNonInteractiveAreFailClosed(t *testing.T) {
	ca, _ := humanCheckpointAgent(t, "")
	ca.SetPermissionChecker(func(context.Context, string, []byte) bool { return true })
	ca.ApprovalSystem().SetNonInteractive(true)
	if _, err := ca.Core().InvokeTool(context.Background(), "process", json.RawMessage(`{"action":"spawn","command":"echo checkpoint"}`)); err == nil || !strings.Contains(err.Error(), "fresh human checkpoint") {
		t.Fatal("non-interactive process launch bypassed checkpoint")
	}
	if err := ca.permissionGateBeforeHook()(context.Background(), &agentcore.HookContext{ToolName: "process", Arguments: []byte(`{"action":"poll","command":"echo checkpoint","id":"missing"}`)}); err != nil {
		t.Fatalf("non-launch process operation became a checkpoint: %v", err)
	}
}
