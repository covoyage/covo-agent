package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestStandardACPCorrectnessActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	var calls atomic.Int64
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture summary"},"finish_reason":"stop"}]}`)
			return
		}
		delta := map[string]any{"content": "handled fixture failure"}
		finish := "stop"
		switch calls.Add(1) {
		case 1:
			delta = map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "id": "failed-fixture-call", "type": "function",
				"function": map[string]string{"name": "read", "arguments": `{"path":"missing-fixture.txt"}`},
			}}}
			finish = "tool_calls"
		case 2:
		default:
			t.Error("history load reran the model")
			http.Error(w, "unexpected model call", http.StatusBadRequest)
			return
		}
		chunk, err := json.Marshal(map[string]any{
			"id": "fixture", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
		if err != nil {
			t.Errorf("encode model response: %v", err)
			http.Error(w, "encode failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(fixture.Close)
	home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	client := startInteropClient(t, binary, home, state, cwd, fixture.URL)
	var created struct {
		SessionID string `json:"sessionId"`
	}
	decodeInterop(t, client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}), &created)
	client.call("session/set_config_option", map[string]string{"sessionId": created.SessionID, "configId": "mode", "value": "code"})
	client.call("session/prompt", map[string]any{
		"sessionId": created.SessionID,
		"prompt":    []any{map[string]string{"type": "text", "text": "read the missing fixture file"}},
	})
	assertFailedTool := func(updates [][]byte) {
		t.Helper()
		var found bool
		for _, raw := range updates {
			var notification struct {
				Update struct {
					SessionUpdate string `json:"sessionUpdate"`
					ToolCallID    string `json:"toolCallId"`
					Status        string `json:"status"`
				} `json:"update"`
			}
			decodeInterop(t, raw, &notification)
			if notification.Update.SessionUpdate == "tool_call_update" && notification.Update.ToolCallID == "failed-fixture-call" {
				found = true
				if notification.Update.Status != "failed" {
					t.Fatalf("failed tool became %q: %s", notification.Update.Status, raw)
				}
			}
		}
		if !found {
			t.Fatal("missing failed tool outcome")
		}
	}
	assertFailedTool(client.updates)
	client.stop()
	client = startInteropClient(t, binary, home, state, cwd, fixture.URL)
	client.call("session/load", map[string]any{"sessionId": created.SessionID, "cwd": cwd, "mcpServers": []any{}})
	assertFailedTool(client.updates)
	if calls.Load() != 2 {
		t.Fatal("restoration executed tools/model again")
	}
	indexPath := filepath.Join(state, "acp_sessions.json")
	index, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.WriteFile(indexPath, index, 0600); err != nil {
			t.Errorf("restore fixture session index: %v", err)
		}
	})
	if err := os.WriteFile(indexPath, []byte(`{"broken":`), 0600); err != nil {
		t.Fatal(err)
	}
	list := client.receive(client.request("session/list", map[string]any{}))
	if len(list.Error) == 0 || len(list.Result) != 0 {
		t.Fatalf("corrupt index became success: %+v", list)
	}
	if err := os.WriteFile(indexPath, index, 0600); err != nil {
		t.Fatal(err)
	}
	valid := client.call("session/list", map[string]any{})
	if !bytes.Contains(valid, []byte(created.SessionID)) {
		t.Fatal("valid index did not recover after the error")
	}
	client.stop()
}
