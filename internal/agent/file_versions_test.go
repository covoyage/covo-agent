package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agenttools "github.com/covoyage/covo-agent/internal/tools"
	sdktools "github.com/covoyage/covonaut/tools"
)

func versionedAgent(t *testing.T, work string) *CovoAgent {
	t.Helper()
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: &streamMockProvider{}, ProviderName: "mock", Model: "mock",
		HomeDir: t.TempDir(), WorkingDir: work, ToolProfile: "full", ToolsetOverride: []string{"full"}, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	ca.SetPermissionChecker(func(context.Context, string, []byte) bool { return true })
	t.Cleanup(ca.Close)
	return ca
}
func fileCall(ca *CovoAgent, name string, args any) (string, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	return ca.Core().InvokeTool(context.Background(), name, raw)
}
func readFileVersion(t *testing.T, ca *CovoAgent, path string) bool {
	t.Helper()
	if _, err := fileCall(ca, "read", map[string]any{"path": path}); err != nil {
		t.Fatal(err)
	}
	return ca.readTracker.HasRead(path)
}

func TestFileVersionDetectsExternalSameSizeSameMtimeChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("visible\nolder\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ca := versionedAgent(t, dir)
	if _, err := fileCall(ca, "write_file", map[string]any{"path": "file.txt", "content": "blind overwrite"}); err == nil {
		t.Fatal("unobserved overwrite was accepted")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileCall(ca, "read", map[string]any{"path": "file.txt", "offset": 1, "limit": 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("visible\nnewer\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := fileCall(ca, "write_file", map[string]any{"path": "file.txt", "content": "overwrite"}); err == nil {
		t.Fatal("stale window read allowed an overwrite")
	}
	content, _ := os.ReadFile(path)
	if string(content) != "visible\nnewer\n" {
		t.Fatal("external changes were overwritten")
	}
}

func TestFileVersionsAdvanceAcrossKnownWritesEditsAppendPatchAndMove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	ca := versionedAgent(t, dir)
	if _, err := fileCall(ca, "write_file", map[string]any{"path": "file.txt", "content": "one"}); err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		name string
		args any
	}{
		{"edit", map[string]any{"path": "file.txt", "edits": []map[string]string{{"oldText": "one", "newText": "two"}}}},
		{"edit_block", map[string]string{"path": "file.txt", "old": "two", "new": "three"}},
		{"append_file", map[string]string{"file_path": "file.txt", "content": "!"}},
		{"apply_patch", map[string]string{"patch": "*** Begin Patch\n*** Update File: file.txt\n@@\n-three!\n+four\n*** End Patch"}},
		{"move", map[string]string{"source": "file.txt", "dest": "moved.txt"}},
		{"write_file", map[string]string{"path": "moved.txt", "content": "final"}},
	} {
		if _, err := fileCall(ca, call.name, call.args); err != nil {
			t.Fatalf("%s failed after a known own write: %v", call.name, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("move source was not removed")
	}
	content, _ := os.ReadFile(filepath.Join(dir, "moved.txt"))
	if string(content) != "final" {
		t.Fatal("known version progression failed")
	}
}

type fixtureDeleteOps struct{}

func (fixtureDeleteOps) Stat(path string) (os.FileInfo, error) { return os.Stat(path) }
func (fixtureDeleteOps) Remove(path string) error              { return os.Remove(path) }
func (fixtureDeleteOps) RemoveAll(string) error                { return os.ErrPermission }

func TestKnownDeletionRecordsAbsenceWithoutApprovingExternalRecreation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	ca := versionedAgent(t, dir)
	if _, err := fileCall(ca, "write_file", map[string]string{"path": path, "content": "owned creation"}); err != nil {
		t.Fatal(err)
	}
	ca.Core().RegisterTools(sdktools.NewDeleteTool(dir, &sdktools.DeleteToolConfig{Operations: fixtureDeleteOps{}}))
	agenttools.ApplyToolContracts(ca.Core())
	agenttools.ApplyMutationLocks(ca.Core(), dir)
	agenttools.ApplyFileVersionGuards(ca.Core(), ca.readTracker, dir)
	if _, err := fileCall(ca, "delete", map[string]string{"path": path}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("delete did not remove the fixture")
	}
	if err := os.WriteFile(path, []byte("external recreation"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fileCall(ca, "write_file", map[string]string{"path": path, "content": "overwrite recreated file"}); err == nil {
		t.Fatal("known absence approved an unobserved external recreation")
	}
}

func TestFailedAndNonTextReadsNeverCreateVersionBaselines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.txt")
	ca := versionedAgent(t, dir)
	if _, err := fileCall(ca, "read", map[string]string{"path": "missing.txt"}); err == nil {
		t.Fatal("missing read succeeded")
	}
	if err := os.WriteFile(path, []byte("created externally"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fileCall(ca, "write_file", map[string]string{"path": "missing.txt", "content": "overwrite"}); err == nil {
		t.Fatal("failed read granted a baseline")
	}
	if _, err := fileCall(ca, "read", map[string]string{"path": dir}); err != nil {
		t.Fatal(err)
	}
	if ca.readTracker.HasRead(dir) {
		t.Fatal("directory listing granted file-content observation")
	}
	binary := filepath.Join(dir, "binary.bin")
	if err := os.WriteFile(binary, []byte{0, 1, 2, 3}, 0600); err != nil {
		t.Fatal(err)
	}
	fileCall(ca, "read", map[string]string{"path": binary})
	if ca.readTracker.HasRead(binary) {
		t.Fatal("binary/media dispatch granted a text baseline")
	}
}

func TestFailedEditInvalidatesThePreviousBaseline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	ca := versionedAgent(t, dir)
	readFileVersion(t, ca, path)
	if _, err := fileCall(ca, "edit_block", map[string]string{"path": path, "old": "not present anywhere", "new": "bad"}); err == nil {
		t.Fatal("missing edit pattern succeeded")
	}
	if _, err := fileCall(ca, "write_file", map[string]string{"path": path, "content": "retry without read"}); err == nil {
		t.Fatal("failed edit left a reusable baseline")
	}
	if supported := readFileVersion(t, ca, path); supported {
		if _, err := fileCall(ca, "write_file", map[string]string{"path": path, "content": "after read"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFileVersionRechecksAfterApprovalAndIsolatesAgents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	first, second := versionedAgent(t, dir), versionedAgent(t, dir)
	readFileVersion(t, first, path)
	if _, err := fileCall(second, "write_file", map[string]string{"path": path, "content": "cross-agent"}); err == nil {
		t.Fatal("another agent inherited observation")
	}
	readFileVersion(t, second, path)
	first.SetPermissionChecker(func(_ context.Context, name string, _ []byte) bool {
		if name == "write_file" {
			if err := os.WriteFile(path, []byte("human changed during approval"), 0600); err != nil {
				t.Error(err)
			}
		}
		return true
	})
	if _, err := fileCall(first, "write_file", map[string]string{"path": path, "content": "stale"}); err == nil {
		t.Fatal("approval-time modification bypassed locked revalidation")
	}
	if _, err := fileCall(second, "delete", map[string]string{"path": path}); err == nil {
		t.Fatal("stale deletion was accepted")
	}
	if content, _ := os.ReadFile(path); string(content) != "human changed during approval" {
		t.Fatal("stale mutation changed the file")
	}
}

func TestFileVersionConcurrentCooperatingWritersHaveOnlyOneWinner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	agents := []*CovoAgent{versionedAgent(t, dir), versionedAgent(t, dir)}
	supported := true
	for _, ca := range agents {
		supported = readFileVersion(t, ca, path) && supported
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for i, ca := range agents {
		workers.Add(1)
		go func(i int, ca *CovoAgent) {
			defer workers.Done()
			<-start
			_, err := fileCall(ca, "write_file", map[string]string{"path": path, "content": strings.Repeat("x", i+1)})
			results <- err
		}(i, ca)
	}
	close(start)
	workers.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		}
	}
	expected := 1
	if !supported {
		expected = 0
	}
	if winners != expected {
		t.Fatalf("expected %d successful version-bound writes, got %d", expected, winners)
	}
}

func TestEditorBackendCannotFallBackToDiskMutationAndInvalidatesSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	ca := versionedAgent(t, dir)
	readFileVersion(t, ca, path)
	pinned := ca.fsOps.SnapshotReadOperations().(interface {
		ObserveTextRead(string, []byte, bool) error
	})
	editor := &fakeACPFS{content: []byte("editor buffer")}
	ca.SetFileBackend(editor)
	if err := pinned.ObserveTextRead(path, []byte("disk"), false); err == nil {
		t.Fatal("old pinned read granted a new-backend baseline")
	}
	if ca.readTracker.HasRead(path) {
		t.Fatal("backend swap retained old observations")
	}
	for _, name := range []string{"write_file", "edit", "edit_block", "append_file", "apply_patch", "move", "delete"} {
		_, err := fileCall(ca, name, map[string]any{"path": path, "file_path": path, "content": "bad", "old": "disk", "new": "bad",
			"source": path, "dest": filepath.Join(dir, "dest"), "edits": []map[string]string{{"oldText": "disk", "newText": "bad"}},
			"patch": "*** Begin Patch\n*** Update File: " + path + "\n@@\n-disk\n+bad\n*** End Patch"})
		if err == nil {
			t.Fatalf("%s accepted an unsupported editor mutation", name)
		}
	}
	content, _ := os.ReadFile(path)
	if string(content) != "disk" || len(editor.written) != 0 {
		t.Fatal("unsupported editor mutation touched disk or editor")
	}
}

func TestVersionedPathsShareRelativeAndSymbolicAliases(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	link := filepath.Join(dir, "link.txt")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	ca := versionedAgent(t, dir)
	supported := readFileVersion(t, ca, "link.txt")
	_, err := fileCall(ca, "write_file", map[string]string{"path": "./target.txt", "content": "changed"})
	if !supported {
		if err == nil {
			t.Fatal("old SDK accepted unobserved overwrite")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileCall(ca, "move", map[string]string{"source": "link.txt", "dest": "new.txt"}); err == nil {
		t.Fatal("symbolic-link move confused link with target observation")
	}
}
