package commands

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestCompletionCallbackRunsAndPersistsOnlyItsWakeScope(t *testing.T) {
	s, ca, provider := wakeSessionFixture(t)
	s.workingDir = t.TempDir()
	origin := armWakeScope(t, s)
	if _, err := ca.InboxStore().SendScoped(origin.SessionID, "old-child", "older generation", "stopped-scope"); err != nil {
		t.Fatal(err)
	}
	id, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "callback evidence", origin.WakeScope)
	if err != nil {
		t.Fatal(err)
	}
	origin.MessageID = id
	s.onSubagentComplete(withWakeOrigin(origin), "child", "task", "callback evidence", nil)
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for s.busy.Load() || provider.calls.Load() == 0 {
		select {
		case <-ticker.C:
		case <-deadline.C:
			s.interruptCurrentRun()
			t.Fatal("completion callback did not finish its automatic turn")
		}
	}
	messages, err := ca.InboxStore().Peek(origin.SessionID)
	if err != nil || len(messages) != 1 || messages[0].Message != "older generation" {
		t.Fatalf("callback consumed the wrong scope: %+v %v", messages, err)
	}
	snapshot, err := ca.SessionManager().LoadSession(context.Background(), origin.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, message := range snapshot.Messages {
		found = found || strings.Contains(message.Content, "callback evidence")
	}
	if !found {
		t.Fatal("callback acknowledged evidence without persisted history")
	}
}
