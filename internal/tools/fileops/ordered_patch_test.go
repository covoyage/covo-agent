package fileops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestOrderedPatchSimulatesDependentOperationsAndPreservesAllHunks(t *testing.T) {
	dir := t.TempDir()
	patch := "*** Begin Patch\n*** Add File: a.txt\n+one\n*** Update File: a.txt\n@@\n-one\n+two\n*** Move File: a.txt -> b.txt\n*** Update File: b.txt\n@@\n-two\n+final\n*** End Patch"
	ops, err := parseV4APatch(patch)
	if err != nil {
		t.Fatal(err)
	}
	result, err := applyVersionedPatch(context.Background(), ops, dir)
	if err != nil {
		t.Fatal(err)
	}
	report := result.(*patchReport)
	if report.Status != "ok" || len(report.Outcomes) != 4 {
		t.Fatalf("invalid successful report: %+v", report)
	}
	for _, outcome := range report.Outcomes {
		if outcome.Status != "completed" {
			t.Fatal("dependent operation was not committed")
		}
	}
	content, _ := os.ReadFile(filepath.Join(dir, "b.txt"))
	if string(content) != "final" {
		t.Fatalf("ordered simulation did not match commit: %q", content)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("move source still exists")
	}
}

func TestOrderedPatchPreflightFailureWritesNothing(t *testing.T) {
	dir := t.TempDir()
	ops, err := parseV4APatch("*** Begin Patch\n*** Add File: created.txt\n+valid\n*** Update File: missing.txt\n@@\n-not found\n+bad\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	result, err := applyVersionedPatch(context.Background(), ops, dir)
	if err == nil {
		t.Fatal("invalid batch was accepted")
	}
	report := result.(*patchReport)
	if report.Phase != "preflight" || report.Outcomes[0].Status != "skipped" || report.Outcomes[1].Status != "failed" {
		t.Fatalf("preflight report claims changes: %+v", report)
	}
	if _, err := os.Stat(filepath.Join(dir, "created.txt")); !os.IsNotExist(err) {
		t.Fatal("preflight failure left a changed file")
	}
}

func TestOrderedPatchStopsOnUncertainFailureAndRetainsCompletedEffects(t *testing.T) {
	dir := t.TempDir()
	ops, err := parseV4APatch("*** Begin Patch\n*** Add File: first\n+one\n*** Add File: second\n+two\n*** Add File: third\n+three\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := preparePatch(context.Background(), ops, dir)
	if err != nil {
		t.Fatal(err)
	}
	report := newPatchReport(ops)
	cause := errors.New("write completed partially")
	calls := 0
	err = executePatchPlan(context.Background(), report, plan, func(entry plannedPatchOp) error {
		calls++
		if calls == 2 {
			if err := os.WriteFile(entry.path, []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			return cause
		}
		return mutatePatchFile(entry)
	})
	if !errors.Is(err, cause) || calls != 2 || report.Status != "partial" {
		t.Fatal("commit error was hidden or successors ran")
	}
	var statuses []string
	for _, outcome := range report.Outcomes {
		statuses = append(statuses, outcome.Status)
	}
	if !reflect.DeepEqual(statuses, []string{"completed", "unknown", "skipped"}) {
		t.Fatalf("untruthful partial outcomes: %v", statuses)
	}
	first, _ := os.ReadFile(filepath.Join(dir, "first"))
	second, _ := os.ReadFile(filepath.Join(dir, "second"))
	if string(first) != "one" || string(second) != "partial" {
		t.Fatal("report did not preserve actual effects")
	}
	if _, err := os.Stat(filepath.Join(dir, "third")); !os.IsNotExist(err) {
		t.Fatal("skipped operation ran")
	}
	var carrier interface{ ToolFailureResult() any }
	if !errors.As(err, &carrier) {
		t.Fatal("structured report was not retained on error")
	}
	if _, err := json.Marshal(carrier.ToolFailureResult()); err != nil {
		t.Fatal(err)
	}
}

func TestOrderedPatchCancellationReportsCompletedAndSkippedWithoutRollback(t *testing.T) {
	dir := t.TempDir()
	ops, err := parseV4APatch("*** Begin Patch\n*** Add File: first\n+one\n*** Add File: second\n+two\n*** Add File: third\n+three\n*** End Patch")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := preparePatch(context.Background(), ops, dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	report := newPatchReport(ops)
	calls := 0
	err = executePatchPlan(ctx, report, plan, func(entry plannedPatchOp) error { calls++; err := mutatePatchFile(entry); cancel(); return err })
	if !errors.Is(err, context.Canceled) || calls != 1 || report.Outcomes[0].Status != "completed" || report.Outcomes[1].Status != "failed" || report.Outcomes[2].Status != "skipped" {
		t.Fatal("cancellation lost completed effects or ran later operations")
	}
}
