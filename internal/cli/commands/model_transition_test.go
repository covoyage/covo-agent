package commands

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/agent"
	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	"github.com/covoyage/covonaut/agentcore"
)

type blockedSwitchProvider struct{ entered chan struct{} }

func (p *blockedSwitchProvider) Complete(ctx context.Context, _ *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	close(p.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}
func (*blockedSwitchProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return nil, errors.New("unused")
}

func TestStopDuringModelSwitchPreparationPreservesOldAgent(t *testing.T) {
	source := &blockedSwitchProvider{entered: make(chan struct{})}
	factory := runtimeapp.NewAgentFactory(agent.CovoAgentConfig{HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler)}, nil)
	request := runtimeapp.AgentRequest{Mode: agent.ModeGeneral, Provider: source, ProviderName: "mock", Model: "old", ContextLength: 128000}
	old, err := factory.New(request)
	if err != nil {
		t.Fatal(err)
	}
	old.State().AddMessage(agentcore.Message{Role: agentcore.RoleSystem, Content: "original"})
	for range 24 {
		old.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: strings.Repeat("old history ", 700)})
	}
	s := &interactiveSession{agentRuntime: runtimeapp.NewAgentRuntime(factory, old)}
	t.Cleanup(s.agentRuntime.Close)
	baseline := old.State().Snapshot()
	request.Model = "target"
	request.ContextLength = 16000
	request.Provider = &wakeTestProvider{}
	if _, supported := any(old.Core()).(interface {
		PreviewModelRequest(context.Context, []agentcore.Message) (*agentcore.ProviderRequest, error)
	}); !supported {
		if _, err := s.replaceAgent(request, true); !errors.Is(err, agent.ErrModelTransitionSDK) {
			t.Fatal("old SDK did not reject unsupported preparation")
		}
		return
	}
	done := make(chan error, 1)
	go func() { _, err := s.replaceAgent(request, true); done <- err }()
	select {
	case <-source.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("switch never entered source compaction")
	}
	if !s.busy.Load() || !s.interruptCurrentRun() {
		t.Fatal("Stop could not interrupt model-switch preparation")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("switch cancellation was masked: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled switch did not finish")
	}
	if s.agentRuntime.Current() != old || s.busy.Load() || s.cancelRun.Load() != nil || !reflect.DeepEqual(old.State().Snapshot(), baseline) {
		t.Fatal("cancelled preparation replaced old state or leaked busy/cancel ownership")
	}
}
