package acp

import (
	"context"
	"errors"
	"os"
	"testing"

	acplib "github.com/covoyage/covonaut/acp"
)

func TestFileSessionListPreservesStorageErrors(t *testing.T) {
	store := newFileSessionStore(t.TempDir())
	if sessions, err := store.ListSessionsContext(t.Context(), ""); err != nil || len(sessions) != 0 {
		t.Fatal("missing initial index is not an empty session store", sessions, err)
	}
	if err := store.SaveSessionMeta(acplib.SessionMeta{SessionID: "first", CWD: "/fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSessionMeta(acplib.SessionMeta{SessionID: "second", CWD: "/other"}); err != nil {
		t.Fatal(err)
	}
	if sessions, err := store.ListSessionsContext(t.Context(), "/fixture"); err != nil || len(sessions) != 1 || sessions[0].SessionID != "first" {
		t.Fatal("workspace filtering changed", sessions, err)
	}
	if err := os.WriteFile(store.path, []byte(`{broken index`), 0600); err != nil {
		t.Fatal(err)
	}
	if sessions, err := store.ListSessionsContext(t.Context(), ""); err == nil || sessions != nil {
		t.Fatal("corrupt index became an empty success", sessions, err)
	}
	directory := &fileSessionStore{path: t.TempDir()}
	if sessions, err := directory.ListSessionsContext(t.Context(), ""); err == nil || sessions != nil {
		t.Fatal("unreadable index became an empty success", sessions, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.ListSessionsContext(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled list lost request context", err)
	}
}
