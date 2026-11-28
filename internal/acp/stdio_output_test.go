package acp

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

type interopSessionUpdate struct {
	Update struct {
		Kind       string          `json:"sessionUpdate"`
		MessageID  string          `json:"messageId"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"toolCallId"`
		ToolKind   string          `json:"kind"`
		Status     string          `json:"status"`
		Locations  []struct {
			Path string `json:"path"`
		} `json:"locations"`
		Used *int64                     `json:"used"`
		Size *int64                     `json:"size"`
		Cost json.RawMessage            `json:"cost"`
		Meta map[string]json.RawMessage `json:"_meta"`
	} `json:"update"`
}

func interopContentID(t *testing.T, updates [][]byte, kind, text string) string {
	t.Helper()
	id := ""
	for _, data := range updates {
		var notification interopSessionUpdate
		decodeInterop(t, data, &notification)
		update := notification.Update
		if update.Kind != kind {
			continue
		}
		var content struct {
			Text string `json:"text"`
		}
		decodeInterop(t, update.Content, &content)
		if content.Text == text {
			if update.MessageID == "" || (id != "" && id != update.MessageID) {
				t.Fatalf("missing/unstable messageId: %s", data)
			}
			id = update.MessageID
		}
	}
	if id == "" {
		t.Fatalf("no identified %s for %q", kind, text)
	}
	return id
}

func interopContextUsage(t *testing.T, updates [][]byte) (used, size int64) {
	t.Helper()
	found := false
	for _, data := range updates {
		var notification interopSessionUpdate
		decodeInterop(t, data, &notification)
		update := notification.Update
		if update.Kind != "usage_update" {
			continue
		}
		if update.Used == nil || update.Size == nil || *update.Used < 0 || *update.Size <= 0 || len(update.Cost) != 0 {
			t.Fatalf("invalid usage_update: %s", data)
		}
		var meta struct {
			Estimated bool `json:"estimated"`
		}
		decodeInterop(t, update.Meta["io.covoyage/contextUsage"], &meta)
		if !meta.Estimated {
			t.Fatal("estimated context usage claimed to be measured")
		}
		used, size, found = *update.Used, *update.Size, true
	}
	if !found {
		t.Fatal("no context usage_update")
	}
	return used, size
}

func assertInteropToolOutput(t *testing.T, updates [][]byte, cwd string) {
	t.Helper()
	found := map[string]bool{}
	for _, data := range updates {
		var notification interopSessionUpdate
		decodeInterop(t, data, &notification)
		update := notification.Update
		path, wanted := map[string]string{"call-2": "input.txt", "call-image": "image.png", "call-3": "output.txt", "call-4": "."}[update.ToolCallID]
		if !wanted || update.Kind != "tool_call_update" {
			continue
		}
		if update.Status != "completed" || update.ToolKind == "other" || len(update.Locations) != 1 ||
			update.Locations[0].Path != filepath.Join(cwd, path) {
			t.Fatalf("incorrect standard tool location/kind: %s", data)
		}
		var content []struct {
			Type    string `json:"type"`
			Content struct {
				Type string `json:"type"`
				Data string `json:"data"`
				MIME string `json:"mimeType"`
			} `json:"content"`
		}
		decodeInterop(t, update.Content, &content)
		if len(content) == 0 || content[0].Type != "content" {
			t.Fatalf("unstructured tool result: %s", data)
		}
		if update.ToolCallID == "call-image" {
			image := false
			for _, block := range content {
				image = image || (block.Type == "content" && block.Content.Type == "image" && block.Content.Data != "" && block.Content.MIME == "image/png")
			}
			if !image {
				t.Fatalf("native image tool result lost: %s", data)
			}
		}
		found[update.ToolCallID] = true
	}
	if len(found) != 4 {
		t.Fatalf("missing structured tool results: %+v", found)
	}
}
