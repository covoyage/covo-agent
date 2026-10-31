package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/lifecycle"
	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covonaut/agentcore"
)

func TestStreamStallCannotBecomeAcceptedAssistantOutput(t *testing.T) {
	stopped := make(chan struct{})
	base := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		input := make(chan agentcore.StreamDelta, 2)
		input <- agentcore.StreamDelta{Content: "unfinished generated answer", Usage: &agentcore.TokenUsage{PromptTokens: 13}}
		input <- agentcore.StreamDelta{Usage: &agentcore.TokenUsage{CompletionTokens: 7}}
		go func() { <-ctx.Done(); close(stopped) }()
		return input, nil
	}}
	observer, capture := probeObserver()
	cost := NewCostTracker("openai", "gpt-4o")
	recorder := rollout.NewRecorder(rollout.RecorderConfig{Logger: slog.New(slog.DiscardHandler)})
	provider := NewCostTrackingMiddleware(cost, nil, nil)(observer.wrap(base))
	provider = NewStreamHealthMiddleware(nil, 15*time.Millisecond, time.Second)(provider)
	recorder.SetInner(provider)
	core := agentcore.New(agentcore.Config{
		ModelConfig: agentcore.ModelConfig{Model: "gpt-4o", Provider: recorder, Streaming: true},
		RetryConfig: &agentcore.RetryConfig{MaxRetries: 0}, ExecutionConfig: agentcore.ExecutionConfig{MaxTurns: 2}, Lifecycle: observer,
	})
	defer core.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := core.Run(ctx, "do not accept interrupted generation"); !errors.Is(err, ErrStreamStalled) {
		t.Fatalf("stall was masked as success: %v", err)
	}
	waitStreamSignal(t, stopped)
	for _, message := range core.State().Messages() {
		if message.Role == agentcore.RoleAssistant {
			t.Fatal("stalled partial response entered accepted conversation")
		}
	}
	snapshot, err := recorder.Rollout()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Turns) != 1 || len(snapshot.Turns[0].Interactions) != 1 {
		t.Fatal("stalled attempt missing from rollout")
	}
	interaction := snapshot.Turns[0].Interactions[0]
	if interaction.Response.Content != "unfinished generated answer" || !strings.Contains(interaction.Error, ErrStreamStalled.Error()) ||
		interaction.Response.PromptTokens != 13 || interaction.Response.CompletionTokens != 7 {
		t.Fatalf("failed inference or merged usage was lost: %+v", interaction)
	}
	deadline := time.Now().Add(time.Second)
	for cost.CurrentUsage().RequestCount == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if usage := cost.CurrentUsage(); usage.RequestCount != 1 || usage.InputTokens != 13 || usage.OutputTokens != 7 {
		t.Fatalf("partial usage not charged once: %+v", usage)
	}
	deadline = time.Now().Add(time.Second)
	for {
		capture.mu.Lock()
		post := 0
		for _, event := range capture.requests {
			if event.Phase == lifecycle.PostModelRequest {
				post++
			}
		}
		capture.mu.Unlock()
		if post == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("physical model attempt did not finalize its observation")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStreamCostCopiesUsageAndKeepsAttemptsIndependent(t *testing.T) {
	tracker := NewCostTracker("openai", "gpt-4o")
	usage := agentcore.TokenUsage{PromptTokens: 20, CompletionTokens: 5}
	base := requestProbeProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		input := make(chan agentcore.StreamDelta, 3)
		input <- agentcore.StreamDelta{Usage: &usage}
		input <- agentcore.StreamDelta{Usage: &usage}
		input <- agentcore.StreamDelta{Done: true}
		close(input)
		return input, nil
	}}
	provider := NewCostTrackingMiddleware(tracker, nil, nil)(base)
	for range 2 {
		stream, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{Model: "gpt-4o"})
		if err != nil {
			t.Fatal(err)
		}
		drainStream(t, stream)
	}
	usage.PromptTokens = 999
	actual := tracker.CurrentUsage()
	if actual.RequestCount != 2 || actual.InputTokens != 40 || actual.OutputTokens != 10 || len(tracker.History()) != 2 {
		t.Fatalf("usage pointers or cumulative snapshots were double-counted: %+v", actual)
	}
}
