package acp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStandardACPPermissionPreviewRejectionActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	for _, decision := range []string{"deny", "dismiss", "cancel", "changed"} {
		t.Run(decision, func(t *testing.T) {
			var requests atomic.Int64
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Stream bool `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode model request: %v", err)
					http.Error(w, "request", 400)
					return
				}
				if !request.Stream {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"Fixture title"},"finish_reason":"stop"}]}`)
					return
				}
				step := requests.Add(1)
				delta := map[string]any{"content": "done"}
				finish := "stop"
				if step <= 2 {
					name, args, id := "read", `{"path":"file"}`, "preview-read"
					if step == 2 {
						name, args, id = "write_file", `{"path":"file","content":"new"}`, "preview-write"
					}
					delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]string{"name": name, "arguments": args}}}}
					finish = "tool_calls"
				}
				chunk, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
				if err != nil {
					t.Errorf("encode response: %v", err)
					http.Error(w, "response", 500)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			}))
			defer fixture.Close()
			home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
			path := filepath.Join(cwd, "file")
			if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			client := startInteropClient(t, binary, home, state, cwd, fixture.URL)
			var created struct {
				SessionID string `json:"sessionId"`
			}
			decodeInterop(t, client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}), &created)
			previews := 0
			client.onPermission = func(raw json.RawMessage) json.RawMessage {
				var request struct {
					ToolCall struct {
						ID      string        `json:"toolCallId"`
						Content []interopDiff `json:"content"`
					} `json:"toolCall"`
				}
				decodeInterop(t, raw, &request)
				if request.ToolCall.ID == "preview-read" {
					if len(request.ToolCall.Content) != 0 {
						t.Error("read permission invented a mutation diff")
					}
					return json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"allow_once"}}`)
				}
				previews++
				diffs := request.ToolCall.Content
				if request.ToolCall.ID != "preview-write" || len(diffs) != 1 || diffs[0].OldText == nil || *diffs[0].OldText != "old" ||
					diffs[0].NewText == nil || *diffs[0].NewText != "new" || diffs[0].Path != path {
					t.Error("incorrect proposed diff")
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
					t.Error("write occurred before approval")
				}
				switch decision {
				case "cancel":
					params, err := json.Marshal(map[string]string{"sessionId": created.SessionID})
					if err != nil {
						t.Fatal(err)
					}
					client.send(interopFrame{Method: "session/cancel", Params: params})
					return nil
				case "dismiss":
					return json.RawMessage(`{"outcome":{"outcome":"cancelled"}}`)
				case "changed":
					if err := os.WriteFile(path, []byte("external"), 0600); err != nil {
						t.Fatal(err)
					}
					return json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"allow_once"}}`)
				default:
					return json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"reject_once"}}`)
				}
			}
			result := client.call("session/prompt", map[string]any{"sessionId": created.SessionID, "prompt": []any{map[string]string{"type": "text", "text": "Perform fixture read and write."}}})
			client.stop()
			if previews != 1 || len(interopDiffs(t, client.updates)) != 0 {
				t.Fatal("rejected preview became a committed diff")
			}
			expected := "old"
			if decision == "changed" {
				expected = "external"
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != expected {
				t.Fatal("rejected or stale plan modified the file")
			}
			found := false
			for _, raw := range client.updates {
				var notification interopSessionUpdate
				decodeInterop(t, raw, &notification)
				if notification.Update.Kind == "tool_call_update" && notification.Update.ToolCallID == "preview-write" {
					if notification.Update.Status != "failed" {
						t.Fatal("denial/unknown/cancellation became completed")
					}
					found = true
				}
			}
			if !found {
				t.Fatal("tool failure was not surfaced")
			}
			if decision == "cancel" && !strings.Contains(string(result), `"stopReason":"cancelled"`) {
				t.Fatal("prompt cancellation was lost")
			}
			client = startInteropClient(t, binary, home, state, cwd, fixture.URL)
			client.call("session/load", map[string]any{"sessionId": created.SessionID, "cwd": cwd, "mcpServers": []any{}})
			if len(interopDiffs(t, client.updates)) != 0 {
				t.Error("replay persisted proposed-only snapshots")
			}
			client.stop()
		})
	}
}
