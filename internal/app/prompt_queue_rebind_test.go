package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/promptqueue"
)

type reboundQueuePersister struct {
	mu      sync.Mutex
	entries []promptqueue.Entry
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *reboundQueuePersister) SavePromptQueue(_ context.Context, _ string, entries []promptqueue.Entry) error {
	block := false
	p.once.Do(func() {
		if p.started != nil {
			close(p.started)
			block = true
		}
	})
	if block {
		<-p.release
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entries = append([]promptqueue.Entry(nil), entries...)
	return nil
}
func (p *reboundQueuePersister) LoadPromptQueue(context.Context, string) ([]promptqueue.Entry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]promptqueue.Entry(nil), p.entries...), nil
}

func TestPromptQueueRebindPreservesPromptsEnqueuedDuringReplacement(t *testing.T) {
	state := NewRuntimeState()
	old := &reboundQueuePersister{}
	state.BindPromptQueueSession(context.Background(), old, "session")
	state.EnqueuePrompt("before replacement")
	fresh := &reboundQueuePersister{started: make(chan struct{}), release: make(chan struct{})}
	rebound := make(chan error, 1)
	go func() { rebound <- state.RebindPromptQueueSession(context.Background(), fresh, "session") }()
	<-fresh.started
	enqueued := make(chan struct{})
	go func() { state.EnqueuePrompt("during replacement"); close(enqueued) }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for state.PromptQueue().Len() != 2 {
		select {
		case <-ticker.C:
		case <-deadline.C:
			close(fresh.release)
			t.Fatal("concurrent prompt never reached the live queue")
		}
	}
	close(fresh.release)
	if err := <-rebound; err != nil {
		t.Fatal(err)
	}
	<-enqueued
	entries, err := fresh.LoadPromptQueue(context.Background(), "session")
	if err != nil || len(entries) != 2 || entries[0].Text != "before replacement" || entries[1].Text != "during replacement" {
		t.Fatalf("rebind dropped/reordered queue: %+v %v", entries, err)
	}
	if state.PromptQueue().Len() != 2 {
		t.Fatal("rebind reloaded stale entries")
	}
}
