package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/tui/chat"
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

