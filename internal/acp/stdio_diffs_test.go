package acp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type interopDiff struct {
	Type    string  `json:"type"`
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText *string `json:"newText"`
}

func interopDiffs(t *testing.T, updates [][]byte) []interopDiff {
	t.Helper()
	var diffs []interopDiff
	for _, raw := range updates {
		var notification interopSessionUpdate
		decodeInterop(t, raw, &notification)
		if notification.Update.Kind != "tool_call_update" {
			continue
		}
		var content []interopDiff
		decodeInterop(t, notification.Update.Content, &content)
		for _, entry := range content {
			if entry.Type == "diff" {
				if notification.Update.Status != "completed" || !filepath.IsAbs(entry.Path) || entry.NewText == nil {
					t.Fatalf("nonstandard/unconfirmed diff: %s", raw)
				}
				diffs = append(diffs, entry)
			}
		}
	}
	return diffs
}

func TestStandardACPCommittedDiffsActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	original := "\xef\xbb\xbfBEFORE\r\n" + strings.Repeat("complete before/after text\r\n", 3000)
	edited := strings.Replace(original, "BEFORE", "AFTER", 1)
	blockEdited := strings.Replace(edited, "AFTER", "FINAL", 1)
	appended := blockEdited + "tail"
	patched := strings.Replace(appended, "tail", "patched", 1)
	steps := []struct {
		name string
		args any
	}{
		{"write_file", map[string]string{"path": "file.txt", "content": ""}},
		{"write_file", map[string]string{"path": "file.txt", "content": original}},
		{"edit", map[string]any{"path": "file.txt", "edits": []map[string]string{{"oldText": "BEFORE", "newText": "AFTER"}}}},
		{"edit_block", map[string]string{"path": "file.txt", "old": "AFTER", "new": "FINAL"}},
		{"append_file", map[string]string{"file_path": "file.txt", "content": "tail"}},
		{"apply_patch", map[string]string{"patch": "*** Begin Patch\n*** Update File: file.txt\n@@\n-tail\n+patched\n*** End Patch"}},
		{"move", map[string]string{"source": "file.txt", "dest": "moved.txt"}},
		{"delete", map[string]string{"path": "moved.txt"}},
		{"write_file", map[string]string{"path": "empty.txt", "content": ""}},
		{"delete", map[string]string{"path": "empty.txt"}},
	}
	var requests atomic.Int64
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read model request: %v", err)
			http.Error(w, "read request", 400)
			return
		}
		var request struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("model request: %v", err)
			http.Error(w, "decode request", 400)
			return
		}
		snapshot, encodeErr := json.Marshal(strings.Repeat("complete before/after text\r\n", 100))
		if encodeErr != nil {
			t.Errorf("encode snapshot assertion: %v", encodeErr)
			http.Error(w, "snapshot assertion", 500)
			return
		}
		for _, message := range request.Messages {
			if message.Role == "tool" && strings.Contains(string(message.Content), string(snapshot[1:len(snapshot)-1])) {
				t.Error("presentation snapshot entered tool model context")
			}
			if message.Role == "tool" && (strings.Contains(string(message.Content), `\"oldText\"`) || strings.Contains(string(message.Content), `\"newText\"`)) {
				t.Error("diff metadata entered ordinary tool text")
			}
		}
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"Fixture title"},"finish_reason":"stop"}]}`)
			return
		}
		step := int(requests.Add(1)) - 1
		delta := map[string]any{"content": "done"}
		finish := "stop"
		if step < len(steps) {
			args, err := json.Marshal(steps[step].args)
			if err != nil {
				t.Errorf("tool args: %v", err)
				http.Error(w, "tool args", 500)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for offset := 0; offset < len(args); {
				end := min(offset+4096, len(args))
				function := map[string]string{"arguments": string(args[offset:end])}
				call := map[string]any{"index": 0, "function": function}
				if offset == 0 {
					call["id"] = fmt.Sprintf("diff-%d", step)
					call["type"] = "function"
					function["name"] = steps[step].name
				}
				var reason any
				if end == len(args) {
					reason = "tool_calls"
				}
				chunk, err := json.Marshal(map[string]any{"id": fmt.Sprintf("completion-%d", step), "choices": []any{
					map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{call}}, "finish_reason": reason}}})
				if err != nil {
					t.Errorf("streamed tool response: %v", err)
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", chunk)
				offset = end
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		chunk, err := json.Marshal(map[string]any{"id": fmt.Sprintf("completion-%d", step), "choices": []any{
			map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		if err != nil {
			t.Errorf("model response: %v", err)
			http.Error(w, "response", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	defer fixture.Close()
	home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	client := startInteropClient(t, binary, home, state, cwd, fixture.URL)
	var created struct {
		SessionID string `json:"sessionId"`
	}
	decodeInterop(t, client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}), &created)
	text := func(value string) *string { return &value }
	path := filepath.Join(cwd, "file.txt")
	moved := filepath.Join(cwd, "moved.txt")
	empty := filepath.Join(cwd, "empty.txt")
	want := []interopDiff{
		{Type: "diff", Path: path, NewText: text("")},
		{Type: "diff", Path: path, OldText: text(""), NewText: text(original)},
		{Type: "diff", Path: path, OldText: text(original), NewText: text(edited)},
		{Type: "diff", Path: path, OldText: text(edited), NewText: text(blockEdited)},
		{Type: "diff", Path: path, OldText: text(blockEdited), NewText: text(appended)},
		{Type: "diff", Path: path, OldText: text(appended), NewText: text(patched)},
		{Type: "diff", Path: path, OldText: text(patched), NewText: text("")},
		{Type: "diff", Path: moved, NewText: text(patched)},
		{Type: "diff", Path: moved, OldText: text(patched), NewText: text("")},
		{Type: "diff", Path: empty, NewText: text("")},
		{Type: "diff", Path: empty, OldText: text(""), NewText: text("")},
	}
	offset := 0
	approvals := 0
	client.onPermission = func(raw json.RawMessage) json.RawMessage {
		var request struct {
			ToolCall struct {
				ID      string        `json:"toolCallId"`
				Content []interopDiff `json:"content"`
				Status  string        `json:"status"`
			} `json:"toolCall"`
		}
		decodeInterop(t, raw, &request)
		count := 1
		if approvals == 6 {
			count = 2
		}
		if approvals >= len(steps) || request.ToolCall.ID != fmt.Sprintf("diff-%d", approvals) || request.ToolCall.Status != "pending" ||
			!reflect.DeepEqual(request.ToolCall.Content, want[offset:offset+count]) {
			t.Error("proposed permission content differs from complete final plan")
			return json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"reject_once"}}`)
		}
		for _, diff := range request.ToolCall.Content {
			before, err := os.ReadFile(diff.Path)
			if diff.OldText == nil {
				if !os.IsNotExist(err) {
					t.Error("planned creation already exists before approval")
				}
			} else if err != nil || string(before) != *diff.OldText {
				t.Error("diff arrived after a file was modified")
			}
		}
		offset += count
		approvals++
		return json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"allow_once"}}`)
	}
	client.call("session/prompt", map[string]any{"sessionId": created.SessionID, "prompt": []any{map[string]string{"type": "text", "text": "Execute the fixture file changes."}}})
	live := interopDiffs(t, client.updates)
	if approvals != len(steps) || offset != len(want) {
		t.Errorf("expected one planned approval per mutation: %d", approvals)
	}
	if !reflect.DeepEqual(live, want) {
		for _, diff := range live {
			prefix := *diff.NewText
			if len(prefix) > 100 {
				prefix = prefix[:100]
			}
			t.Logf("diff %s len %d prefix %q", diff.Path, len(*diff.NewText), prefix)
		}
		for _, raw := range client.updates {
			var notification interopSessionUpdate
			decodeInterop(t, raw, &notification)
			if notification.Update.Kind == "tool_call_update" && notification.Update.ToolCallID == "diff-1" {
				prefix := string(notification.Update.Content)
				if len(prefix) > 500 {
					prefix = prefix[:500]
				}
				t.Logf("large write status %s content %s", notification.Update.Status, prefix)
			} else if notification.Update.Kind == "tool_call_update" && notification.Update.Status != "completed" {
				t.Logf("uncompleted tool: %s", raw)
			}
		}
		client.stop()
		t.Fatalf("complete committed diffs differ: got %d want %d requests %d\n%s", len(live), len(want), requests.Load(), client.stderr.String())
	}
	before := requests.Load()
	client.stop()
	if err := os.WriteFile(path, []byte("external replacement must not affect replay"), 0600); err != nil {
		t.Fatal(err)
	}
	client = startInteropClient(t, binary, home, state, cwd, fixture.URL)
	client.call("session/load", map[string]any{"sessionId": created.SessionID, "cwd": cwd, "mcpServers": []any{}})
	if !reflect.DeepEqual(interopDiffs(t, client.updates), live) || requests.Load() != before {
		t.Fatal("restart reread/reexecuted or lost committed diffs")
	}
	client.updates = nil
	var forked struct {
		SessionID string `json:"sessionId"`
	}
	decodeInterop(t, client.call("session/fork", map[string]any{"sessionId": created.SessionID, "cwd": cwd}), &forked)
	client.updates = nil
	client.call("session/load", map[string]any{"sessionId": forked.SessionID, "cwd": cwd, "mcpServers": []any{}})
	if !reflect.DeepEqual(interopDiffs(t, client.updates), live) || requests.Load() != before {
		t.Fatal("fork lost/recomputed committed diffs")
	}
	client.stop()
}
