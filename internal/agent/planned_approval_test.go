package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlannedMutationApprovalPrecedesEffectsAndRevalidatesExactPlan(t *testing.T) {
	tools := []struct {
		name string
		args any
		next string
	}{
		{"write_file", map[string]string{"path": "file", "content": "new"}, "new"},
		{"edit", map[string]any{"path": "file", "edits": []map[string]string{{"oldText": "old", "newText": "new"}}}, "new"},
		{"edit_block", map[string]string{"path": "file", "old": "old", "new": "new"}, "new"},
		{"append_file", map[string]string{"file_path": "file", "content": "new"}, "oldnew"},
		{"apply_patch", map[string]string{"patch": "*** Begin Patch\n*** Update File: file\n@@\n-old\n+new\n*** End Patch"}, "new"},
		{"move", map[string]string{"source": "file", "dest": "moved"}, ""},
		{"delete", map[string]string{"path": "file"}, ""},
	}
	for _, tool := range tools {
		for _, decision := range []string{"allow", "deny", "cancel", "changed", "reobserved"} {
			t.Run(tool.name+"/"+decision, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "file")
				ca := versionedAgent(t, dir)
				if _, err := fileCall(ca, "write_file", map[string]string{"path": "file", "content": "old"}); err != nil {
					t.Fatal(err)
				}
				calls := 0
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ca.SetPlannedPermissionChecker(func(callCtx context.Context, name string, _ []byte, raw json.RawMessage) bool {
					calls++
					if name != tool.name {
						t.Fatalf("wrong deferred tool %s", name)
					}
					before, err := os.ReadFile(path)
					if err != nil || string(before) != "old" {
						t.Fatal("approval arrived after mutation")
					}
					var diffs []capturedFileDiff
					if err := json.Unmarshal(raw, &diffs); err != nil {
						t.Fatal(err)
					}
					if len(diffs) == 0 || diffs[0].Old == nil || *diffs[0].Old != "old" || diffs[0].New != tool.next {
						t.Fatalf("wrong plan: %+v", diffs)
					}
					if tool.name == "move" && (len(diffs) != 2 || diffs[1].Old != nil || diffs[1].New != "old") {
						t.Fatal("move target preview lost")
					}
					switch decision {
					case "deny":
						return false
					case "cancel":
						cancel()
					case "changed", "reobserved":
						if err := os.WriteFile(path, []byte("external"), 0600); err != nil {
							t.Fatal(err)
						}
						if decision == "reobserved" {
							if err := ca.readTracker.RecordRead(path); err != nil {
								t.Fatal(err)
							}
						}
					}
					return true
				})
				raw, err := json.Marshal(tool.args)
				if err != nil {
					t.Fatal(err)
				}
				_, err = ca.Core().InvokeTool(ctx, tool.name, raw)
				if calls != 1 {
					t.Fatalf("expected one approval, got %d: %v", calls, err)
				}
				if decision == "allow" {
					if err != nil {
						t.Fatal(err)
					}
					if tool.name == "move" || tool.name == "delete" {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Fatal("approved removal did not happen")
						}
					} else if data, err := os.ReadFile(path); err != nil || string(data) != tool.next {
						t.Fatal("approved effect differs from plan")
					}
				} else {
					if err == nil {
						t.Fatal("denied/cancelled/stale plan returned success")
					}
					expected := "old"
					if decision == "changed" || decision == "reobserved" {
						expected = "external"
					}
					if data, err := os.ReadFile(path); err != nil || string(data) != expected {
						t.Fatal("unapproved/stale write occurred")
					}
					if _, err := os.Stat(filepath.Join(dir, "moved")); !os.IsNotExist(err) {
						t.Fatal("unapproved destination appeared")
					}
					if decision == "deny" && !ca.readTracker.HasRead(path) {
						t.Fatal("known no-effect denial erased baseline")
					}
				}
			})
		}
	}
}

func TestPlannedAppendRejectionCreatesNeitherFileNorDirectory(t *testing.T) {
	dir := t.TempDir()
	ca := versionedAgent(t, dir)
	ca.SetPlannedPermissionChecker(func(context.Context, string, []byte, json.RawMessage) bool { return false })
	_, err := fileCall(ca, "append_file", map[string]string{"file_path": "missing/child", "content": "new"})
	if err == nil {
		t.Fatal("denial returned success")
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Fatal("planning created a directory")
	}
}

func TestDependentPatchApprovalAggregatesFinalImagesOnce(t *testing.T) {
	dir := t.TempDir()
	ca := versionedAgent(t, dir)
	calls := 0
	ca.SetPlannedPermissionChecker(func(_ context.Context, _ string, _ []byte, raw json.RawMessage) bool {
		calls++
		var diffs []capturedFileDiff
		if err := json.Unmarshal(raw, &diffs); err != nil {
			t.Fatal(err)
		}
		if len(diffs) != 1 || diffs[0].Path != filepath.Join(dir, "b") || diffs[0].Old != nil || diffs[0].New != "two" {
			t.Fatalf("wrong final patch plan: %+v", diffs)
		}
		if _, err := os.Stat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
			t.Fatal("patch wrote before approval")
		}
		return true
	})
	_, err := fileCall(ca, "apply_patch", map[string]string{"patch": "*** Begin Patch\n*** Add File: a\n+one\n*** Update File: a\n@@\n-one\n+two\n*** Move File: a -> b\n*** End Patch"})
	if err != nil || calls != 1 {
		t.Fatalf("dependent patch approval: calls %d err %v", calls, err)
	}
}

func TestInvalidPlanFailsWithoutRequestingApproval(t *testing.T) {
	dir := t.TempDir()
	ca := versionedAgent(t, dir)
	if _, err := fileCall(ca, "write_file", map[string]string{"path": "file", "content": "old"}); err != nil {
		t.Fatal(err)
	}
	ca.SetPlannedPermissionChecker(func(context.Context, string, []byte, json.RawMessage) bool {
		t.Fatal("invalid plan requested approval")
		return true
	})
	_, err := fileCall(ca, "edit", map[string]any{"path": "file", "edits": []map[string]string{{"oldText": "not present", "newText": "new"}}})
	if err == nil || !strings.Contains(err.Error(), "could not find") {
		t.Fatalf("invalid planning error lost: %v", err)
	}
}
