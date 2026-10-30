package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestNestedToolCancellationDoesNotHoldOwnedPump(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() { close(release); <-finished }()
	done := make(chan error, 1)
	go func() {
		_, err := executeToolCall(ctx, func(context.Context, string, json.RawMessage) (any, error) {
			close(started)
			<-release
			close(finished)
			return "late", nil
		}, "waiting", nil)
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel cause lost: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("context-unaware tool retained the output pump")
	}
}

func TestNestedToolPanicIsAnExplicitProtocolError(t *testing.T) {
	_, err := executeToolCall(context.Background(), func(context.Context, string, json.RawMessage) (any, error) {
		panic("fixture")
	}, "panicking", nil)
	if err == nil {
		t.Fatal("nested tool panic became a success")
	}
}
