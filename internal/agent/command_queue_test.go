package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCommandQueuePriorityOrder(t *testing.T) {
	q := NewCommandQueue()
	later := q.Enqueue("tui", ModePrompt, PriorityLater, "later")
	next := q.Enqueue("tui", ModePrompt, PriorityNext, "next")
	now := q.Enqueue("acp", ModeControlOnly, PriorityNow, "now")
	if q.Len() != 3 {
		t.Fatalf("len=%d", q.Len())
	}
	ctx := context.Background()
	first, err := q.dequeue(ctx)
	if err != nil || first != now {
		t.Fatalf("first=%v err=%v", first, err)
	}
	second, err := q.dequeue(ctx)
	if err != nil || second != next {
		t.Fatalf("second=%v err=%v", second, err)
	}
	third, err := q.dequeue(ctx)
	if err != nil || third != later {
		t.Fatalf("third=%v err=%v", third, err)
	}
}

func TestCommandQueueWaitAndFinish(t *testing.T) {
	q := NewCommandQueue()
	cmd := q.Enqueue("tui", ModePrompt, PriorityNext, "hi")
	go func() {
		got, err := q.dequeue(context.Background())
		if err != nil {
			t.Errorf("dequeue: %v", err)
			return
		}
		got.finish("ok", nil)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := cmd.Wait(ctx)
	if err != nil || out != "ok" {
		t.Fatalf("wait=%q %v", out, err)
	}
}

func TestCommandQueueCloseRejects(t *testing.T) {
	q := NewCommandQueue()
	q.Close()
	cmd := q.Enqueue("tui", ModePrompt, PriorityNext, "x")
	if _, err := cmd.Wait(context.Background()); err == nil {
		t.Fatal("closed queue should reject")
	}
}

func TestRunQueuedCancellationReachesActiveExecution(t *testing.T) {
	ca := &CovoAgent{commands: NewCommandQueue()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	done := make(chan error, 1)
	go func() {
		_, err := ca.runQueued(ctx, ModePrompt, "active", func(ctx context.Context, _ string) (string, error) {
			close(started)
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "", errors.New("test released uncancelled execution")
			}
		})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("execution did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || ca.lease.Busy() {
			t.Fatalf("cancelled execution retained its lease or lost cancellation: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller cancellation did not reach active execution")
	}
}

func TestQueuedCommandsRetainIndependentContexts(t *testing.T) {
	type contextKey struct{}
	ca := &CovoAgent{commands: NewCommandQueue()}
	firstCtx, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "first"))
	defer cancel()
	first := ca.commands.EnqueueContext(firstCtx, "acp", ModePrompt, PriorityNext, "first")
	secondCtx := context.WithValue(t.Context(), contextKey{}, "second")
	second := ca.commands.EnqueueContext(secondCtx, "acp", ModePrompt, PriorityNext, "second")
	cancelledCtx, cancelQueued := context.WithCancel(t.Context())
	cancelQueued()
	cancelled := ca.commands.EnqueueContext(cancelledCtx, "acp", ModePrompt, PriorityNext, "never execute")
	started, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ca.drainCommands(func(ctx context.Context, input string) (string, error) {
			if input == "first" {
				close(started)
				<-ctx.Done()
				return "", ctx.Err()
			}
			if input != "second" || ctx.Value(contextKey{}) != "second" {
				t.Error("queued command executed with another command's context")
			}
			return input, ctx.Err()
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first command did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("queue did not drain after cancellation")
	}
	if _, err := first.Wait(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("first command cancellation lost: %v", err)
	}
	if out, err := second.Wait(t.Context()); err != nil || out != "second" {
		t.Fatalf("independent second command was cancelled: %q, %v", out, err)
	}
	if _, err := cancelled.Wait(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled queued command executed: %v", err)
	}
}
