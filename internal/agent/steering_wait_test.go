package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type steeringWaitProvider struct {
	beforeWait func()
	waitArgs   string
	requests   [][]agentcore.Message
}

func (*steeringWaitProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return &agentcore.ProviderResponse{Content: "Auxiliary response.", FinishReason: "stop"}, nil
}

func (p *steeringWaitProvider) Stream(_ context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	p.requests = append(p.requests, append([]agentcore.Message(nil), req.Messages...))
	delta := agentcore.StreamDelta{Content: "Steering handled.", Done: true, FinishReason: "stop"}
	if len(p.requests) == 1 {
		p.beforeWait()
		delta = agentcore.StreamDelta{
			Done: true, FinishReason: "tool_calls",
			ToolCalls: []agentcore.ToolCallDelta{{Index: 0, ID: "wait-steering", Name: "sessions_wait", Arguments: p.waitArgs}},
		}
	}
	stream := make(chan agentcore.StreamDelta, 1)
	stream <- delta
	close(stream)
	return stream, nil
}

func TestRegisteredWaitDeliversSteeringToNextModelRequest(t *testing.T) {
	for _, targeted := range []bool{false, true} {
		t.Run(fmt.Sprintf("targeted=%v", targeted), func(t *testing.T) {
			provider := &steeringWaitProvider{waitArgs: `{"timeout_seconds":30}`}
			ca, err := NewCovoAgent(CovoAgentConfig{
				Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock-model",
				WorkingDir: t.TempDir(), HomeDir: t.TempDir(),
				ToolProfile: "full", ToolsetOverride: []string{"full"}, MaxTurns: 4,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ca.Close() })
			registry := ca.agentTools.SubagentRegistry()
			childCtx, id := registry.StartWithCancel(context.Background(), "running child", 1)
			t.Cleanup(func() { registry.Interrupt(id) })
			if targeted {
				provider.waitArgs = `{"agent_ids":["` + id + `"],"timeout_seconds":30}`
			}
			const instruction = "Change approach now; keep the child running."
			provider.beforeWait = func() {
				ca.Core().Steer(agentcore.Message{Role: agentcore.RoleUser, Content: instruction})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			output, err := ca.RunDirect(ctx, "Wait for the child, then handle any new instruction.")
			if err != nil || output != "Steering handled." {
				t.Fatalf("run did not continue after steering: output=%q err=%v", output, err)
			}
			if len(provider.requests) != 2 {
				t.Fatalf("model requests = %d, want 2", len(provider.requests))
			}
			foundInstruction, foundInterruption := 0, false
			for _, message := range provider.requests[1] {
				if message.Role == agentcore.RoleUser && message.Content == instruction {
					foundInstruction++
				}
				if message.ToolCallID == "wait-steering" {
					var result struct {
						Interrupted bool   `json:"interrupted"`
						Reason      string `json:"reason"`
					}
					if err := json.Unmarshal([]byte(message.Content), &result); err != nil {
						t.Fatalf("invalid wait output in next model request: %q, %v", message.Content, err)
					}
					foundInterruption = result.Interrupted && result.Reason == "steering"
				}
			}
			if foundInstruction != 1 || !foundInterruption {
				t.Fatalf("next model request missing instruction or wait outcome: instructions=%d interruption=%v", foundInstruction, foundInterruption)
			}
			if ca.Core().SteeringPending() != 0 || ctx.Err() != nil || childCtx.Err() != nil {
				t.Fatalf("steering not consumed or context cancelled: pending=%d parent=%v child=%v", ca.Core().SteeringPending(), ctx.Err(), childCtx.Err())
			}
			if run, ok := registry.Get(id); !ok || run.Status != "running" {
				t.Fatalf("steering changed child status: %+v", run)
			}
			waitCtx, cancelWait := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancelWait()
			_, err = ca.Core().InvokeTool(waitCtx, "sessions_wait", json.RawMessage(provider.waitArgs))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("consumed steering woke a later wait: %v", err)
			}
		})
	}
}
