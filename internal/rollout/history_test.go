package rollout

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestObservedHistoryPreservesVersionsOrderAndSessionResets(t *testing.T) {
	recorder := NewRecorder(RecorderConfig{Logger: testLogger(t)})
	messages := []agentcore.Message{{Role: agentcore.RoleUser, Content: "same"}, {Role: agentcore.RoleUser, Content: "same"},
		{ID: "output", Role: agentcore.RoleTool, ToolCallID: "call", Content: "original", Metadata: map[string]any{"version": "raw"}}}
	if err := recorder.RecordHistory("session", "first", messages); err != nil {
		t.Fatal(err)
	}
	messages[2].Content = "trimmed"
	messages[2].Metadata["version"] = "trimmed"
	if err := recorder.RecordHistory("session", "trim", messages); err != nil {
		t.Fatal(err)
	}
	messages = []agentcore.Message{messages[1], messages[2], messages[0]}
	if err := recorder.RecordHistory("session", "reorder", messages); err != nil {
		t.Fatal(err)
	}
	if err := recorder.RecordHistory("session", "unchanged", messages); err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	if len(snapshot.History) != 3 || snapshot.History[1].Prefix != 2 || snapshot.History[2].Prefix != 1 ||
		snapshot.History[0].Messages[2].Content != "original" || snapshot.History[0].Messages[2].Metadata["version"] != "raw" {
		t.Fatalf("lost position or prior version: %+v", snapshot.History)
	}
	observed, known, err := snapshot.ObservedHistory()
	if err != nil || !known || !reflect.DeepEqual(observed, messages) {
		t.Fatalf("reconstructed wrong history: %+v %v", observed, err)
	}
	observed[1].Metadata["version"] = "caller mutation"
	again, _, _ := snapshot.ObservedHistory()
	if again[1].Metadata["version"] != "trimmed" {
		t.Fatal("history accessor aliased recorded metadata")
	}
	if err := recorder.RecordHistory("other-session", "switch", messages); err != nil {
		t.Fatal(err)
	}
	if err := recorder.RecordHistory("other-session", "clear", nil); err != nil {
		t.Fatal(err)
	}
	snapshot = recorderSnapshot(t, recorder)
	if snapshot.History[3].Prefix != 0 || len(snapshot.History[4].Messages) != 0 {
		t.Fatal("session switch or history clearing reused old items")
	}
	observed, known, err = snapshot.ObservedHistory()
	if err != nil || !known || len(observed) != 0 {
		t.Fatalf("empty observed state treated as unknown: %v %v", known, err)
	}
	legacy := &Rollout{Turns: []Turn{{Interactions: []Interaction{{Response: ResponseSnapshot{Content: "not necessarily accepted"}}}}}}
	if _, known, err := legacy.ObservedHistory(); err != nil || known {
		t.Fatal("legacy inference output became accepted history")
	}
}

func TestObservedHistoryJournalRecoveryExportAndFullSnapshot(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recorder := NewRecorder(RecorderConfig{Store: store, Logger: testLogger(t)})
	if _, err := store.db.Exec(`CREATE TRIGGER reject_history BEFORE INSERT ON rollout_events WHEN json_extract(new.data_json,'$.kind')='history' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
		t.Fatal(err)
	}
	messages := []agentcore.Message{{Role: agentcore.RoleAssistant, Content: "accepted final answer", Metadata: map[string]any{"source": "original"}}}
	if err := recorder.RecordHistory("session", "message_added", messages); err == nil {
		t.Fatal("history failure was hidden")
	}
	messages[0].Content = "caller mutation"
	messages[0].Metadata["source"] = "changed"
	recorder.SetInner(&mockProvider{})
	if _, err := recorder.Complete(modelCtx(), &agentcore.ProviderRequest{}); err == nil {
		t.Fatal("inference ran past failed history persistence")
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_history`); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	observed, known, err := snapshot.ObservedHistory()
	if err != nil || !known || len(observed) != 1 || observed[0].Content != "accepted final answer" || observed[0].Metadata["source"] != "original" {
		t.Fatalf("pending history was changed or lost: %+v %v", observed, err)
	}
	bundle, err := NewBundle([]Rollout{*snapshot}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	imported, err := UnmarshalBundle(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), &imported.Rollouts[0]); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.Get(context.Background(), snapshot.ID)
	if err != nil || !reflect.DeepEqual(reloaded.History, snapshot.History) {
		t.Fatalf("snapshot/import lost revisions: %v", err)
	}
	graph := ReduceTrace([]*Rollout{reloaded})
	if len(graph.Histories) != 1 || !reflect.DeepEqual(graph.Histories[0].Revisions, snapshot.History) {
		t.Fatal("trace reduction dropped observed history")
	}
}

