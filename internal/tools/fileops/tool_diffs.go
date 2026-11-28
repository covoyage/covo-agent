package fileops

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"unicode/utf8"
)

type fileDiff struct {
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText string  `json:"newText"`
}

type committedSnapshot struct {
	diff   fileDiff
	exists bool
}

type DiffCollector struct {
	snapshots []committedSnapshot
	omitted   map[string]bool
}
type diffCollectorKey struct{}

func WithDiffCollector(ctx context.Context) (context.Context, *DiffCollector) {
	if existing, ok := ctx.Value(diffCollectorKey{}).(*DiffCollector); ok {
		return ctx, existing
	}
	collector := &DiffCollector{}
	return context.WithValue(ctx, diffCollectorKey{}, collector), collector
}

func diffCollector(ctx context.Context) *DiffCollector {
	collector, _ := ctx.Value(diffCollectorKey{}).(*DiffCollector)
	return collector
}

func recordFileDiff(ctx context.Context, path string, old []byte, existed bool, next []byte, exists bool) {
	collector := diffCollector(ctx)
	if collector == nil || existed == exists && bytes.Equal(old, next) {
		return
	}
	if !utf8.Valid(old) || !utf8.Valid(next) || bytes.IndexByte(old, 0) >= 0 || bytes.IndexByte(next, 0) >= 0 {
		slog.Warn("omit committed ACP text diff for binary content", "path", path)
		omitFileDiffs(ctx, []string{path})
		return
	}
	for i := range collector.snapshots {
		if collector.snapshots[i].diff.Path == path {
			collector.snapshots[i].diff.NewText = string(next)
			collector.snapshots[i].exists = exists
			return
		}
	}
	var before *string
	if existed {
		text := string(old)
		before = &text
	}
	collector.snapshots = append(collector.snapshots, committedSnapshot{
		diff: fileDiff{Path: path, OldText: before, NewText: string(next)}, exists: exists,
	})
}

func omitFileDiffs(ctx context.Context, paths []string) {
	if collector := diffCollector(ctx); collector != nil {
		if collector.omitted == nil {
			collector.omitted = make(map[string]bool)
		}
		for _, path := range paths {
			collector.omitted[path] = true
		}
	}
}

type diffOutput struct {
	value any
	diffs []fileDiff
}

func (output diffOutput) ToolResultValue() any         { return output.value }
func (output diffOutput) MarshalJSON() ([]byte, error) { return json.Marshal(output.value) }
func (output diffOutput) ToolDiffsJSON() json.RawMessage {
	data, err := json.Marshal(output.diffs)
	if err != nil {
		// Fields are validated strings; this reports an invariant violation.
		slog.Error("encode committed file diffs", "error", err)
		return json.RawMessage(`invalid`)
	}
	return data
}

func (collector *DiffCollector) Wrap(value any) any {
	diffs := collector.diffs()
	if len(diffs) == 0 {
		return value
	}
	return diffOutput{value: value, diffs: diffs}
}

func (collector *DiffCollector) diffs() []fileDiff {
	var diffs []fileDiff
	for _, snapshot := range collector.snapshots {
		diff := snapshot.diff
		if collector.omitted[diff.Path] {
			continue
		}
		if diff.OldText == nil && !snapshot.exists || diff.OldText != nil && snapshot.exists && *diff.OldText == diff.NewText {
			continue
		}
		diffs = append(diffs, diff)
	}
	return diffs
}

func isSnapshotMutation(name string) bool {
	return name == "write" || name == "write_file" || name == "move" || name == "delete" || name == "delete_file"
}
