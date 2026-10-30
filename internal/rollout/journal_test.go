package rollout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
	"github.com/covoyage/covonaut/agentcore"
)

func durableRecorder(t *testing.T) (*Recorder, *Store) {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	recorder := NewRecorder(RecorderConfig{Store: store, Logger: testLogger(t), Provider: "mock", Model: "mock"})
	recorder.SetInner(&mockProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		return &agentcore.ProviderResponse{Content: "response", ToolCalls: []agentcore.ToolCall{{ID: "call", Name: "read", Arguments: `{}`}}}, nil
	}})
	return recorder, store
}

func TestJournalLongRunKeepsCompleteHistoryWithoutRetainingIt(t *testing.T) {
	recorder, store := durableRecorder(t)
	const turns = 256
	for turn := 1; turn <= turns; turn++ {
		recorder.BeginTurn()
		_, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{Model: "mock", Messages: []agentcore.Message{{Role: "user", Content: fmt.Sprint(turn)}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := recorder.RecordToolResult("call", fmt.Sprintf("result-%d", turn), nil, 3*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if err := recorder.RecordSubagentEvent(SubagentEdgeResult, "child", "session", fmt.Sprint(turn)); err != nil {
			t.Fatal(err)
		}
		if err := recorder.CompleteTurn(); err != nil {
			t.Fatal(err)
		}
		if len(recorder.rollout.Turns) != 0 || len(recorder.rollout.Edges) != 0 || len(recorder.pending) != 0 || recorder.activeTurn != nil {
			t.Fatal("completed history retained in live recorder")
		}
	}
	if err := recorder.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Get(context.Background(), recorder.ID())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Turns) != turns || len(snapshot.Edges) != turns {
		t.Fatalf("history lost: turns=%d edges=%d", len(snapshot.Turns), len(snapshot.Edges))
	}
	for i, turn := range snapshot.Turns {
		if turn.Number != i+1 || turn.ToolCalls[0].Result != fmt.Sprintf("result-%d", i+1) || turn.Interactions[0].ToolCalls[0].Result != turn.ToolCalls[0].Result {
			t.Fatalf("wrong reconstructed turn %d: %+v", i, turn)
		}
	}
	list, err := store.List(context.Background(), ListFilter{})
	if err != nil || len(list) != 1 || list[0].TurnCount != turns {
		t.Fatalf("journal summary incorrect: %+v, %v", list, err)
	}
	bundle := NewBundle([]Rollout{*snapshot})
	encoded, err := bundle.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	imported, err := UnmarshalBundle(encoded)
	if err != nil || len(imported.Rollouts[0].Turns) != turns {
		t.Fatalf("journal export/import lost history: %v", err)
	}
	if err := store.Save(context.Background(), &imported.Rollouts[0]); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Get(context.Background(), snapshot.ID)
	if err != nil || len(legacy.Turns) != turns {
		t.Fatalf("full-snapshot compatibility lost: %v", err)
	}
}

func TestJournalFailureRetainsEventAndStopsNewModelCalls(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	if err := recorder.Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_event BEFORE INSERT ON rollout_events BEGIN SELECT RAISE(ABORT,'disk unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{Model: "mock"}); err == nil {
		t.Fatal("persistence failure reported model-call success")
	}
	if len(recorder.pending) != 1 || recorder.pending[0].event.Interaction == nil {
		t.Fatal("failed interaction was released")
	}
	calls := 0
	recorder.SetInner(&mockProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		calls++
		return &agentcore.ProviderResponse{}, nil
	}})
	if _, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{}); err == nil || calls != 0 {
		t.Fatal("model executed after recording failure")
	}
	if _, err := recorder.Rollout(); err == nil {
		t.Fatal("incomplete snapshot presented as complete")
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_event`); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(recorder.pending) != 0 || recorder.Err() != nil {
		t.Fatal("recovered event was not released")
	}
	snapshot := recorderSnapshot(t, recorder)
	if len(snapshot.Turns) != 1 || len(snapshot.Turns[0].Interactions) != 1 {
		t.Fatal("recovered interaction duplicated or lost")
	}
}

func TestJournalAcknowledgementRetryIsIdempotent(t *testing.T) {
	recorder, store := durableRecorder(t)
	header, err := deepCopyRollout(recorder.rollout)
	if err != nil {
		t.Fatal(err)
	}
	pending := &pendingEvent{header: header, seq: 1, turns: 1, event: journalEvent{Kind: "begin", Turn: 1, StartedAt: time.Now()}}
	for range 2 {
		if err := store.appendEvent(context.Background(), pending); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM rollout_events`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("uncertain commit retry duplicated event: count=%d err=%v", count, err)
	}
	pending.event.Error = "different data"
	if err := store.appendEvent(context.Background(), pending); err == nil {
		t.Fatal("event sequence collision overwritten")
	}
}

