package sqlite

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestTransitionSnapshotReplacesAtomicallyAndPreservesRichMessagesAfterReopen(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	old := agentcore.StateSnapshot{Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "old long history"}}}
	if err := store.Save(ctx, "session", old); err != nil {
		t.Fatal(err)
	}
	replacement := agentcore.StateSnapshot{Status: agentcore.StatusIdle, Turn: 7, Messages: []agentcore.Message{
		{ID: "summary", Role: agentcore.RoleSystem, Type: agentcore.MessageTypeCompactionSummary, Content: "compact summary", Metadata: map[string]any{"asset": "retained.img"}},
		{Role: agentcore.RoleUser, Name: "covo_inbox", Content: "external data", ToolCalls: []agentcore.ToolCall{}, Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindText, Text: "retained block"}}},
	}}
	if err := store.ReplaceTransitionSnapshot(ctx, "session", replacement); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.Load(ctx, "session")
	if err != nil {
		t.Fatal(err)
	}
	// JSON omitempty normalizes nil/empty slices; compare their stored semantics.
	wantJSON, _ := json.Marshal(replacement.Messages)
	gotJSON, _ := json.Marshal(got.Messages)
	if string(wantJSON) != string(gotJSON) || got.Turn != 7 {
		t.Fatalf("restart did not restore the validated compact history: %s %v", gotJSON, err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id='session'`).Scan(&count); err != nil || count != 2 {
		t.Fatal("old history was appended rather than replaced")
	}
	if err := store.Save(ctx, "copy", agentcore.StateSnapshot{}); err != nil {
		t.Fatal(err)
	}
	if err := store.CopyMessages(ctx, "session", "copy"); err != nil {
		t.Fatal(err)
	}
	copied, err := store.Load(ctx, "copy")
	if err != nil {
		t.Fatal(err)
	}
	copyJSON, _ := json.Marshal(copied.Messages)
	if string(copyJSON) != string(gotJSON) {
		t.Fatal("session copying dropped rich transition payloads")
	}
	if _, err := store.db.Exec(`UPDATE messages SET role='system' WHERE session_id='session' AND seq=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(ctx, "session"); err == nil || !strings.Contains(err.Error(), "indexed fields") {
		t.Fatal("corrupt payload/index mismatch was silently accepted")
	}
}

func TestTransitionSnapshotWriteFailureRollsBackDeletedHistory(t *testing.T) {
	store := openWriteTestStore(t, t.TempDir())
	ctx := context.Background()
	if err := store.Save(ctx, "session", agentcore.StateSnapshot{Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "keep original"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_transition BEFORE INSERT ON messages WHEN new.payload_json IS NOT NULL BEGIN SELECT RAISE(ABORT,'storage offline'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceTransitionSnapshot(ctx, "session", agentcore.StateSnapshot{Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "replacement"}}}); err == nil {
		t.Fatal("transition persistence failure was hidden")
	}
	got, err := store.Load(ctx, "session")
	if err != nil || len(got.Messages) != 1 || got.Messages[0].Content != "keep original" {
		t.Fatal("failed transaction lost the original history")
	}
}

func TestTransitionPayloadColumnMigratesLegacyRows(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := store.Save(ctx, "session", agentcore.StateSnapshot{Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "legacy"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`ALTER TABLE messages DROP COLUMN payload_json`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.Load(ctx, "session")
	if err != nil || len(got.Messages) != 1 || got.Messages[0].Content != "legacy" {
		t.Fatal("additive transition payload migration lost legacy messages")
	}
}
