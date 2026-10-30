package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/lifecycle"
	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covonaut/agentcore"
)

type requestProbeProvider struct {
	complete func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error)
	stream   func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error)
}

func (p requestProbeProvider) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return p.complete(ctx, req)
}
func (p requestProbeProvider) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return p.stream(ctx, req)
}

type observationCapture struct {
	mu       sync.Mutex
	requests []lifecycle.ModelRequestEvent
	timings  []lifecycle.TimingEvent
}

func (c *observationCapture) observer() lifecycle.Observer {
	return lifecycle.Observer{Name: "capture", ModelRequest: func(event lifecycle.ModelRequestEvent) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.requests = append(c.requests, event)
	}, Timing: func(event lifecycle.TimingEvent) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.timings = append(c.timings, event)
	}}
}

func probeObserver() (*requestObserver, *observationCapture) {
	registry := lifecycle.NewRegistry()
	capture := &observationCapture{}
	registry.RegisterObserver(capture.observer())
	observer := newRequestObserver(registry, slog.New(slog.DiscardHandler), "mock-provider", func() string { return "session" })
	return observer, capture
}

func TestModelObservationValuesCannotAlterProviderAndFailuresAreSafe(t *testing.T) {
	observer, capture := probeObserver()
	observer.registry.RegisterObserver(lifecycle.Observer{Name: "mutate", ModelRequest: func(event lifecycle.ModelRequestEvent) {
		event.Model, event.Status = "changed", "deny"
		panic("ignored diagnostic")
	}})
	observer.BeforeAgentRun(context.Background(), nil)
	observer.BeforeTurn(context.Background(), &agentcore.AgentRunContext{Turn: 1})
	cause := fmt.Errorf("provider failed: Authorization: Bearer private-token")
	provider := observer.wrap(requestProbeProvider{complete: func(_ context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		if req.Model != "original" || req.Messages[0].Content != "do work" {
			t.Fatal("observer changed provider input")
		}
		return &agentcore.ProviderResponse{Content: "partial", Usage: agentcore.TokenUsage{PromptTokens: 7}}, cause
	}})
	response, err := provider.Complete(modelCtxForObservation(), &agentcore.ProviderRequest{Model: "original", Messages: []agentcore.Message{{Role: "user", Content: "do work"}}})
	if err != cause || response.Content != "partial" {
		t.Fatalf("observer changed provider outcome: %+v err=%v", response, err)
	}
	if len(capture.requests) != 2 {
		t.Fatalf("before/after pair missing: %+v", capture.requests)
	}
	before, after := capture.requests[0], capture.requests[1]
	if before.Phase != lifecycle.PreModelRequest || after.Phase != lifecycle.PostModelRequest ||
		before.InvocationID != after.InvocationID || before.CallID != after.CallID || after.RunID == "" ||
		after.SessionID != "session" || after.Model != "original" || after.Status != "failed" ||
		!after.HasUsage || after.PromptTokens != 7 || after.Duration < 0 || strings.Contains(after.Error, "private-token") {
		t.Fatalf("incorrect model observation: before=%+v after=%+v", before, after)
	}
}

func modelCtxForObservation() context.Context {
	return agentcore.WithRunInfo(context.Background(), agentcore.RunInfo{Component: "model"})
}

func TestModelObservationTracksRealCoreRetriesSeparately(t *testing.T) {
	observer, capture := probeObserver()
	calls := 0
	provider := observer.wrap(requestProbeProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("HTTP 503 service unavailable")
		}
		return &agentcore.ProviderResponse{Content: "recovered"}, nil
	}})
	core := agentcore.New(agentcore.Config{
		ModelConfig:     agentcore.ModelConfig{Provider: provider, Model: "mock"},
		RetryConfig:     &agentcore.RetryConfig{MaxRetries: 1, BaseDelayMs: 1, MaxDelayMs: 1},
		ExecutionConfig: agentcore.ExecutionConfig{MaxTurns: 3},
		Lifecycle:       observer,
	})
	defer core.Close()
	output, err := core.Run(context.Background(), "retry once")
	if err != nil || output != "recovered" || calls != 2 {
		t.Fatalf("core retry behavior changed: output=%q calls=%d err=%v", output, calls, err)
	}
	if len(capture.requests) != 4 {
		t.Fatalf("retry attempts not individually observed: %+v", capture.requests)
	}
	first, second := capture.requests[1], capture.requests[3]
	if first.Attempt != 1 || second.Attempt != 2 || first.CallID != second.CallID ||
		first.InvocationID == second.InvocationID || first.Status != "failed" || second.Status != "completed" {
		t.Fatalf("retry correlation wrong: first=%+v second=%+v", first, second)
	}
	if observer.runClock != nil || observer.turnClock != nil || observer.lastRun.Scope != "run" {
		t.Fatal("completed run retained active timing state")
	}
}

