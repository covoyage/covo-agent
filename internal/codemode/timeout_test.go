package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestExecuteTimeoutReportsDeadlineAndActualDuration(t *testing.T) {
	started := time.Now()
	result, err := Execute(context.Background(), nil,
		`fmt.Println("waiting"); ToolCall("wait", map[string]any{})`,
		func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, time.Second, 1)
	if result == nil || !result.TimedOut || result.ExitCode == 0 || (err != nil && !errors.Is(err, context.DeadlineExceeded)) {
		t.Fatalf("timeout reported as ordinary success/failure: result=%+v err=%v", result, err)
	}
	duration, parseErr := time.ParseDuration(result.Duration)
	if parseErr != nil || duration <= 0 || duration > time.Since(started)+time.Second || time.Since(started) > 6*time.Second {
		t.Fatalf("duration/drain not bounded: duration=%q elapsed=%v err=%v", result.Duration, time.Since(started), parseErr)
	}
}
