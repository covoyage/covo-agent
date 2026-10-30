package rollout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestJournalReadIsConsistentAcrossStoreConnections(t *testing.T) {
	dir := t.TempDir()
	writer, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	recorder := NewRecorder(RecorderConfig{Store: writer, Logger: testLogger(t)})
	recorder.BeginTurn()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		for i := range 100 {
			if err := recorder.RecordSubagentEvent(SubagentEdgeResult, "child", "session", fmt.Sprint(i)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer workers.Done()
		<-start
		for range 100 {
			snapshot, err := reader.Get(ctx, recorder.ID())
			if err != nil {
				t.Error(err)
				return
			}
			for i, edge := range snapshot.Edges {
				if edge.Message != fmt.Sprint(i) {
					t.Errorf("read a mixed journal snapshot at %d: %+v", i, edge)
					return
				}
			}
		}
	}()
	close(start)
	workers.Wait()
	snapshot, err := reader.Get(ctx, recorder.ID())
	if err != nil || len(snapshot.Edges) != 100 {
		t.Fatalf("complete journal not readable: %+v, %v", snapshot, err)
	}
}

func TestJournalDetectsMissingTrailingEvent(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	if err := recorder.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM rollout_events WHERE seq=(SELECT max(seq) FROM rollout_events)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), recorder.ID()); err == nil || !strings.Contains(err.Error(), "missing event") {
		t.Fatalf("truncated tail presented as complete history: %v", err)
	}
}

func TestJournalPersistsAndReplaysAfterReopening(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recorder := NewRecorder(RecorderConfig{Store: store, Logger: testLogger(t)})
	recorder.SetInner(&mockProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		return &agentcore.ProviderResponse{Content: "checked", ToolCalls: []agentcore.ToolCall{{ID: "read", Name: "read", Arguments: `{}`}}}, nil
	}})
	for range 3 {
		recorder.BeginTurn()
		if _, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{Messages: []agentcore.Message{{Role: "user", Content: "inspect"}}}); err != nil {
			t.Fatal(err)
		}
		if err := recorder.RecordToolResult("read", "file content", nil, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if err := recorder.CompleteTurn(); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	snapshot, err := reopened.Get(context.Background(), recorder.ID())
	if err != nil {
		t.Fatal(err)
	}
	engine := NewReplayEngine(ReplayConfig{Provider: recorder.inner, Strategy: StrategyMock, Logger: testLogger(t)})
	result, err := engine.Replay(context.Background(), snapshot)
	if err != nil || result.TurnsReplayed != 3 || len(result.Errors) != 0 {
		t.Fatalf("journal replay failed after reopening: %+v, %v", result, err)
	}
	for _, turn := range result.Rollout.Turns {
		if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Result != "file content" {
			t.Fatalf("journal replay lost tool evidence: %+v", turn)
		}
	}
}

func TestJournalStreamCombinesInterleavedToolFragments(t *testing.T) {
	recorder, _ := durableRecorder(t)
	recorder.BeginTurn()
	deltas := []agentcore.StreamDelta{
		{ToolCalls: []agentcore.ToolCallDelta{
			{Index: 1, ID: "second", Name: "grep", Arguments: `{"query":`},
			{Index: 0, ID: "first", Name: "read", Arguments: `{"path":`},
		}},
		{ToolCalls: []agentcore.ToolCallDelta{{Index: 0, Arguments: `"file"}`}}},
		{ToolCalls: []agentcore.ToolCallDelta{{Index: 1, Arguments: `"term"}`}}, Done: true},
	}
	recorder.SetInner(&mockProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		stream := make(chan agentcore.StreamDelta, len(deltas))
		for _, delta := range deltas {
			stream <- delta
		}
		close(stream)
		return stream, nil
	}})
	stream, err := recorder.Stream(modelCtx(), &agentcore.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for delta := range stream {
		if delta.Err != nil {
			t.Fatal(delta.Err)
		}
	}
	if err := recorder.RecordToolResult("first", "file contents", nil, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	calls := snapshot.Turns[0].ToolCalls
	if len(calls) != 2 || calls[0].ID != "first" || calls[0].Arguments != `{"path":"file"}` || calls[0].Result != "file contents" ||
		calls[1].ID != "second" || calls[1].Arguments != `{"query":"term"}` {
		t.Fatalf("streamed tool fragments corrupted replay evidence: %+v", calls)
	}
}

func TestJournalCancelledRunKeepsLifecycleFactsForRecovery(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	if _, err := store.db.Exec(`CREATE TRIGGER reject_event BEFORE INSERT ON rollout_events BEGIN SELECT RAISE(ABORT,'disk unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	hook := NewHook(recorder, store, testLogger(t))
	hook.AfterTurn(context.Background(), nil, agentcore.TurnInfo{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hook.AfterAgentRun(ctx, nil, "", context.Canceled)
	if recorder.Err() == nil || len(recorder.pending) != 3 {
		t.Fatalf("pending end/error/complete events not retained: count=%d err=%v", len(recorder.pending), recorder.Err())
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_event`); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	if snapshot.EndedAt.IsZero() || len(snapshot.Turns) != 1 || snapshot.Turns[0].EndedAt.IsZero() ||
		snapshot.Turns[0].Error != context.Canceled.Error() {
		t.Fatalf("recovered lifecycle facts missing: %+v", snapshot)
	}
}

func TestJournalCancelledStreamStillRecordsCause(t *testing.T) {
	recorder, _ := durableRecorder(t)
	ctx, cancel := context.WithCancel(modelCtx())
	recorder.SetInner(&mockProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		stream := make(chan agentcore.StreamDelta)
		cancel()
		close(stream)
		return stream, nil
	}})
	stream, err := recorder.Stream(ctx, &agentcore.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for range stream {
	}
	if err := recorder.Err(); err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	if !errors.Is(ctx.Err(), context.Canceled) || snapshot.Turns[0].Interactions[0].Error != context.Canceled.Error() {
		t.Fatal("cancellation lost from persisted stream history")
	}
}
