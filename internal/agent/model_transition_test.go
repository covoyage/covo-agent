package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestModelTransitionBudgetIncludesSchemasAndOutputReserve(t *testing.T) {
	request := &agentcore.ProviderRequest{Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: strings.Repeat("x", 280)}}}
	used, limit, err := requestInputBudget(request, 100)
	if err != nil || used != 77 || limit != 75 {
		t.Fatalf("incorrect threshold measurement: used=%d limit=%d err=%v", used, limit, err)
	}
	request.Messages[0].Content = strings.Repeat("x", 272)
	used, limit, err = requestInputBudget(request, 100)
	if err != nil || used != limit {
		t.Fatal("exact 75% boundary was not measured inclusively")
	}
	if _, limit, err := requestInputBudget(request, 101); err != nil || limit != 75 {
		t.Fatal("quarter-window reserve rounded below 25%")
	}
	request.Tools = []agentcore.ToolDefinition{{Name: "tool", Parameters: map[string]any{"type": "object"}}}
	used, _, err = requestInputBudget(request, 100)
	if err != nil || used <= limit {
		t.Fatal("tool schema overhead was ignored")
	}
	request.MaxTokens = 40
	_, limit, err = requestInputBudget(request, 100)
	if err != nil || limit != 60 {
		t.Fatal("larger explicit output reserve was ignored")
	}
	request.Tools[0].Parameters["invalid"] = make(chan int)
	if _, _, err := requestInputBudget(request, 100); err == nil {
		t.Fatal("invalid schema silently lowered estimated pressure")
	}
}

func TestFinalSwitchedModelRequestBudgetRejectsPostHookExpansion(t *testing.T) {
	ca := historyAgentFixture(t)
	ca.transitionBudget.Store(true)
	var calls int
	base := requestProbeProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		calls++
		return &agentcore.ProviderResponse{}, nil
	}}
	provider := &transitionBudgetProvider{ca: ca, inner: base}
	request := &agentcore.ProviderRequest{Model: ca.model, Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: strings.Repeat("huge", 128000)}}}
	ctx := agentcore.WithRunInfo(context.Background(), agentcore.RunInfo{Component: "model"})
	if _, err := provider.Complete(ctx, request); err == nil || calls != 0 {
		t.Fatal("post-preparation expansion reached the selected provider")
	}
	request.Messages = []agentcore.Message{{Role: agentcore.RoleUser, Content: "small final request"}}
	if _, err := provider.Complete(ctx, request); err != nil || calls != 1 {
		t.Fatal("valid final request was blocked")
	}
}

func TestLegacyInPlaceModelRebuildFailsWithoutChangingOldState(t *testing.T) {
	ca := historyAgentFixture(t)
	old := ca.Core()
	old.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "keep"})
	if err := ca.Rebuild(ca.mode, ca.baseCfg.Provider, ca.providerName, "different-model", ca.workDir, ca.homeDir); err == nil {
		t.Fatal("unsafe legacy model replacement was allowed")
	}
	if ca.Core() != old || ca.model == "different-model" || old.State().Messages()[0].Content != "keep" {
		t.Fatal("legacy refusal modified current agent")
	}
}

func TestModelTransitionRejectsCancelledPreparation(t *testing.T) {
	ca := historyAgentFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ca.PrepareModelTransition(ctx, ca, ca.State().Snapshot()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled transition proceeded: %v", err)
	}
}
