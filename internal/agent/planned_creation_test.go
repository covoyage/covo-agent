package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPlannedCreationCannotOverwriteFileCreatedDuringApproval(t *testing.T) {
	dir := t.TempDir()
	ca := versionedAgent(t, dir)
	path := filepath.Join(dir, "file")
	ca.SetPlannedPermissionChecker(func(context.Context, string, []byte, json.RawMessage) bool {
		if err := os.WriteFile(path, []byte("external creation"), 0600); err != nil {
			t.Fatal(err)
		}
		return true
	})
	if _, err := fileCall(ca, "write_file", map[string]string{"path": "file", "content": "ours"}); err == nil {
		t.Fatal("creation overwrote a newly appearing file")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "external creation" {
		t.Fatal("external file changed")
	}
}
