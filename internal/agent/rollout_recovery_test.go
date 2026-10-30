package agent

import (
	"context"
	"database/sql"
	"log/slog"
	"testing"

	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
)

func TestRolloutStorageRecoveryAllowsNextUserRun(t *testing.T) {
	t.Setenv("COVO_ROLLOUT", "true")
	home := t.TempDir()
	provider := &streamMockProvider{}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		WorkingDir: t.TempDir(), HomeDir: home, ToolProfile: "minimal",
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(home))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER reject_rollout BEFORE INSERT ON rollout_events BEGIN SELECT RAISE(ABORT,'storage offline'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.RunDirect(context.Background(), "storage is offline"); err == nil {
		t.Fatal("run did not report storage failure")
	}
	if provider.calls != 0 {
		t.Fatal("provider called before journal became writable")
	}
	if _, err := db.Exec(`DROP TRIGGER reject_rollout`); err != nil {
		t.Fatal(err)
	}
	output, err := ca.RunDirect(context.Background(), "storage recovered")
	if err != nil || output != "direct-response" {
		t.Fatalf("new run did not recover pending trace: output=%q err=%v", output, err)
	}
	snapshot, err := ca.RolloutRecorder().Rollout()
	if err != nil {
		t.Fatal(err)
	}
	foundRecoveredResponse := false
	for _, turn := range snapshot.Turns {
		for _, interaction := range turn.Interactions {
			foundRecoveredResponse = foundRecoveredResponse || interaction.Response.Content == "direct-response"
		}
	}
	if !foundRecoveredResponse {
		t.Fatal("recovered run response not persisted")
	}
}
