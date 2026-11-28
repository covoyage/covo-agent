package agent

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type streamWarningHandler struct{ warnings chan struct{} }

func (*streamWarningHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *streamWarningHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Level == slog.LevelWarn {
		select {
		case h.warnings <- struct{}{}:
		default:
		}
	}
	return nil
}
func (h *streamWarningHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *streamWarningHandler) WithGroup(string) slog.Handler      { return h }

func waitStreamSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatal("stream lifecycle did not settle")
	}
}
func drainStream(t *testing.T, stream <-chan agentcore.StreamDelta) []agentcore.StreamDelta {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	var deltas []agentcore.StreamDelta
	for {
		select {
		case delta, ok := <-stream:
			if !ok {
				return deltas
			}
			deltas = append(deltas, delta)
		case <-timer.C:
			t.Fatal("stream did not close")
			return nil
		}
	}
}

func TestStreamHealthSlowConsumerRetainsEveryProtocolDelta(t *testing.T) {
	expected := []agentcore.StreamDelta{
		{Content: "text"}, {ToolCalls: []agentcore.ToolCallDelta{{ID: "call", Name: "tool", Arguments: `{"value":`}}},
		{ToolCalls: []agentcore.ToolCallDelta{{Arguments: `"complete"}`}}},
		{Usage: &agentcore.TokenUsage{PromptTokens: 13}}, {Usage: &agentcore.TokenUsage{CompletionTokens: 7}},
		{Done: true, FinishReason: "tool_calls"},
	}
	input := make(chan agentcore.StreamDelta, len(expected))
	for _, delta := range expected {
		input <- delta
	}
	close(input)
	warnings := make(chan struct{}, 10)
	var upstream context.Context
	provider := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		upstream = ctx
		return input, nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, err := NewStreamHealthMiddleware(slog.New(&streamWarningHandler{warnings}), 15*time.Millisecond, time.Millisecond)(provider).Stream(ctx, &agentcore.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	waitStreamSignal(t, warnings)
	// Consumer backpressure must not count as upstream inactivity.
	time.Sleep(40 * time.Millisecond)
	got := drainStream(t, stream)
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("protocol deltas lost, duplicated or changed: %#v", got)
	}
	if upstream.Err() == nil {
		t.Fatal("normal EOF did not release upstream context")
	}
}

func TestStreamHealthStallIsAnErrorAndCancelsUpstream(t *testing.T) {
	upstreamStopped := make(chan struct{})
	provider := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		go func() { <-ctx.Done(); close(upstreamStopped) }()
		return make(chan agentcore.StreamDelta), nil
	}}
	stream, err := NewStreamHealthMiddleware(nil, 10*time.Millisecond, time.Second)(provider).Stream(context.Background(), &agentcore.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := drainStream(t, stream)
	if len(got) != 1 || !errors.Is(got[0].Err, ErrStreamStalled) || got[0].Done {
		t.Fatalf("stall looked like successful truncated output: %+v", got)
	}
	waitStreamSignal(t, upstreamStopped)
}

func TestStreamHealthToolArgumentStallReportsToolAndCapsRetries(t *testing.T) {
	provider := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		ch := make(chan agentcore.StreamDelta, 1)
		ch <- agentcore.StreamDelta{
			ToolCalls: []agentcore.ToolCallDelta{{Index: 0, ID: "call_1", Name: "write_file", Arguments: `{"path":"a.go","content":"`}},
		}
		return ch, nil
	}}
	stream, err := NewStreamHealthMiddleware(nil, 15*time.Millisecond, time.Second)(provider).Stream(context.Background(), &agentcore.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := drainStream(t, stream)
	if len(got) != 2 {
		t.Fatalf("expected 1 tool delta + 1 stall error, got %+v", got)
	}
	stallErr := got[1].Err
	if !errors.Is(stallErr, ErrStreamStalled) || !strings.Contains(stallErr.Error(), `"write_file"`) {
		t.Fatalf("expected tool-specific stall error, got: %v", stallErr)
	}
	var retryCap interface{ MaxProviderRetries() int64 }
	if !errors.As(stallErr, &retryCap) || retryCap.MaxProviderRetries() != 1 {
		t.Fatalf("expected tool-argument stall retry cap of 1, got: %T (%v)", stallErr, stallErr)
	}
}

func TestStreamHealthClosesWithoutWaitingForUncooperativeProvider(t *testing.T) {
	for _, mode := range []string{"eof", "error", "cancel-idle", "cancel-blocked", "startup-error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			received := make(chan struct{})
			var upstream context.Context
			cause := errors.New("original provider failure")
			provider := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
				upstream = ctx
				input := make(chan agentcore.StreamDelta, 1)
				switch mode {
				case "eof":
					close(input)
				case "error":
					input <- agentcore.StreamDelta{Err: cause}
				case "cancel-blocked":
					input = make(chan agentcore.StreamDelta)
					go func() {
						select {
						case input <- agentcore.StreamDelta{Content: "blocked"}:
							close(received)
						case <-ctx.Done():
						}
					}()
				case "startup-error":
					return nil, cause
				}
				return input, nil
			}}
			warnings := make(chan struct{}, 1)
			stream, err := NewStreamHealthMiddleware(slog.New(&streamWarningHandler{warnings}), time.Minute, time.Millisecond)(provider).Stream(ctx, &agentcore.ProviderRequest{})
			if mode == "startup-error" {
				if err != cause || upstream.Err() == nil {
					t.Fatal("startup error lost or context leaked")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "cancel-idle" {
				cancel()
			}
			if mode == "cancel-blocked" {
				waitStreamSignal(t, received)
				waitStreamSignal(t, warnings)
				cancel()
			}
			got := drainStream(t, stream)
			if mode == "error" && (len(got) != 1 || got[0].Err != cause) {
				t.Fatal("terminal error was changed")
			}
			if upstream.Err() == nil {
				t.Fatal("stream completion leaked upstream context")
			}
		})
	}
}

