package fileops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDiffCollectorOmitsNetNoopsAndUncertainFinalImages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	for _, state := range []string{"removed", "binary", "unknown"} {
		ctx, collector := WithDiffCollector(context.Background())
		recordFileDiff(ctx, path, nil, false, []byte("created"), true)
		switch state {
		case "removed":
			recordFileDiff(ctx, path, []byte("created"), true, nil, false)
		case "binary":
			recordFileDiff(ctx, path, []byte("created"), true, []byte{0xff}, true)
		case "unknown":
			omitFileDiffs(ctx, []string{path})
		}
		if result := collector.Wrap("result"); result != "result" {
			t.Fatalf("%s final state invented a diff: %+v", state, result)
		}
	}
}

func TestFingerprintCaptureUsesTheSameCompleteByteStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	content := bytes.Repeat([]byte("\xef\xbb\xbfexact\r\n"), 10000)
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	var captured bytes.Buffer
	version, err := currentFileVersion(path, &captured)
	if err != nil {
		t.Fatal(err)
	}
	if version != BytesVersion(content) || !bytes.Equal(captured.Bytes(), content) {
		t.Fatal("preflight capture and fingerprint consumed different/truncated bytes")
	}
}

func TestUnknownRepeatedPatchEffectDoesNotReportIntermediateImageAsFinal(t *testing.T) {
	dir := t.TempDir()
	ops, err := parseV4APatch("*** Begin Patch\n*** Add File: file\n+one\n*** Update File: file\n@@\n-one\n+two\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	ctx, collector := WithDiffCollector(context.Background())
	plan, _, err := preparePatch(ctx, ops, dir)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = executePatchPlan(ctx, newPatchReport(ops), plan, func(entry plannedPatchOp) error {
		calls++
		if calls == 2 {
			return errors.New("unknown effect")
		}
		return mutatePatchFile(entry)
	})
	if err == nil || collector.Wrap("result") != "result" {
		t.Fatal("unknown final effect displayed an intermediate committed image")
	}
}

func TestPatchDiffsOnlyIncludeKnownCommittedEffects(t *testing.T) {
	dir := t.TempDir()
	ops, err := parseV4APatch("*** Begin Patch\n*** Add File: first\n+one\n*** Add File: second\n+two\n*** Add File: third\n+three\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	ctx, collector := WithDiffCollector(context.Background())
	plan, _, err := preparePatch(ctx, ops, dir)
	if err != nil {
		t.Fatal(err)
	}
	report := newPatchReport(ops)
	calls := 0
	err = executePatchPlan(ctx, report, plan, func(entry plannedPatchOp) error {
		calls++
		if calls == 2 {
			if err := os.WriteFile(entry.path, []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			return errors.New("uncertain write")
		}
		return mutatePatchFile(entry)
	})
	if err == nil {
		t.Fatal("expected partial failure")
	}
	wrapped := collector.Wrap(report).(interface{ ToolDiffsJSON() json.RawMessage })
	var diffs []fileDiff
	if err := json.Unmarshal(wrapped.ToolDiffsJSON(), &diffs); err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Path != filepath.Join(dir, "first") || diffs[0].OldText != nil || diffs[0].NewText != "one" {
		t.Fatalf("unknown/skipped effects became definitive diffs: %+v", diffs)
	}
}

func TestDependentPatchDiffsDescribeFinalStateOnly(t *testing.T) {
	dir := t.TempDir()
	ops, err := parseV4APatch("*** Begin Patch\n*** Add File: a\n+one\n*** Update File: a\n@@\n-one\n+two\n*** Move File: a -> b\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	ctx, collector := WithDiffCollector(context.Background())
	result, err := applyVersionedPatch(ctx, ops, dir)
	if err != nil {
		t.Fatal(err)
	}
	var diffs []fileDiff
	if err := json.Unmarshal(collector.Wrap(result).(interface{ ToolDiffsJSON() json.RawMessage }).ToolDiffsJSON(), &diffs); err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Path != filepath.Join(dir, "b") || diffs[0].OldText != nil || diffs[0].NewText != "two" {
		t.Fatalf("intermediate state was reported as final: %+v", diffs)
	}
}
