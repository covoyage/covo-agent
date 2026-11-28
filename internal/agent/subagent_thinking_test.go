package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type thinkingCaptureProvider struct {
	mu       sync.Mutex
	requests []*agentcore.ProviderRequest
}

func (p *thinkingCaptureProvider) Complete(_ context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return &agentcore.ProviderResponse{Content: "done"}, nil
}

func (p *thinkingCaptureProvider) Stream(_ context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	ch := make(chan agentcore.StreamDelta, 2)
	ch <- agentcore.StreamDelta{Content: "done"}
	ch <- agentcore.StreamDelta{Done: true}
	close(ch)
	return ch, nil
}

func TestSpawnSubagentInheritsParentThinkingConfig(t *testing.T) {
	provider := &thinkingCaptureProvider{}
	parentThinking := &agentcore.ThinkingConfig{
		Effort:          agentcore.ThinkingEffortHigh,
		IncludeThoughts: true,
		Budget:          4096,
	}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode:            ModeGeneral,
		Provider:        provider,
		ProviderName:    "mock",
		Model:           "mock-model",
		HomeDir:         t.TempDir(),
		WorkingDir:      t.TempDir(),
		ToolProfile:     "full",
		ToolsetOverride: []string{"full"},
		ThinkingCfg:     parentThinking,
		Logger:          slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()

	// Mutating the original caller pointer after construction must not affect spawned children.
	parentThinking.Effort = agentcore.ThinkingEffortLow

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]any{
		"task":       "echo hello",
		"background": false,
		"toolsets":   []string{"full"},
		"max_turns":  2,
	})
	if _, err := ca.Core().InvokeTool(ctx, "sessions_spawn", args); err != nil {
		t.Fatalf("sessions_spawn failed: %v", err)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) == 0 {
		t.Fatal("child subagent made no provider requests")
	}
	got := provider.requests[0].Thinking
	if got == nil || got.Effort != agentcore.ThinkingEffortHigh || !got.IncludeThoughts || got.Budget != 4096 {
		t.Fatalf("child did not inherit parent ThinkingCfg: got %+v", got)
	}
}
