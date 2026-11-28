package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type richPromptProvider struct {
	messages []agentcore.Message
}

func (*richPromptProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return &agentcore.ProviderResponse{Content: "fixture summary"}, nil
}

func (p *richPromptProvider) Stream(ctx context.Context, request *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	p.messages = request.Messages
	stream := make(chan agentcore.StreamDelta, 2)
	stream <- agentcore.StreamDelta{Content: "fixture response"}
	stream <- agentcore.StreamDelta{Done: true, FinishReason: "stop"}
	close(stream)
	return stream, nil
}

func TestRichPromptUsesNormalRuntimeAndPersistsOneUserMessage(t *testing.T) {
	provider := &richPromptProvider{}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal",
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	image := "data:image/png;base64,aW1hZ2U="
	message := agentcore.Message{Role: agentcore.RoleUser, Blocks: []agentcore.ContentBlock{
		{Kind: agentcore.BlockKindText, Text: "inspect this image"},
		{Kind: agentcore.BlockKindText, Text: "synthetic context", Audience: []agentcore.Role{agentcore.RoleAssistant}},
		{Kind: agentcore.BlockKindText, Text: "UI-only data", Audience: []agentcore.Role{agentcore.RoleUser}},
		{Kind: agentcore.BlockKindImage, URL: image},
	}}
	if _, err := ca.RunWithMessage(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	userCount := 0
	for _, sent := range provider.messages {
		if sent.Role != agentcore.RoleUser {
			continue
		}
		userCount++
		if strings.Contains(sent.Content, "UI-only data") || !strings.Contains(sent.Content, "synthetic context") {
			t.Fatal("prompt audience did not reach the provider boundary correctly")
		}
		textCount := strings.Count(sent.Content, "inspect this image")
		imageCount := 0
		for _, block := range sent.Blocks {
			textCount += strings.Count(block.Text, "inspect this image")
			if block.Kind == agentcore.BlockKindImage && block.URL == image {
				imageCount++
			}
		}
		if textCount != 1 || imageCount != 1 {
			t.Fatalf("rich content was flattened, duplicated or dropped: %+v", sent)
		}
	}
	if userCount != 1 || ca.lease.Busy() {
		t.Fatalf("rich input bypassed queue lifecycle: users=%d busy=%v", userCount, ca.lease.Busy())
	}
	run, _ := ca.WallTiming()
	if run.Scope != "run" {
		t.Fatal("rich input bypassed runtime observability")
	}
	if _, err := ca.RunWithMessage(t.Context(), agentcore.Message{Role: agentcore.RoleSystem, Content: "must reject"}); err == nil {
		t.Fatal("rich input allowed replacing a system message")
	}
}
