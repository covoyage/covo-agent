package agent

import (
	"context"
	"testing"
	"time"
)

type closeBlockingReviewer struct {
	started chan struct{}
	release chan struct{}
}

func (r *closeBlockingReviewer) Review(context.Context, string, string, []map[string]any) (string, error) {
	close(r.started)
	<-r.release
	return "", nil
}

func TestCovoAgentCloseWaitsForBackgroundReview(t *testing.T) {
	reviewer := &closeBlockingReviewer{started: make(chan struct{}), release: make(chan struct{})}
	background := NewBackgroundReviewer(reviewer, ReviewCombined)
	background.SpawnReview(context.Background(), nil)
	select {
	case <-reviewer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("background review did not start")
	}

	ca := &CovoAgent{
		baseCfg:            CovoAgentConfig{IsSubagent: true},
		backgroundReviewer: background,
	}
	closed := make(chan struct{})
	go func() {
		ca.Close()
		close(closed)
	}()

	select {
	case <-closed:
		t.Fatal("Close returned before background review finished")
	case <-time.After(50 * time.Millisecond):
	}
	close(reviewer.release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after background review finished")
	}
	ca.Close()
}

func TestCovoAgentCloseIdempotent(t *testing.T) {
	ca := &CovoAgent{baseCfg: CovoAgentConfig{IsSubagent: true}}
	ca.Close()
	ca.Close()
}
