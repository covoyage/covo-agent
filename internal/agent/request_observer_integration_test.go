package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/lifecycle"
	"github.com/covoyage/covonaut/agentcore"
)

func TestRequestObservationAndTimingThroughParallelToolRun(t *testing.T) {
	work := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var streams atomic.Int64
	var completedRequests atomic.Int64
	provider := requestProbeProvider{
		complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
			return &agentcore.ProviderResponse{Content: "auxiliary"}, nil
		},
		stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
			delta := agentcore.StreamDelta{Done: true, Content: "done", Usage: &agentcore.TokenUsage{PromptTokens: 2, CompletionTokens: 1}}
			if streams.Add(1) == 1 {
				delta.Content = ""
				delta.ToolCalls = []agentcore.ToolCallDelta{
					{Index: 0, ID: "first", Name: "read", Arguments: `{"path":"a"}`},
					{Index: 1, ID: "second", Name: "read", Arguments: `{"path":"b"}`},
				}
			}
			out := make(chan agentcore.StreamDelta, 1)
			out <- delta
			close(out)
			return out, nil
		},
	}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		HomeDir: t.TempDir(), WorkingDir: work, ToolProfile: "full",
		ToolsetOverride: []string{"full"}, ExecutionMode: "parallel", Concurrency: 2,
		Logger: slog.New(slog.DiscardHandler), MaxTurns: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	capture := &observationCapture{}
	// No request is active yet; use an isolated observer registry for this fixture.
	ca.requestObserver.registry = lifecycle.NewRegistry()
	ca.requestObserver.registry.RegisterObserver(capture.observer())
	ca.requestObserver.registry.RegisterObserver(lifecycle.Observer{Name: "ordering", ModelRequest: func(event lifecycle.ModelRequestEvent) {
		if event.Phase == lifecycle.PostModelRequest && event.Kind == "main" {
			completedRequests.Add(1)
		}
	}})
	var checks atomic.Int64
	ca.SetPermissionChecker(func(_ context.Context, name string, _ []byte) bool {
		if name == "read" {
			if completedRequests.Load() == 0 {
				t.Error("tools dispatched before synchronous request observers")
			}
			checks.Add(1)
			time.Sleep(10 * time.Millisecond)
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output, err := ca.RunDirect(ctx, "Read a and b, then summarize.")
	if err != nil || output != "done" || checks.Load() != 2 || completedRequests.Load() != 2 {
		t.Fatalf("observations changed tool behavior: output=%q checks=%d requests=%d err=%v",
			output, checks.Load(), completedRequests.Load(), err)
	}
	run, turn := ca.WallTiming()
	for _, event := range []lifecycle.TimingEvent{run, turn} {
		if event.Total <= 0 || event.Model+event.Auxiliary+event.Approval+event.Tools+event.Overhead != event.Total {
			t.Fatalf("wall timing does not conserve elapsed time: %+v", event)
		}
	}
	if run.Scope != "run" || turn.Scope != "turn" || run.Approval <= 0 || run.Tools <= 0 || run.Model <= 0 {
		t.Fatalf("instrumentation omitted real run phases: %+v", run)
	}
	if ca.requestObserver.runClock != nil || ca.requestObserver.turnClock != nil || ca.requestObserver.toolsEnd != nil {
		t.Fatal("completed run retained active timers")
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	mainEvents := 0
	for _, event := range capture.requests {
		if event.Kind == "main" {
			mainEvents++
			if event.RunID != run.RunID || event.AgentID != run.AgentID || event.Attempt != 1 {
				t.Fatalf("request has wrong run/turn correlation: %+v", event)
			}
		}
	}
	if mainEvents != 4 {
		t.Fatalf("main requests not observed exactly once: %d", mainEvents)
	}
}

func TestRequestObservationErrorFinalizesRunAndTurn(t *testing.T) {
	observer, capture := probeObserver()
	provider := observer.wrap(requestProbeProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		return nil, fmt.Errorf("nonretryable provider failure")
	}})
	core := agentcore.New(agentcore.Config{
		ModelConfig:     agentcore.ModelConfig{Provider: provider, Model: "mock", Streaming: true},
		ExecutionConfig: agentcore.ExecutionConfig{MaxTurns: 3}, Lifecycle: observer,
	})
	defer core.Close()
	if _, err := core.Run(context.Background(), "fail"); err == nil {
		t.Fatal("observer swallowed provider failure")
	}
	if len(capture.timings) != 2 || capture.timings[0].Status != "failed" || capture.timings[1].Status != "failed" ||
		observer.runClock != nil || observer.turnClock != nil {
		t.Fatalf("failed run timing was not finalized: %+v", capture.timings)
	}
}
