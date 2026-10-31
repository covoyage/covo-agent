package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/covoyage/covo-agent/internal/toolbinding"
	"github.com/covoyage/covo-agent/internal/tools/capability"
	"github.com/covoyage/covonaut/agentcore"
)

func TestToolIdentityRequiresCoordinatedSDK(t *testing.T) {
	if toolbinding.Supported() {
		return
	}
	home := filepath.Join(t.TempDir(), "must-not-create")
	ca, err := NewCovoAgent(CovoAgentConfig{HomeDir: home, WorkingDir: t.TempDir(), Provider: &streamMockProvider{}})
	if ca != nil || !errors.Is(err, toolbinding.ErrUnsupportedSDK) {
		t.Fatal("unprotected SDK was permitted to initialize an Agent", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatal("unsupported SDK check happened after filesystem side effects")
	}
}

type identityProvider struct {
	ca          *CovoAgent
	requests    int
	replacement *agentcore.Tool
}

func (*identityProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return nil, errors.New("unexpected non-streaming request")
}

func (p *identityProvider) Stream(_ context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	p.requests++
	if p.requests == 1 {
		p.ca.Core().RegisterTools(p.replacement)
	}
	out := make(chan agentcore.StreamDelta, 1)
	if p.requests <= 2 {
		out <- agentcore.StreamDelta{Done: true, FinishReason: "tool_calls", ToolCalls: []agentcore.ToolCallDelta{
			{Index: 0, ID: "identity-call", Name: "identity_target", Arguments: "{}"},
		}}
	} else {
		out <- agentcore.StreamDelta{Done: true, FinishReason: "stop", Content: "done"}
	}
	close(out)
	return out, nil
}

func TestToolIdentityActualModelRejectsSameSchemaReplacement(t *testing.T) {
	if !toolbinding.Supported() {
		t.Skip("coordinated SDK required; refusal is verified separately")
	}
	t.Setenv("COVO_STOP_GATE", "false")
	t.Setenv("COVO_VERIFICATION_GUARD", "false")
	oldCalls, newCalls := &atomic.Int64{}, &atomic.Int64{}
	makeTool := func(calls *atomic.Int64) *agentcore.Tool {
		tool := &agentcore.Tool{Name: "identity_target", Parameters: map[string]any{"type": "object"},
			Func: func(context.Context, json.RawMessage) (any, error) { calls.Add(1); return "called", nil }}
		capability.Declare(tool, capability.Metadata{Kind: capability.Read})
		return tool
	}
	provider := &identityProvider{replacement: makeTool(newCalls)}
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		WorkingDir: t.TempDir(), HomeDir: t.TempDir(), ToolProfile: "full", ToolsetOverride: []string{"full"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	provider.ca = ca
	ca.Core().RegisterTools(makeTool(oldCalls))
	if _, err := ca.RunDirect(context.Background(), "invoke identity_target"); err != nil {
		t.Fatal(err)
	}
	if provider.requests != 3 || oldCalls.Load() != 0 || newCalls.Load() != 1 {
		t.Fatalf("same-schema implementation was rebound: requests=%d old=%d new=%d", provider.requests, oldCalls.Load(), newCalls.Load())
	}
	found := false
	for _, message := range ca.Core().State().Messages() {
		found = found || message.Role == agentcore.RoleTool && strings.Contains(message.Content, "registration changed")
	}
	if !found {
		t.Fatal("registration refusal was not visible in model history")
	}
}
