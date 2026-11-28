package sqlite

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
	"github.com/covoyage/covonaut/agentcore"
)

func TestSessionListingDeterministicTieBreakerAndMessageCountTriggers(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Create 3 sessions and pin them to the exact same updated_at timestamp.
	for _, id := range []string{"sess-a", "sess-c", "sess-b"} {
		if err := store.EnsureSession(ctx, id, "/work"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AppendMessage(ctx, "sess-a", agentcore.Message{Role: agentcore.RoleUser, Content: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(ctx, "sess-b", agentcore.Message{Role: agentcore.RoleUser, Content: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessage(ctx, "sess-b", agentcore.Message{Role: agentcore.RoleAssistant, Content: "two"}); err != nil {
		t.Fatal(err)
	}
	// Replace snapshot on sess-b with 1 message: trigger must decrement and increment cleanly.
	if err := store.ReplaceACPSnapshot(ctx, "sess-b", agentcore.StateSnapshot{
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "compacted"}},
	}); err != nil {
		t.Fatal(err)
	}
	// Copy sess-b messages into sess-c: message_count on sess-c becomes 1.
	if err := store.CopyMessages(ctx, "sess-b", "sess-c"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().ExecContext(ctx, `UPDATE sessions SET updated_at = 1700000000`); err != nil {
		t.Fatal(err)
	}

	ids, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{"sess-c", "sess-b", "sess-a"}
	if strings.Join(ids, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("List order = %v, want %v", ids, wantOrder)
	}

	infos, err := store.ListSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 3 {
		t.Fatalf("len(infos) = %d", len(infos))
	}
	for i, wantID := range wantOrder {
		if infos[i].ID != wantID || infos[i].MsgCount != 1 {
			t.Fatalf("info[%d] = %+v, want id=%s msgCount=1", i, infos[i], wantID)
		}
	}

	latest, err := store.LatestSessionID(ctx, "/work")
	if err != nil || latest != "sess-c" {
		t.Fatalf("LatestSessionID = %q err=%v, want sess-c", latest, err)
	}

	// Verify EXPLAIN QUERY PLAN uses the targeted indexes instead of scanning messages.
	rows, err := store.DB().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT id FROM sessions ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	usedIdx := false
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "idx_sessions_updated") {
			usedIdx = true
		}
	}
	if !usedIdx {
		t.Fatal("expected List/ListSessions query to use idx_sessions_updated")
	}
}

func TestMigrateBackfillsMessageCountOnLegacyStore(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an existing DB without sessions.message_count.
	if _, err := db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			title TEXT DEFAULT '',
			cwd TEXT DEFAULT '',
			status TEXT DEFAULT 'active',
			parent_id TEXT DEFAULT '',
			label TEXT DEFAULT '',
			summary TEXT DEFAULT '',
			created_at INTEGER DEFAULT (unixepoch()),
			updated_at INTEGER DEFAULT (unixepoch()),
			turn INTEGER DEFAULT 0,
			total_tokens INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			rowid INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			role TEXT NOT NULL,
			content TEXT DEFAULT '',
			tool_name TEXT DEFAULT '',
			tool_call_id TEXT DEFAULT '',
			tool_calls TEXT DEFAULT '[]',
			payload_json TEXT,
			token_count INTEGER DEFAULT 0,
			created_at INTEGER DEFAULT (unixepoch())
		);
		INSERT INTO sessions(id, cwd) VALUES ('legacy-1', '/repo');
		INSERT INTO messages(session_id, seq, role, content) VALUES ('legacy-1', 0, 'user', 'hi'), ('legacy-1', 1, 'assistant', 'hello');
	`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	infos, err := store.ListSessions(context.Background())
	if err != nil || len(infos) != 1 || infos[0].MsgCount != 2 {
		t.Fatalf("expected backfilled message_count=2, got %+v err=%v", infos, err)
	}
}