func TestModelObservationStreamPassesTrailersAndAccountsPartialUsage(t *testing.T) {
	observer, capture := probeObserver()
	streamErr := errors.New("stream interrupted")
	deltas := []agentcore.StreamDelta{
		{Content: "partial", Usage: &agentcore.TokenUsage{PromptTokens: 5}},
		{Done: true},
		{Usage: &agentcore.TokenUsage{CompletionTokens: 3}},
		{Err: streamErr},
	}
	provider := observer.wrap(requestProbeProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		stream := make(chan agentcore.StreamDelta, len(deltas))
		for _, delta := range deltas {
			stream <- delta
		}
		close(stream)
		return stream, nil
	}})
	stream, err := provider.Stream(modelCtxForObservation(), &agentcore.ProviderRequest{Model: "stream"})
	if err != nil {
		t.Fatal(err)
	}
	var received []agentcore.StreamDelta
	for delta := range stream {
		received = append(received, delta)
	}
	if len(received) != len(deltas) || received[0].Content != "partial" || received[3].Err != streamErr {
		t.Fatal("observer dropped or rewrote stream content/trailers")
	}
	if len(capture.requests) != 2 {
		t.Fatalf("terminal event not exactly once: %+v", capture.requests)
	}
	after := capture.requests[1]
	if !after.Streaming || after.Status != "failed" || !after.HasUsage || after.PromptTokens != 5 || after.CompletionTokens != 3 || after.TotalTokens != 8 {
		t.Fatalf("partial stream accounting wrong: %+v", after)
	}
}

func TestModelObservationStreamCancellationAndStartupFailure(t *testing.T) {
	for _, startupFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(startupFailure), func(t *testing.T) {
			observer, capture := probeObserver()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider := observer.wrap(requestProbeProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
				if startupFailure {
					return nil, context.DeadlineExceeded
				}
				return make(chan agentcore.StreamDelta), nil
			}})
			stream, err := provider.Stream(ctx, &agentcore.ProviderRequest{})
			if startupFailure {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("startup error changed", err)
				}
			} else {
				cancel()
				select {
				case _, ok := <-stream:
					if ok {
						t.Fatal("unexpected cancellation output")
					}
				case <-time.After(time.Second):
					t.Fatal("observer did not finish cancelled stream")
				}
			}
			if len(capture.requests) != 2 || capture.requests[1].Status != "cancelled" {
				t.Fatalf("cancellation event missing: %+v", capture.requests)
			}
		})
	}
}

func TestModelObservationIncludesDedicatedAuxiliaryWithoutDoubleCountingFallback(t *testing.T) {
	observer, capture := probeObserver()
	bare := requestProbeProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		return &agentcore.ProviderResponse{Content: "aux"}, nil
	}}
	ac := NewAuxiliaryClient(observer.wrap(bare), "main", &AuxiliaryConfig{
		Title: &AuxiliaryModelConfig{Provider: "dedicated", Model: "small"},
	}, func(string, string, string) (agentcore.Provider, error) { return bare, nil }, slog.New(slog.DiscardHandler))
	ac.setRequestObserver(observer)
	for _, task := range []AuxiliaryTask{TaskTitle, TaskReview} {
		if _, err := ac.Complete(context.Background(), task, "system", "prompt", 10, 0); err != nil {
			t.Fatal(err)
		}
	}
	if len(capture.requests) != 4 || capture.requests[1].Kind != "title" ||
		capture.requests[1].Provider != "dedicated" || capture.requests[1].Model != "small" ||
		capture.requests[3].Kind != "review" || capture.requests[3].Provider != "mock-provider" {
		t.Fatalf("auxiliary routing observation wrong: %+v", capture.requests)
	}
}

func TestModelObservationLateAuxiliaryDoesNotExtendClosedTimingScope(t *testing.T) {
	observer, capture := probeObserver()
	observer.BeforeAgentRun(context.Background(), nil)
	observer.BeforeTurn(context.Background(), &agentcore.AgentRunContext{Turn: 1})
	started, release := make(chan struct{}), make(chan struct{})
	provider := observer.wrap(requestProbeProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		close(started)
		<-release
		return &agentcore.ProviderResponse{}, nil
	}})
	done := make(chan struct{})
	go func() {
		defer close(done)
		provider.Complete(rollout.WithInteractionKind(context.Background(), "title"), &agentcore.ProviderRequest{})
	}()
	<-started
	observer.AfterAgentRun(context.Background(), nil, "", nil)
	closed := observer.lastRun
	observer.BeforeAgentRun(context.Background(), nil)
	observer.BeforeTurn(context.Background(), &agentcore.AgentRunContext{Turn: 2})
	newClock := observer.runClock
	close(release)
	<-done
	newClock.mu.Lock()
	auxActive := newClock.active[wallAuxiliary]
	newClock.mu.Unlock()
	if observer.lastRun != closed || auxActive != 0 {
		t.Fatal("late old request changed closed/new run timing")
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if capture.requests[0].RunID != capture.requests[1].RunID || capture.requests[1].RunID != closed.RunID {
		t.Fatal("late auxiliary lost original run correlation")
	}
}
