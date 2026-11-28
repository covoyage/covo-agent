package sqlite

import (
	"encoding/json"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestAppendPathsPreserveRichMessagesWithoutChangingAppendSemantics(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := agentcore.Message{ID: "first", Role: agentcore.RoleUser, Blocks: []agentcore.ContentBlock{
		{Kind: agentcore.BlockKindText, Text: "typed prompt"},
		{Kind: agentcore.BlockKindText, Text: "display-only", Audience: []agentcore.Role{agentcore.RoleUser}},
		{Kind: agentcore.BlockKindImage, URL: "data:image/png;base64,aW1hZ2U="},
		{Kind: "resource", Text: "embedded text"},
	}, Metadata: map[string]any{"resource": "fixture://context"}}
	second := agentcore.Message{ID: "second", Role: agentcore.RoleAssistant, Content: "answer", Type: "fixture-response"}
	if err := store.Save(t.Context(), "session", agentcore.StateSnapshot{Messages: []agentcore.Message{first}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(t.Context(), "session", agentcore.StateSnapshot{Messages: []agentcore.Message{second}}); err != nil {
		t.Fatal(err)
	}
	third := agentcore.Message{
		Role: agentcore.RoleTool, Content: "partial fixture result", ToolCallID: "call", Name: "fixture",
		ToolOutcome: &agentcore.ToolOutcome{Status: agentcore.ToolOutcomeFailed, Error: "operation failed"},
	}
	if err := store.AppendMessage(t.Context(), "session", third); err != nil {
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
	snapshot, err := store.Load(t.Context(), "session")
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal([]agentcore.Message{first, second, third})
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(snapshot.Messages)
	if err != nil || string(got) != string(want) {
		t.Fatalf("append lost rich content: got=%s want=%s err=%v", got, want, err)
	}
	if err := store.ReplaceACPSnapshot(t.Context(), "session", snapshot); err != nil {
		t.Fatal(err)
	}
	resaved, err := store.Load(t.Context(), "session")
	if err != nil || len(resaved.Messages) != 3 {
		t.Fatal("ACP lifecycle save duplicated history", err)
	}
}

func TestAppendInvalidRichMetadataFailsWithoutPartialWrites(t *testing.T) {
	store := openWriteTestStore(t, t.TempDir())
	original := agentcore.Message{Role: agentcore.RoleUser, Content: "preserve"}
	if err := store.Save(t.Context(), "session", agentcore.StateSnapshot{Messages: []agentcore.Message{original}}); err != nil {
		t.Fatal(err)
	}
	bad := agentcore.Message{Role: agentcore.RoleUser, Content: "invalid", Metadata: map[string]any{"unsupported": make(chan string)}}
	for _, append := range []func() error{
		func() error {
			return store.Save(t.Context(), "session", agentcore.StateSnapshot{Messages: []agentcore.Message{original, bad}})
		},
		func() error { return store.AppendMessage(t.Context(), "session", bad) },
	} {
		if err := append(); err == nil {
			t.Fatal("invalid metadata was silently dropped")
		}
		snapshot, err := store.Load(t.Context(), "session")
		if err != nil || len(snapshot.Messages) != 1 || snapshot.Messages[0].Content != "preserve" {
			t.Fatal("failed append partially modified history", err)
		}
	}
}