type streamCostCapture struct {
	mu         sync.Mutex
	calls      int
	settled    chan struct{}
	contextErr error
}

func (c *streamCostCapture) RecordCost(ctx context.Context, _ string, _ float64, _ string, _ string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.contextErr = ctx.Err()
	if c.calls == 1 {
		close(c.settled)
	}
}

func TestStreamMiddlewareStartupPanicReleasesContext(t *testing.T) {
	for _, kind := range []string{"cost", "health"} {
		t.Run(kind, func(t *testing.T) {
			cause := errors.New("provider startup panic")
			var upstream context.Context
			base := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
				upstream = ctx
				panic(cause)
			}}
			var provider agentcore.Provider
			if kind == "cost" {
				provider = NewCostTrackingMiddleware(NewCostTracker("openai", "gpt-4o"), nil, nil)(base)
			} else {
				provider = NewStreamHealthMiddleware(nil, 0, 0)(base)
			}
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				provider.Stream(context.Background(), &agentcore.ProviderRequest{})
			}()
			if recovered != cause || upstream == nil || upstream.Err() == nil {
				t.Fatal("startup panic was swallowed/replaced or leaked the owned context")
			}
		})
	}
}

func TestStreamCostMergesUsageAndSettlesOnceOnAllExitPaths(t *testing.T) {
	for _, mode := range []string{"eof", "error", "cancel-blocked", "no-usage", "startup-error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			input := make(chan agentcore.StreamDelta)
			sent := make(chan struct{})
			providerStopped := make(chan struct{})
			cause := errors.New("stream failure")
			provider := requestProbeProvider{stream: func(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
				if mode == "startup-error" {
					return nil, cause
				}
				go func() {
					defer close(providerStopped)
					if mode == "no-usage" {
						close(input)
						return
					}
					usage := []agentcore.TokenUsage{{PromptTokens: 50}, {PromptTokens: 50}, {CompletionTokens: 10}, {CompletionTokens: 7}}
					for i := range usage {
						select {
						case input <- agentcore.StreamDelta{Usage: &usage[i]}:
						case <-ctx.Done():
							return
						}
					}
					if mode == "cancel-blocked" {
						close(sent)
						<-ctx.Done()
						return
					}
					if mode == "error" {
						select {
						case input <- agentcore.StreamDelta{Err: cause, Usage: &agentcore.TokenUsage{CompletionTokens: 12}}:
						case <-ctx.Done():
						}
						<-ctx.Done()
						return
					}
					input <- agentcore.StreamDelta{Done: true}
					close(input)
				}()
				return input, nil
			}}
			tracker := NewCostTracker("openai", "gpt-4o")
			capture := &streamCostCapture{settled: make(chan struct{})}
			stream, err := NewCostTrackingMiddleware(tracker, capture, nil)(provider).Stream(ctx, &agentcore.ProviderRequest{Model: "gpt-4o"})
			if mode == "startup-error" {
				if err != cause || tracker.CurrentUsage().RequestCount != 0 {
					t.Fatal("startup failure created a charge")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "cancel-blocked" {
				for range 3 {
					select {
					case <-stream:
					case <-time.After(time.Second):
						t.Fatal("missing usage delta")
					}
				}
				waitStreamSignal(t, sent)
				cancel()
			}
			got := drainStream(t, stream)
			waitStreamSignal(t, providerStopped)
			actual := tracker.CurrentUsage()
			if mode == "no-usage" {
				if actual.RequestCount != 0 || len(tracker.History()) != 0 {
					t.Fatal("missing usage was guessed")
				}
				return
			}
			waitStreamSignal(t, capture.settled)
			expectedOutput := 10
			if mode == "error" {
				expectedOutput = 12
			}
			if actual.RequestCount != 1 || actual.InputTokens != 50 || actual.OutputTokens != expectedOutput || tracker.LastPromptTokens() != 50 || len(tracker.History()) != 1 {
				t.Fatalf("usage was lost or double charged: %+v", actual)
			}
			capture.mu.Lock()
			if capture.calls != 1 || capture.contextErr != nil {
				t.Errorf("cost metric was duplicated or used cancelled context: calls=%d err=%v", capture.calls, capture.contextErr)
			}
			capture.mu.Unlock()
			if mode == "error" && (len(got) == 0 || got[len(got)-1].Err != cause) {
				t.Fatal("cost tracking masked terminal stream error")
			}
		})
	}
}