func TestInvalidObservedHistoryIsExplicit(t *testing.T) {
	for _, revision := range []HistoryRevision{{Revision: 2}, {Revision: 1, Prefix: 1}, {Revision: 1, Prefix: -1}} {
		if _, _, err := (&Rollout{History: []HistoryRevision{revision}}).ObservedHistory(); err == nil {
			t.Fatalf("invalid history accepted: %+v", revision)
		}

	}
	recorder := NewRecorder(RecorderConfig{Logger: testLogger(t)})
	if err := recorder.RecordHistory("session", "bad", []agentcore.Message{{Metadata: map[string]any{"invalid": make(chan int)}}}); err == nil || recorder.Err() == nil {
		t.Fatal("unserializable history silently lost")
	}
}

func TestHistoryColumnMigratesLegacySnapshotsWithoutInferringAcceptance(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`ALTER TABLE rollouts DROP COLUMN history_json`); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Save(context.Background(), &Rollout{ID: "legacy", StartedAt: time.Now(), Turns: []Turn{{Number: 1, Interactions: []Interaction{{Response: ResponseSnapshot{Content: "generated"}}}}}}); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Get(context.Background(), "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if _, known, err := legacy.ObservedHistory(); err != nil || known {
		t.Fatal("legacy snapshot acquired fabricated accepted history")
	}
}

func TestProviderRequestIsFrozenAtDispatchForCompleteAndStream(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "stream"}[streaming], func(t *testing.T) {
			mutate := func(req *agentcore.ProviderRequest) {
				req.Messages[0].Content = "changed after dispatch"
				req.Messages[0].Metadata["source"] = "changed"
				req.Tools[0].Parameters["type"] = "changed"
			}
			recorder := NewRecorder(RecorderConfig{Logger: testLogger(t)})
			recorder.SetInner(&mockProvider{
				complete: func(_ context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
					mutate(req)
					return &agentcore.ProviderResponse{Content: "generated"}, nil
				},
				stream: func(_ context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
					mutate(req)
					out := make(chan agentcore.StreamDelta, 2)
					out <- agentcore.StreamDelta{Content: "partial"}
					out <- agentcore.StreamDelta{Err: errors.New("stream failed")}
					close(out)
					return out, nil
				},
			})
			req := &agentcore.ProviderRequest{Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "final dispatch prompt", Metadata: map[string]any{"source": "accepted"}}},
				Tools: []agentcore.ToolDefinition{{Name: "tool", Parameters: map[string]any{"type": "object"}}}}
			if streaming {
				stream, err := recorder.Stream(modelCtx(), req)
				if err != nil {
					t.Fatal(err)
				}
				for range stream {
				}
			} else if _, err := recorder.Complete(modelCtx(), req); err != nil {
				t.Fatal(err)
			}
			snapshot := recorderSnapshot(t, recorder)
			interaction := snapshot.Turns[0].Interactions[0]
			if interaction.Request.Messages[0].Content != "final dispatch prompt" || interaction.Request.Messages[0].Metadata["source"] != "accepted" || interaction.Request.Tools[0].Parameters["type"] != "object" {
				t.Fatal("later mutation changed the dispatch snapshot")
			}
			if _, known, _ := snapshot.ObservedHistory(); known {
				t.Fatal("inference alone established accepted history")
			}
			interaction.Request.Tools[0].Parameters["type"] = "snapshot mutation"
			if recorderSnapshot(t, recorder).Turns[0].Interactions[0].Request.Tools[0].Parameters["type"] != "object" {
				t.Fatal("snapshot aliased recorder schemas")
			}
			if streaming && (interaction.Response.Content != "partial" || interaction.Error == "") {
				t.Fatal("failed generation was not preserved separately")
			}
		})
	}
}
