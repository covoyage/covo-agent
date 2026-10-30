package agent

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type observationStartupRejection struct {
	agentcore.BaseLifecycleHook
}

func (observationStartupRejection) BeforeAgentRun(context.Context, *agentcore.AgentRunContext) error {
	return errors.New("startup rejected")
}

func TestRequestObservationRejectedStartupStillClosesRunTiming(t *testing.T) {
	provider := &streamMockProvider{}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal",
		Logger: slog.New(slog.DiscardHandler), LifecycleHooks: []agentcore.LifecycleHook{observationStartupRejection{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	if _, err := ca.RunDirect(context.Background(), "rejected before provider"); err == nil {
		t.Fatal("startup rejection disappeared")
	}
	run, _ := ca.WallTiming()
	if run.Scope != "run" || run.Status != "failed" || ca.requestObserver.runClock != nil ||
		ca.requestObserver.turnClock != nil || provider.calls != 0 {
		t.Fatalf("rejected startup leaked timing or called provider: run=%+v calls=%d", run, provider.calls)
	}
}

func TestRequestObservationPreservesProviderPanicsAndEndsAttempt(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		observer, capture := probeObserver()
		cause := errors.New("provider panic")
		provider := observer.wrap(requestProbeProvider{
			complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
				panic(cause)
			},
			stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
				panic(cause)
			},
		})
		func() {
			defer func() {
				if got := recover(); got != cause {
					t.Fatalf("provider panic was swallowed/replaced: %v", got)
				}
			}()
			if streaming {
				provider.Stream(context.Background(), &agentcore.ProviderRequest{})
			} else {
				provider.Complete(context.Background(), &agentcore.ProviderRequest{})
			}
		}()
		if len(capture.requests) != 2 || capture.requests[1].Status != "failed" {
			t.Fatalf("panicking attempt has no final observation: %+v", capture.requests)
		}
	}
}
