package commands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/tui/chat"

	"github.com/covoyage/covo-agent/internal/agent"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
)

func TestPendingPastedImageCleanupRemovesUnusedTempOnly(t *testing.T) {
	dir := t.TempDir()
	usedTemp := filepath.Join(dir, "paste-used.png")
	droppedTemp := filepath.Join(dir, "paste-dropped.png")
	exitTemp := filepath.Join(dir, "paste-exit.png")
	userFile := filepath.Join(dir, "user-photo.png")
	for _, p := range []string{usedTemp, droppedTemp, exitTemp, userFile} {
		if err := os.WriteFile(p, []byte("png"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	s := &interactiveSession{}
	s.pendingImages.Store(filepath.Base(usedTemp), pendingPastedImage{path: usedTemp, ownedTemp: true})
	s.pendingImages.Store(filepath.Base(droppedTemp), pendingPastedImage{path: droppedTemp, ownedTemp: true})
	s.pendingImages.Store(filepath.Base(userFile), pendingPastedImage{path: userFile, ownedTemp: false})

	expanded := s.expandPendingImages("inspect [image:paste-used.png]")
	if !strings.Contains(expanded, "[image: "+usedTemp+"]") {
		t.Fatalf("expected used placeholder expanded, got %q", expanded)
	}
	if _, err := os.Stat(usedTemp); err != nil {
		t.Fatalf("used temp image should remain on disk: %v", err)
	}
	if _, err := os.Stat(droppedTemp); !os.IsNotExist(err) {
		t.Fatalf("unused owned temp image should have been removed, err=%v", err)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("user-owned image file must NEVER be deleted: %v", err)
	}

	// Unsubmitted owned temp images are cleaned up on session exit.
	s.pendingImages.Store(filepath.Base(exitTemp), pendingPastedImage{path: exitTemp, ownedTemp: true})
	s.pendingImages.Store(filepath.Base(userFile), pendingPastedImage{path: userFile, ownedTemp: false})
	s.cleanupUnusedPastedImages()
	if _, err := os.Stat(exitTemp); !os.IsNotExist(err) {
		t.Fatalf("unsubmitted owned temp image leaked on exit: %v", err)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("user-owned file deleted on exit: %v", err)
	}
}

func TestHandleUserInterruptAppliesAccidentalSteerGraceOnce(t *testing.T) {
	s := &interactiveSession{}
	var cancelled atomic.Int32
	var cf context.CancelFunc = func() { cancelled.Add(1) }
	s.cancelRun.Store(&cf)
	s.lastSteeredAt.Store(time.Now().UnixNano())

	// First Esc immediately after steer is absorbed by the grace window.
	if s.handleUserInterrupt() {
		t.Fatal("first Esc inside steer grace window should not interrupt")
	}
	if cancelled.Load() != 0 {
		t.Fatal("cancel callback invoked during steer grace window")
	}

	// Second intentional Esc immediately interrupts.
	if !s.handleUserInterrupt() || cancelled.Load() != 1 {
		t.Fatalf("second Esc should interrupt immediately: cancelled=%d", cancelled.Load())
	}
}

func TestUndoUnansweredInterruptRestoresStateAndEditor(t *testing.T) {
	ag := agentcore.New(agentcore.Config{})
	defer ag.Close()
	ag.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "prior turn"})
	ag.State().AddMessage(agentcore.Message{Role: agentcore.RoleAssistant, Content: "prior answer"})
	snap := ag.State().Snapshot()

	// Simulate user submitting a prompt and interrupting before any assistant output arrives.
	ag.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "typo prompt"})

	app := chat.NewChatApp(chat.ChatAppConfig{})
	s := &interactiveSession{app: app}
	s.userInterrupted.Store(true)

	if !s.undoUnansweredInterrupt(ag, snap, "typo prompt") {
		t.Fatal("expected unanswered early interrupt to undo and restore")
	}
	if len(ag.State().Messages()) != 2 {
		t.Fatalf("expected rolled-back history length 2, got %d", len(ag.State().Messages()))
	}
	if got := app.Editor().GetValue(); got != "typo prompt" {
		t.Fatalf("expected editor value restored to %q, got %q", "typo prompt", got)
	}

	// Once assistant produces output, interrupting must NOT roll back or overwrite the editor.
	app.Editor().SetValue("")
	ag.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "real prompt"})
	ag.State().AddMessage(agentcore.Message{Role: agentcore.RoleAssistant, Content: "partial answer"})
	s.userInterrupted.Store(true)
	if s.undoUnansweredInterrupt(ag, snap, "real prompt") {
		t.Fatal("interrupt after assistant output must not undo history")
	}
	if len(ag.State().Messages()) != 4 {
		t.Fatalf("expected history preserved at length 4, got %d", len(ag.State().Messages()))
	}
	if got := app.Editor().GetValue(); got != "" {
		t.Fatalf("expected editor left untouched, got %q", got)
	}

	// If the user already typed a new draft while waiting, undo history but do not clobber the draft.
	ag2 := agentcore.New(agentcore.Config{})
	defer ag2.Close()
	snap2 := ag2.State().Snapshot()
	ag2.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "old prompt"})
	app.Editor().SetValue("new draft")
	s.userInterrupted.Store(true)
	if !s.undoUnansweredInterrupt(ag2, snap2, "old prompt") {
		t.Fatal("expected unanswered history rollback")
	}
	if len(ag2.State().Messages()) != 0 {
		t.Fatalf("expected empty history after rollback, got %d", len(ag2.State().Messages()))
	}
	if got := app.Editor().GetValue(); got != "new draft" {
		t.Fatalf("editor draft was clobbered: got %q", got)
	}
}

