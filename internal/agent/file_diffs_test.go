package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

type capturedFileDiff struct {
	Path string  `json:"path"`
	Old  *string `json:"oldText"`
	New  string  `json:"newText"`
}

func invokeDiffTool(t *testing.T, ca *CovoAgent, name string, args any) []capturedFileDiff {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := ca.Core().GetTool(name)
	if !ok {
		t.Fatalf("missing tool %s", name)
	}
	result, err := tool.Func(context.Background(), raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var diffs []capturedFileDiff
	if carrier, ok := result.(interface{ ToolDiffsJSON() json.RawMessage }); ok {
		if data := carrier.ToolDiffsJSON(); len(data) > 0 {
			if err := json.Unmarshal(data, &diffs); err != nil {
				t.Fatal(err)
			}
		}
	}
	return diffs
}

func TestFileMutationDiffsUseExactCommittedImages(t *testing.T) {
	dir := t.TempDir()
	ca := versionedAgent(t, dir)
	for _, call := range []struct {
		name string
		args any
		old  *string
		next string
	}{
		{name: "write_file", args: map[string]string{"path": "file.txt", "content": "one\r\n"}, next: "one\r\n"},
		{name: "edit", args: map[string]any{"path": "file.txt", "edits": []map[string]string{{"oldText": "one", "newText": "two"}}}, old: ptrText("one\r\n"), next: "two\r\n"},
		{name: "edit_block", args: map[string]string{"path": "file.txt", "old": "two", "new": "three"}, old: ptrText("two\r\n"), next: "three\r\n"},
		{name: "append_file", args: map[string]string{"file_path": "file.txt", "content": "tail"}, old: ptrText("three\r\n"), next: "three\r\ntail"},
	} {
		diffs := invokeDiffTool(t, ca, call.name, call.args)
		if len(diffs) != 1 || diffs[0].Path != filepath.Join(dir, "file.txt") || diffs[0].New != call.next ||
			(call.old == nil) != (diffs[0].Old == nil) || call.old != nil && *call.old != *diffs[0].Old {
			t.Fatalf("wrong committed %s diff: %+v", call.name, diffs)
		}
	}
	tool, _ := ca.Core().GetTool("edit")
	result, err := tool.Func(context.Background(), json.RawMessage(`{"path":"file.txt","edits":[{"oldText":"tail","newText":"tail"}]}`))
	if err == nil || result != nil {
		t.Fatal("no-progress edit fabricated a successful diff")
	}
	readFileVersion(t, ca, filepath.Join(dir, "file.txt"))
	diffs := invokeDiffTool(t, ca, "move", map[string]string{"source": "file.txt", "dest": "moved.txt"})
	if len(diffs) != 2 || diffs[0].Old == nil || diffs[0].New != "" || diffs[1].Old != nil || diffs[1].New != "three\r\ntail" {
		t.Fatalf("move did not represent source deletion and destination creation: %+v", diffs)
	}
}

func ptrText(value string) *string { return &value }