func TestJournalPendingQueueBackpressuresWithoutEviction(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	if _, err := store.db.Exec(`CREATE TRIGGER reject_event BEFORE INSERT ON rollout_events BEGIN SELECT RAISE(ABORT,'disk unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	for range MaxPendingEvents {
		if err := recorder.RecordSubagentEvent(SubagentEdgeResult, "child", "session", "result"); err == nil {
			t.Fatal("failed disk write hidden")
		}
	}
	done := make(chan error, 1)
	go func() { done <- recorder.RecordSubagentEvent(SubagentEdgeClose, "child", "session", "closed") }()
	select {
	case <-done:
		t.Fatal("full pending queue did not backpressure")
	case <-time.After(20 * time.Millisecond):
	}
	recorder.mu.Lock()
	if len(recorder.pending) != MaxPendingEvents {
		t.Fatal("pending queue exceeded its bound")
	}
	recorder.mu.Unlock()
	if _, err := store.db.Exec(`DROP TRIGGER reject_event`); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("producer not released after recovery")
	}
	snapshot := recorderSnapshot(t, recorder)
	if len(snapshot.Edges) != MaxPendingEvents+1 {
		t.Fatal("pending edge evicted during recovery")
	}
}

func TestJournalLateAuxiliaryKeepsOriginalTurn(t *testing.T) {
	recorder, _ := durableRecorder(t)
	started, release := make(chan struct{}), make(chan struct{})
	provider := &mockProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		close(started)
		<-release
		return &agentcore.ProviderResponse{Content: "late aux"}, nil
	}}
	recorder.BeginTurn()
	done := make(chan error, 1)
	go func() {
		_, err := recorder.RecordComplete(WithInteractionKind(context.Background(), "title"), provider, &agentcore.ProviderRequest{})
		done <- err
	}()
	<-started
	recorder.CompleteTurn()
	recorder.BeginTurn()
	if _, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	if len(snapshot.Turns) != 2 || snapshot.Turns[0].Interactions[0].Kind != "title" || snapshot.Turns[1].Interactions[0].Kind != "main" {
		t.Fatalf("late aux migrated to another turn: %+v", snapshot.Turns)
	}
}

func TestJournalDetectsMissingEventsAndDeletesCascade(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	if _, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM rollout_events WHERE seq=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), recorder.ID()); err == nil || !strings.Contains(err.Error(), "missing event") {
		t.Fatalf("incomplete history silently loaded: %v", err)
	}
	if err := store.Delete(context.Background(), recorder.ID()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT count(*) FROM rollout_events`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("journal leaked after deletion: %d, %v", count, err)
	}
}

func TestJournalConcurrentStoreStartup(t *testing.T) {
	dir := t.TempDir()
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			store, err := NewStore(dir)
			if err != nil {
				t.Error(err)
				return
			}
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
}

func TestJournalStreamReportsPersistenceFailureBeforeSuccess(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	if _, err := store.db.Exec(`CREATE TRIGGER reject_event BEFORE INSERT ON rollout_events BEGIN SELECT RAISE(ABORT,'disk unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	recorder.SetInner(&mockProvider{stream: func(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
		stream := make(chan agentcore.StreamDelta, 2)
		stream <- agentcore.StreamDelta{Content: "first"}
		stream <- agentcore.StreamDelta{Content: "last", Done: true}
		close(stream)
		return stream, nil
	}})
	stream, err := recorder.Stream(modelCtx(), &agentcore.ProviderRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var last agentcore.StreamDelta
	for delta := range stream {
		last = delta
	}
	if !last.Done || last.Err == nil || !errors.Is(last.Err, recorder.Err()) {
		t.Fatalf("stream reported success despite failed persistence: %+v", last)
	}
	if len(recorder.pending) != 1 || recorder.pending[0].event.Interaction.Response.Content != "firstlast" {
		t.Fatal("terminal response was not retained")
	}
}

func TestJournalKeepsConcurrentInFlightResponsesAfterFailure(t *testing.T) {
	recorder, store := durableRecorder(t)
	recorder.BeginTurn()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	provider := &mockProvider{complete: func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
		started <- struct{}{}
		<-release
		return &agentcore.ProviderResponse{Content: "accepted response"}, nil
	}}
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := recorder.RecordComplete(modelCtx(), provider, &agentcore.ProviderRequest{})
			done <- err
		}()
	}
	<-started
	<-started
	if _, err := store.db.Exec(`CREATE TRIGGER reject_event BEFORE INSERT ON rollout_events BEGIN SELECT RAISE(ABORT,'disk unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	close(release)
	for range 2 {
		if err := <-done; err == nil {
			t.Fatal("persistence failure hidden")
		}
	}
	if len(recorder.pending) != 2 {
		t.Fatal("concurrent accepted response was discarded")
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_event`); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if snapshot := recorderSnapshot(t, recorder); len(snapshot.Turns[0].Interactions) != 2 {
		t.Fatal("concurrent responses lost after recovery")
	}
}

func TestJournalMigrationPreservesLegacyDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE rollouts(
		id TEXT PRIMARY KEY,session_id TEXT NOT NULL,provider TEXT DEFAULT '',model TEXT DEFAULT '',
		cwd TEXT DEFAULT '',started_at INTEGER NOT NULL,ended_at INTEGER DEFAULT 0,turn_count INTEGER DEFAULT 0,
		config_json TEXT DEFAULT '{}',metadata TEXT DEFAULT '{}',turns_json TEXT DEFAULT '[]',created_at INTEGER);
		INSERT INTO rollouts(id,session_id,started_at,turn_count,turns_json) VALUES('legacy','session',1,1,'[{"number":1,"interactions":[]}]')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	snapshot, err := store.Get(context.Background(), "legacy")
	if err != nil || len(snapshot.Turns) != 1 || snapshot.Turns[0].Number != 1 {
		t.Fatalf("migration lost legacy record: %+v err=%v", snapshot, err)
	}
}

func TestJournalDescendantsCanLoadWithoutHoldingWriterConnection(t *testing.T) {
	parent, store := durableRecorder(t)
	parent.BeginTurn()
	child := NewRecorder(RecorderConfig{Store: store, ParentID: parent.ID(), Logger: testLogger(t)})
	child.BeginTurn()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	descendants, err := store.Descendants(ctx, parent.ID())
	if err != nil || len(descendants) != 1 || len(descendants[0].Turns) != 1 || descendants[0].ParentID != parent.ID() {
		t.Fatalf("journal descendant load failed: %+v err=%v", descendants, err)
	}
}
