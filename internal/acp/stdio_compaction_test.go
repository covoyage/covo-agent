package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type interopCompaction struct {
	Kind    string          `json:"sessionUpdate"`
	ID      string          `json:"compactionId"`
	Status  string          `json:"status"`
	Summary json.RawMessage `json:"summary"`
	Error   string          `json:"error"`
}

func interopCompactions(t *testing.T, updates [][]byte) []interopCompaction {
	t.Helper()
	var result []interopCompaction
	for _, raw := range updates {
		var notification struct {
			Update interopCompaction `json:"update"`
		}
		decodeInterop(t, raw, &notification)
		if notification.Update.Kind == "compaction_update" {
			result = append(result, notification.Update)
		}
	}
	return result
}

func TestStandardACPCompactionActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("COVO_TEST_ACP_BINARY must be absolute")
	}
	var primaryRequests atomic.Int64
	var compactionMode atomic.Int32
	var focusObserved atomic.Bool
	cancelStarted, release := make(chan struct{}), make(chan struct{})
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read model request: %v", err)
			http.Error(w, "read request", http.StatusBadRequest)
			return
		}
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "decode request", http.StatusBadRequest)
			return
		}
		if request.Stream {
			step := primaryRequests.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"id\":\"task-%d\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Fixture task answer %d\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", step, step)
			return
		}
		if bytes.Contains(body, []byte("Summarize this conversation transcript into the required JSON object:")) {
			if bytes.Contains(body, []byte("Focus on preserving information related to: preserve the fixture task")) {
				focusObserved.Store(true)
			}
			switch compactionMode.Load() {
			case 1:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"message":"fixture compaction rejected","type":"invalid_request_error"}}`)
				return
			case 2:
				close(cancelStarted)
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"compact","choices":[{"index":0,"message":{"role":"assistant","content":"{\"active_task\":\"preserved fixture task\"}"},"finish_reason":"stop"}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"auxiliary","choices":[{"index":0,"message":{"role":"assistant","content":"Fixture session title"},"finish_reason":"stop"}]}`)
	}))
	defer fixture.Close()
	defer close(release)
	home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	caps := map[string]any{"session": map[string]any{"compaction": map[string]any{}}}
	client := startInteropClientWithCapabilities(t, binary, home, state, cwd, fixture.URL, caps)
	var created struct {
		SessionID string `json:"sessionId"`
	}
	decodeInterop(t, client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}), &created)
	for i := 0; i < 6; i++ {
		client.call("session/prompt", map[string]any{"sessionId": created.SessionID, "prompt": []any{
			map[string]string{"type": "text", "text": fmt.Sprintf("Record fixture history %d. %s", i, strings.Repeat("conversation history detail ", 650))},
		}})
	}
	before, _ := interopContextUsage(t, client.updates)
	catalogFound := false
	for _, raw := range client.updates {
		var notification struct {
			Update struct {
				Kind     string `json:"sessionUpdate"`
				Commands []struct {
					Name  string `json:"name"`
					Input struct {
						Hint string `json:"hint"`
					} `json:"input"`
				} `json:"availableCommands"`
			} `json:"update"`
		}
		decodeInterop(t, raw, &notification)
		if notification.Update.Kind == "available_commands_update" {
			catalogFound = len(notification.Update.Commands) == 1 && notification.Update.Commands[0].Name == "compact" &&
				notification.Update.Commands[0].Input.Hint != ""
		}
	}
	if !catalogFound || primaryRequests.Load() != 6 {
		t.Fatalf("command catalog or ordinary history setup failed: catalog=%v primary=%d", catalogFound, primaryRequests.Load())
	}
	compactParams := map[string]any{"sessionId": created.SessionID, "prompt": []any{map[string]string{"type": "text", "text": "/compact preserve the fixture task"}}}
	assertSettled := func(status string) interopCompaction {
		t.Helper()
		updates := interopCompactions(t, client.updates)
		if len(updates) != 2 || updates[0].Status != "in_progress" || updates[1].Status != status ||
			updates[0].ID == "" || updates[0].ID != updates[1].ID {
			t.Fatalf("compaction failed to settle exactly once: %+v", updates)
		}
		for _, raw := range client.updates {
			if bytes.Contains(raw, []byte(`"sessionUpdate":"user_message_chunk"`)) || bytes.Contains(raw, []byte(`"sessionUpdate":"agent_message_chunk"`)) {
				t.Fatal("control command echoed or executed an ordinary task")
			}
		}
		return updates[1]
	}
	compactionMode.Store(1)
	client.updates = nil
	failed := client.receive(client.request("session/prompt", compactParams))
	if len(failed.Error) == 0 {
		t.Fatal("summary generation failure returned success")
	}
	failedUpdate := assertSettled("failed")
	if failedUpdate.Error == "" || string(failedUpdate.Summary) != "null" {
		t.Fatal("failed compaction lost its error or null summary")
	}
	compactionMode.Store(2)
	client.updates = nil
	pending := client.request("session/prompt", compactParams)
	select {
	case <-cancelStarted:
	case <-time.After(15 * time.Second):
		t.Fatalf("compaction did not reach provider\n%s", client.stderr.String())
	}
	client.send(interopFrame{Method: "session/cancel", Params: json.RawMessage(fmt.Sprintf(`{"sessionId":%q}`, created.SessionID))})
	cancelled := client.receive(pending)
	if len(cancelled.Error) != 0 || !bytes.Contains(cancelled.Result, []byte(`"stopReason":"cancelled"`)) {
		t.Fatalf("compaction cancellation returned wrong prompt result: %+v", cancelled)
	}
	cancelledUpdate := assertSettled("cancelled")
	if cancelledUpdate.Error != "" || string(cancelledUpdate.Summary) != "null" || cancelledUpdate.ID == failedUpdate.ID {
		t.Fatal("cancelled compaction fabricated a summary or reused an operation identity")
	}
	compactionMode.Store(0)
	client.updates = nil
	client.call("session/prompt", compactParams)
	completed := assertSettled("completed")
	after, _ := interopContextUsage(t, client.updates)
	if !focusObserved.Load() || !bytes.Contains(completed.Summary, []byte("preserved fixture task")) || after >= before ||
		primaryRequests.Load() != 6 || completed.ID == cancelledUpdate.ID {
		t.Fatalf("compaction did not actually preserve and reduce history without reexecution: before=%d after=%d primary=%d summary=%s",
			before, after, primaryRequests.Load(), completed.Summary)
	}
	client.stop()
	client = startInteropClientWithCapabilities(t, binary, home, state, cwd, fixture.URL, caps)
	client.call("session/load", map[string]any{"sessionId": created.SessionID, "cwd": cwd, "mcpServers": []any{}})
	assertReplay := func() {
		t.Helper()
		updates := interopCompactions(t, client.updates)
		if len(updates) != 1 || updates[0].ID != completed.ID || updates[0].Status != "completed" ||
			!bytes.Equal(updates[0].Summary, completed.Summary) || bytes.Contains(bytes.Join(client.updates, nil), []byte("Understood, I have the context")) {
			t.Fatalf("successful summary replay lost identity or exposed internal acknowledgement: %+v\n%s", updates, bytes.Join(client.updates, []byte("\n")))
		}
	}
	assertReplay()
	client.updates = nil
	var forked struct {
		SessionID string `json:"sessionId"`
	}
	decodeInterop(t, client.call("session/fork", map[string]any{"sessionId": created.SessionID, "cwd": cwd, "mcpServers": []any{}}), &forked)
	if forked.SessionID == "" || forked.SessionID == created.SessionID {
		t.Fatal("fork did not create a separate session")
	}
	client.call("session/load", map[string]any{"sessionId": forked.SessionID, "cwd": cwd, "mcpServers": []any{}})
	assertReplay()
	client.stop()
}
