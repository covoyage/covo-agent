package tools

import (
	"context"
	"log/slog"
	"testing"

	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
	"github.com/covoyage/covonaut/agentcore"
)

func TestSpawnCompletionPersistsBeforeNotifyAndPinsOriginalSession(t *testing.T) {
	parent := agentcore.New(agentcore.Config{})
	defer parent.Close()
	var extension *Extension
	notified := 0
	extension = NewExtension(ExtensionConfig{HomeDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler),
		SpawnNotifyFunc: func(ctx context.Context, _, _, _ string, _ error) {
			notified++
			origin, ok := toolssubagent.SpawnOriginFromContext(ctx)
			if !ok || origin.Parent != parent || origin.SessionID != "original" || origin.MessageID <= 0 {
				t.Fatalf("lost origin: %+v", origin)
			}

			messages, err := extension.InboxStore().Peek("original")
			if notified == 1 && (err != nil || len(messages) != 1 || messages[0].ID != origin.MessageID) {
				t.Fatalf("notification preceded durable send: %+v %v", messages, err)
			}
		}})
	extension.SetGoalStore(nil, func() string { return "replacement-session" })
	ctx := toolssubagent.WithSpawnOrigin(context.Background(), toolssubagent.SpawnOrigin{Parent: parent, SessionID: "original", WakeScope: "scope"})
	extension.onSpawnComplete(ctx, "child", "task", "result", nil)
	if count, _ := extension.InboxStore().Count("replacement-session"); count != 0 {
		t.Fatal("result sent to mutable current session")
	}
	if err := extension.Dispose(); err != nil {
		t.Fatal(err)
	}
	extension.onSpawnComplete(ctx, "late-child", "task", "late", nil)
	if notified != 2 {
		t.Fatal("late completion notification missing")
	}
}

func TestCapturedEmptyParentCannotRebindToCurrentSession(t *testing.T) {
	notified := false
	extension := NewExtension(ExtensionConfig{HomeDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler),
		SpawnNotifyFunc: func(ctx context.Context, _, _, _ string, _ error) {
			notified = true
			origin, _ := toolssubagent.SpawnOriginFromContext(ctx)
			if origin.SessionID != "" || origin.MessageID != 0 {
				t.Fatalf("unsaved result acquired a different parent or old delivery ID: %+v", origin)
			}
		}})
	t.Cleanup(func() {
		if err := extension.Dispose(); err != nil {
			t.Error(err)
		}
	})
	extension.SetGoalStore(nil, func() string { return "new-session" })
	ctx := toolssubagent.WithSpawnOrigin(context.Background(), toolssubagent.SpawnOrigin{MessageID: 42})
	extension.onSpawnComplete(ctx, "child", "task", "late result", nil)
	if !notified {
		t.Fatal("unsaved completion was not reported")
	}
	if count, err := extension.InboxStore().Count("new-session"); err != nil || count != 0 {
		t.Fatalf("empty captured parent was redirected: %d %v", count, err)
	}
}
