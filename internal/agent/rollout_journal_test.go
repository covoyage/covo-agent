package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestRolloutFailureStopsAgentBeforeModelCall(t *testing.T) {
	t.Setenv("COVO_ROLLOUT", "true")
	provider := &streamMockProvider{}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		WorkingDir: t.TempDir(), HomeDir: t.TempDir(), ToolProfile: "minimal",
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	if err := ca.RolloutStore().Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := ca.RunDirect(context.Background(), "do not run without trace storage"); err == nil {
			t.Fatal("agent ignored failed rollout persistence")
		}
	}
	if provider.calls != 0 || ca.RolloutRecorder().Err() == nil {
		t.Fatalf("model executed with failed trace persistence: calls=%d", provider.calls)
	}
}

func TestRolloutInitializationDoesNotFallBackToUnboundedMemory(t *testing.T) {
	t.Setenv("COVO_ROLLOUT", "true")
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "sessions.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: &streamMockProvider{}, ProviderName: "mock", Model: "mock",
		WorkingDir: t.TempDir(), HomeDir: home, ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler),
	})
	if err == nil {
		ca.Close()
		t.Fatal("rollout initialization silently fell back to in-memory tracing")
	}
}

func TestRolloutJournalRemainsCompleteAcrossRuns(t *testing.T) {
	t.Setenv("COVO_ROLLOUT", "true")
	provider := &streamMockProvider{}
	work, home := t.TempDir(), t.TempDir()
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		WorkingDir: work, HomeDir: home, ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	ctx := context.Background()
	for range 3 {
		if _, err := ca.RunDirect(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
	}
	oldID := ca.RolloutRecorder().ID()
	snapshot, err := ca.RolloutStore().Get(ctx, oldID)
	if err != nil {
		t.Fatal(err)
	}
	mainCalls := 0
	for _, turn := range snapshot.Turns {
		for _, interaction := range turn.Interactions {
			if interaction.Kind == "main" {
				mainCalls++
			}
		}
	}
	if mainCalls != 3 {
		t.Fatalf("main interactions lost across runs: %d", mainCalls)
	}
}
