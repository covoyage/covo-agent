package inbox

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestScopedInboxPeeksAndAcknowledgesOnlySelectedMessages(t *testing.T) {
	store, err := NewStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	oldID, err := store.SendScoped("session", "child-old", "old result", "old-scope")
	if err != nil {
		t.Fatal(err)
	}
	newID, err := store.SendScoped("session", "child-new", "new result", "new-scope")
	if err != nil {
		t.Fatal(err)
	}
	messages, err := store.PeekScope(context.Background(), "session", "new-scope")
	if err != nil || len(messages) != 1 || messages[0].ID != newID {
		t.Fatalf("scope isolation: %+v %v", messages, err)
	}
	if count, err := store.Count("session"); err != nil || count != 2 {
		t.Fatal("peek consumed messages", count, err)
	}
	if err := store.Acknowledge(context.Background(), "other-session", []int64{newID}); err != nil {
		t.Fatal(err)
	}
	if count, _ := store.Count("session"); count != 2 {
		t.Fatal("foreign acknowledgement changed messages")
	}
	if err := store.Acknowledge(context.Background(), "session", []int64{newID}); err != nil {
		t.Fatal(err)
	}
	pending, err := store.Peek("session")
	if err != nil || len(pending) != 1 || pending[0].ID != oldID {
		t.Fatalf("unselected message consumed: %+v %v", pending, err)
	}
}

func TestLateCompletionCanPersistAfterInboxClose(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal("close must remain idempotent", err)
	}
	if _, err := store.SendScoped("original", "child", "late result", "scope"); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	messages, err := reopened.PeekScope(context.Background(), "original", "scope")
	if err != nil || len(messages) != 1 || messages[0].Message != "late result" {
		t.Fatalf("late result lost: %+v %v", messages, err)
	}
}

func TestConcurrentCompletionDeliveryAndClose(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for i := 0; i < 20; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := store.SendScoped("session", "child", fmt.Sprint(i), "scope"); err != nil {
				t.Error(err)
			}
		}()
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	reopened, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if count, err := reopened.Count("session"); err != nil || count != 20 {
		t.Fatalf("concurrent delivery lost results: %d %v", count, err)
	}
}
