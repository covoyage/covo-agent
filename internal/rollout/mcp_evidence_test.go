package rollout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestEvidencePayloadExactBoundsAndBytes(t *testing.T) {
	for _, size := range []int{0, MaxEvidencePayloadBytes, MaxEvidencePayloadBytes + 1} {
		data := bytes.Repeat([]byte{0xff}, size)
		payload := CaptureEvidencePayload(data)
		hash := sha256.Sum256(data)
		if payload.Bytes != size || payload.SHA256 != hex.EncodeToString(hash[:]) || payload.Captured != (size <= MaxEvidencePayloadBytes) {
			t.Fatalf("wrong capture at %d: %+v", size, payload)
		}
		if size > MaxEvidencePayloadBytes {
			if len(payload.Data) != 0 || payload.OmittedReason == "" {
				t.Fatal("oversized data retained or missing omission marker")
			}
			continue
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var decoded EvidencePayload
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(decoded.Data, data) {
			t.Fatal("evidence bytes changed across JSON serialization")
		}
		if len(data) > 0 {
			data[0] = 0
			if payload.Data[0] != 0xff {
				t.Fatal("capture aliases source buffer")
			}
		}
	}
}

func evidenceContext(t *testing.T, recorder *Recorder, parent context.Context, call agentcore.ToolCall) context.Context {
	t.Helper()
	var captured context.Context
	_, err := ToolEvidenceMiddleware(recorder)(func(ctx context.Context, _ agentcore.ToolCall) (string, error) { captured = ctx; return "", nil })(parent, call)
	if err != nil {
		t.Fatal(err)
	}
	return captured
}

func TestMCPNativeIdentitySurvivesNestedCallsAndHistoryRemoval(t *testing.T) {
	recorder := NewRecorder(RecorderConfig{Logger: testLogger(t)})
	root := agentcore.ToolCall{ID: "model-call", Name: "run_code", Arguments: "  original code \n"}
	ctx := evidenceContext(t, recorder, context.Background(), root)
	ctx = evidenceContext(t, recorder, ctx, agentcore.ToolCall{Name: "mcp", Arguments: `{"action":"call","server":"s","tool":"read","arguments":{"value":"rewritten"}}`})
	ctx = agentcore.WithRunInfo(ctx, agentcore.RunInfo{RunID: "tool-span", ParentRunID: "parent-span", Component: "tool"})
	arguments := CaptureEvidencePayload([]byte(`{"value":"rewritten"}`))
	call, err := BeginMCPEvidence(ctx, MCPCallMetadata{Server: "s", Tool: "read", Connection: "connection", CatalogRevision: 2, Arguments: arguments})
	if err != nil {
		t.Fatal(err)
	}
	arguments.Data[0] = 'x'
	response := []byte(" {\"structuredContent\":{\"n\":9007199254740993},\"content\":[],\"_meta\":{\"proof\":\"native\"}} \n")
	if err := call.Finish(response, nil, nil); err != nil {
		t.Fatal(err)
	}
	response[0] = 'x'
	if err := recorder.RecordHistory("session", "compacted", nil); err != nil {
		t.Fatal(err)
	}
	snapshot := recorderSnapshot(t, recorder)
	if len(snapshot.MCPEvidence) != 2 {
		t.Fatal("missing admission/result pair")
	}
	admitted, finished := snapshot.MCPEvidence[0], snapshot.MCPEvidence[1]
	if admitted.ID == "" || admitted.ID != finished.ID || admitted.Caller.ID != "model-call" || admitted.Caller.Name != "run_code" ||
		string(admitted.Caller.Arguments.Data) != root.Arguments || admitted.Dispatch.Name != "mcp" || admitted.Dispatch.ID != "" ||
		string(admitted.Call.Arguments.Data) != `{"value":"rewritten"}` || admitted.ComponentRunID != "tool-span" {
		t.Fatal("lost native call identity or detached admitted arguments")
	}
	if finished.Response.Data[0] != ' ' || !strings.Contains(string(finished.Response.Data), "9007199254740993") {
		t.Fatal("native response was changed")
	}
	snapshot.MCPEvidence[1].Response.Data[0] = 'x'
	if recorderSnapshot(t, recorder).MCPEvidence[1].Response.Data[0] != ' ' {
		t.Fatal("snapshot aliases stored evidence")
	}
}

func TestEvidenceRecorderScopeDoesNotLeakAcrossAgentsOrDisabledChildren(t *testing.T) {
	parent := NewRecorder(RecorderConfig{Logger: testLogger(t)})
	child := NewRecorder(RecorderConfig{Logger: testLogger(t)})
	ctx := evidenceContext(t, parent, context.Background(), agentcore.ToolCall{ID: "parent", Name: "sessions_spawn"})
	disabled := evidenceContext(t, nil, ctx, agentcore.ToolCall{Name: "mcp"})
	if MCPEvidenceEnabled(disabled) {
		t.Fatal("disabled child inherited parent evidence recorder")
	}
	if call, err := BeginMCPEvidence(disabled, MCPCallMetadata{}); err != nil || call != nil {
		t.Fatal("disabled capture unexpectedly records")
	}
	ctx = evidenceContext(t, child, ctx, agentcore.ToolCall{ID: "child", Name: "mcp"})
	call, err := BeginMCPEvidence(ctx, MCPCallMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if err := call.Finish(nil, errors.New("timeout"), nil); err != nil {
		t.Fatal(err)
	}
	if len(recorderSnapshot(t, parent).MCPEvidence) != 0 || recorderSnapshot(t, child).MCPEvidence[0].Caller.ID != "child" {
		t.Fatal("child captured the parent's native call or wrote into parent trace")
	}
}

func TestMCPEvidencePersistenceFailuresAndRoundTrip(t *testing.T) {
	for _, phase := range []string{"admitted", "finished"} {
		t.Run(phase, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			recorder := NewRecorder(RecorderConfig{Store: store, Logger: testLogger(t)})
			ctx := evidenceContext(t, recorder, context.Background(), agentcore.ToolCall{ID: "call", Name: "mcp", Arguments: `{}`})
			if _, err := store.db.Exec(`CREATE TRIGGER reject_evidence BEFORE INSERT ON rollout_events WHEN json_extract(new.data_json,'$.mcp_evidence.phase')='` + phase + `' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
				t.Fatal(err)
			}
			call, err := BeginMCPEvidence(ctx, MCPCallMetadata{Server: "server", Tool: "write", Connection: "original"})
			if phase == "admitted" {
				if err == nil || call != nil || !strings.Contains(err.Error(), "not dispatched") {
					t.Fatal("admission failure was not explicit")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := call.Finish([]byte(`{"isError":true,"content":[{"type":"text","text":"evidence"}]}`), nil, nil); err == nil || !strings.Contains(err.Error(), "may have completed") {
					t.Fatal("post-dispatch failure looked safe to retry")
				}
			}
			if recorder.Err() == nil {
				t.Fatal("storage failure did not pause recording")
			}
			if _, err := store.db.Exec(`DROP TRIGGER reject_evidence`); err != nil {
				t.Fatal(err)
			}
			if err := recorder.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			snapshot := recorderSnapshot(t, recorder)
			expected := 1
			if phase == "finished" {
				expected = 2
			}
			if len(snapshot.MCPEvidence) != expected {
				t.Fatal("pending evidence lost during recovery")
			}
			encoded, err := NewBundle([]Rollout{*snapshot}).Marshal()
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := UnmarshalBundle(encoded)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(context.Background(), &bundle.Rollouts[0]); err != nil {
				t.Fatal(err)
			}
			reloaded, err := store.Get(context.Background(), snapshot.ID)
			if err != nil || !reflect.DeepEqual(reloaded.MCPEvidence, snapshot.MCPEvidence) {
				t.Fatalf("snapshot/import lost native evidence: %v", err)
			}
			graph := ReduceTrace([]*Rollout{reloaded})
			if len(graph.MCPEvidence) != 1 || !reflect.DeepEqual(graph.MCPEvidence[0].Events, snapshot.MCPEvidence) {
				t.Fatal("trace reduction dropped evidence")
			}
		})
	}
}

func TestMCPEvidenceColumnMigratesLegacySnapshots(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`ALTER TABLE rollouts DROP COLUMN mcp_evidence_json`); err != nil {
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
	if err := store.Save(context.Background(), &Rollout{ID: "legacy"}); err != nil {
		t.Fatal(err)
	}
	legacy, err := store.Get(context.Background(), "legacy")
	if err != nil || len(legacy.MCPEvidence) != 0 {
		t.Fatalf("migration inferred nonexistent native evidence: %v", err)
	}
}

func TestConcurrentMCPEvidencePairsRemainCorrelated(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recorder := NewRecorder(RecorderConfig{Store: store, Logger: testLogger(t)})
	var workers sync.WaitGroup
	for range 12 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			ctx := evidenceContext(t, recorder, context.Background(), agentcore.ToolCall{Name: "mcp"})
			call, err := BeginMCPEvidence(ctx, MCPCallMetadata{})
			if err != nil {
				t.Error(err)
				return
			}
			if err := call.Finish([]byte(`null`), nil, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	snapshot := recorderSnapshot(t, recorder)
	counts := map[string]int{}
	for _, event := range snapshot.MCPEvidence {
		counts[event.ID]++
	}
	if len(counts) != 12 {
		t.Fatal("evidence IDs collided")
	}
	for _, count := range counts {
		if count != 2 {
			t.Fatal("concurrent admission/result pairing was lost")
		}
	}
}