func TestComposerReplyRoutesFreeTextAskWithoutRawStdin(t *testing.T) {
	app := chat.NewChatApp(chat.ChatAppConfig{})
	s := &interactiveSession{app: app}

	done := make(chan string, 1)
	go func() {
		ans, err := s.awaitComposerReply(context.Background())
		if err != nil {
			done <- "ERR:" + err.Error()
			return
		}
		done <- ans
	}()

	// Wait until reply channel is registered, then submit through dispatchInput.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s.textReplyMu.Lock()
		ready := s.textReplyCh != nil
		s.textReplyMu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.dispatchInput(context.Background(), "/looks-like-slash-answer")
	select {
	case got := <-done:
		if got != "/looks-like-slash-answer" {
			t.Fatalf("composer reply = %q, want %q", got, "/looks-like-slash-answer")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for composer reply")
	}

	// Cancellation unblocks awaitComposerReply cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.awaitComposerReply(ctx); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestCloseActiveSubagentViewRunsPriorCloserOnce(t *testing.T) {
	s := &interactiveSession{}
	var closed atomic.Int32
	s.setSubagentViewOpen("sub-1", func() { closed.Add(1) })
	s.closeActiveSubagentView()
	s.closeActiveSubagentView()
	if closed.Load() != 1 {
		t.Fatalf("expected prior subagent closer called once, got %d", closed.Load())
	}
}

func TestParseEditorCommandWithFlagsAndQuotes(t *testing.T) {
	got := parseEditorCommand(`"/Applications/Visual Studio Code.app/code" --wait -r`)
	if len(got) != 3 || got[0] != "/Applications/Visual Studio Code.app/code" || got[1] != "--wait" || got[2] != "-r" {
		t.Fatalf("parseEditorCommand = %#v", got)
	}
}

func TestSyncSessionsSpawnResultOpensSubagentViewOnClick(t *testing.T) {
	reg := toolssubagent.NewSubagentRegistry()
	runner := toolssubagent.NewSubagentRunner(toolssubagent.SubagentRunnerConfig{})
	runner.SetRegistry(reg)
	views := agent.NewSubagentViewRegistry()

	spawn := func(ctx context.Context, task string, _ []string, _ int) (string, error) {
		id := toolssubagent.SubagentViewRefFromContext(ctx)
		views.RegisterWithID(id, task, 1, func() []agentcore.Message {
			return []agentcore.Message{{Role: agentcore.RoleAssistant, Content: "child done"}}
		})
		views.MarkFinished(id, "completed")
		return "child done", nil
	}

	tool := toolssubagent.BuildSessionsSpawnTool(spawn, runner, nil, nil, reg, nil)
	out, err := tool.Func(context.Background(), json.RawMessage(`{"task":"check sync click","background":false}`))
	if err != nil {
		t.Fatalf("sync sessions_spawn failed: %v", err)
	}
	detailBytes, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	action, id := resolveSubagentClickTarget(string(detailBytes), views)
	if action != "open" || id != "sub-1" {
		t.Fatalf("sync click target = (%q, %q), want (open, sub-1); detail=%s", action, id, detailBytes)
	}

	// Multiple subagent_ids from sessions_spawn_batch open the dashboard chooser.
	views.RegisterWithID("sub-2", "second task", 1, nil)
	views.MarkFinished("sub-2", "completed")
	batchDetail := `{"results":[{"id":"a","subagent_id":"sub-1"},{"id":"b","subagent_id":"sub-2"}]}`
	if batchAction, _ := resolveSubagentClickTarget(batchDetail, views); batchAction != "dashboard" {
		t.Fatalf("batch click target = %q, want dashboard", batchAction)
	}
}


