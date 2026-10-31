package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/covoyage/covo-agent/internal/toolbinding"
	"github.com/covoyage/covonaut/agentcore"
)

func TestLocalToolBridgeDoesNotRebindAfterSchemaReview(t *testing.T) {
	if !toolbinding.Supported() {
		t.Skip("coordinated SDK required")
	}
	core := agentcore.New(agentcore.Config{})
	oldCalls, newCalls := &atomic.Int64{}, &atomic.Int64{}
	makeTool := func(calls *atomic.Int64) *agentcore.Tool {
		return &agentcore.Tool{Name: "target", Parameters: map[string]any{"type": "object"},
			Func: func(context.Context, json.RawMessage) (any, error) { calls.Add(1); return "called", nil }}
	}
	core.RegisterTools(makeTool(oldCalls))
	bridge := buildToolCallToolWithReview(core, func(string, map[string]any) string {
		core.RegisterTools(makeTool(newCalls))
		return ""
	})
	core.RegisterTools(bridge)
	text, err := core.InvokeTool(context.Background(), "tool_call", json.RawMessage(`{"name":"target","arguments":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if oldCalls.Load() != 0 || newCalls.Load() != 0 || !strings.Contains(text, "registration changed") {
		t.Fatalf("schema-reviewed call executed a different registration: old=%d new=%d result=%s", oldCalls.Load(), newCalls.Load(), text)
	}
}

func TestRunCodeNestedExecutorInheritsRegistrationStep(t *testing.T) {
	if !toolbinding.Supported() {
		t.Skip("coordinated SDK required")
	}
	core := agentcore.New(agentcore.Config{})
	calls := &atomic.Int64{}
	target := func() *agentcore.Tool {
		return &agentcore.Tool{Name: "target", Func: func(context.Context, json.RawMessage) (any, error) {
			calls.Add(1)
			return "called", nil
		}}
	}
	core.RegisterTools(target())
	nested := nestedRunCodeExecutor(core)
	core.RegisterTools(&agentcore.Tool{Name: "outer", Func: func(ctx context.Context, _ json.RawMessage) (any, error) {
		if _, err := nested(ctx, "target", json.RawMessage("{}")); err != nil {
			return nil, err
		}
		core.RegisterTools(target())
		return nested(ctx, "target", json.RawMessage("{}"))
	}})
	_, err := core.InvokeTool(context.Background(), "outer", json.RawMessage("{}"))
	if err == nil || !strings.Contains(err.Error(), "registration changed") || calls.Load() != 1 {
		t.Fatalf("nested executor rebound the target: calls=%d error=%v", calls.Load(), err)
	}
}
