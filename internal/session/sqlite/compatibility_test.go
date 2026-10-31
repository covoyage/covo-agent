package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
	"github.com/covoyage/covonaut/agentcore"
)

func compatibilityFixture(t *testing.T, dir, schema string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func compatibilityFileHash(t *testing.T, dir string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(sqlitefs.EffectiveDBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func TestSessionCompatibilityRefusesWithoutChangingDatabase(t *testing.T) {
	legacy := `CREATE TABLE sessions(id TEXT PRIMARY KEY); INSERT INTO sessions VALUES('keep');`
	version := `CREATE TABLE schema_version(version INTEGER PRIMARY KEY);`
	for _, test := range []struct {
		name, schema string
	}{
		{"foreign-application", legacy + `PRAGMA application_id=1234;`},
		{"future-version", legacy + version + `INSERT INTO schema_version VALUES(2);` + fmt.Sprintf(`PRAGMA application_id=%d;`, sessionApplicationID)},
		{"negative-version", legacy + version + `INSERT INTO schema_version VALUES(-1);`},
		{"zero-version-row", legacy + version + `INSERT INTO schema_version VALUES(0);`},
		{"multiple-versions", legacy + version + `INSERT INTO schema_version VALUES(1),(2);`},
		{"missing-identity", legacy + version + `INSERT INTO schema_version VALUES(1);`},
		{"empty-owned-version", legacy + version + fmt.Sprintf(`PRAGMA application_id=%d;`, sessionApplicationID)},
		{"missing-owned-version", legacy + fmt.Sprintf(`PRAGMA application_id=%d;`, sessionApplicationID)},
		{"malformed-version", legacy + `CREATE TABLE schema_version(version TEXT PRIMARY KEY); INSERT INTO schema_version VALUES('latest');`},
		{"version-view", legacy + `CREATE VIEW schema_version AS SELECT 1 AS version;`},
		{"unrecognized-user-version", legacy + `PRAGMA user_version=9;`},
		{"foreign-unmarked", `CREATE TABLE inventory(id TEXT PRIMARY KEY, stock INTEGER); INSERT INTO inventory VALUES('keep',42);`},
		{"foreign-view", `CREATE VIEW foreign_view AS SELECT 1;`},
		{"unrecognized-fts", legacy + `CREATE TABLE messages_fts(trigram TEXT); INSERT INTO messages_fts VALUES('operator data');`},
		{"wrong-session-key", `CREATE TABLE sessions(id INTEGER PRIMARY KEY);`},
		{"composite-session-key", `CREATE TABLE sessions(id TEXT, extension TEXT, PRIMARY KEY(id,extension));`},
		{"missing-message-role", legacy + `CREATE TABLE messages(rowid INTEGER PRIMARY KEY,session_id TEXT NOT NULL,seq INTEGER NOT NULL);`},
		{"wrong-message-role", legacy + `CREATE TABLE messages(rowid INTEGER PRIMARY KEY,session_id TEXT NOT NULL,seq INTEGER NOT NULL,role BLOB NOT NULL);`},
		{"stamped-missing-tables", legacy + version + `INSERT INTO schema_version VALUES(1);` + fmt.Sprintf(`PRAGMA application_id=%d;`, sessionApplicationID)},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			compatibilityFixture(t, dir, test.schema)
			before := compatibilityFileHash(t, dir)
			store, err := NewStore(dir)
			if store != nil {
				store.Close()
				t.Fatal("incompatible database was opened")
			}
			if !errors.Is(err, ErrSessionCompatibility) {
				t.Fatalf("compatibility failure not propagated: %v", err)
			}
			if before != compatibilityFileHash(t, dir) {
				t.Fatal("refusal changed the database, including its journal mode")
			}
		})
	}
}

func TestSessionCompatibilityRecognizesLegacyAndPreservesExtensions(t *testing.T) {
	for _, versionTable := range []bool{false, true} {
		t.Run(fmt.Sprint(versionTable), func(t *testing.T) {
			dir := t.TempDir()
			schema := `CREATE TABLE sessions(id TEXT PRIMARY KEY,extra BLOB);
				INSERT INTO sessions VALUES('keep',x'0102ff');
				CREATE TABLE operator_extension(value TEXT); INSERT INTO operator_extension VALUES('keep extension');
				CREATE TABLE messages(rowid INTEGER PRIMARY KEY AUTOINCREMENT,session_id TEXT NOT NULL,seq INTEGER NOT NULL,role TEXT NOT NULL,content TEXT);
				INSERT INTO messages(session_id,seq,role,content) VALUES('keep',0,'user','preserved message');`
			if versionTable {
				schema += `CREATE TABLE schema_version(version INTEGER PRIMARY KEY);`
			}
			compatibilityFixture(t, dir, schema)
			store, err := NewStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := requireCurrentSessionFormat(store.db); err != nil {
				t.Fatal(err)
			}
			var extra []byte
			var extension string
			if err := store.db.QueryRow(`SELECT extra FROM sessions WHERE id='keep'`).Scan(&extra); err != nil || string(extra) != string([]byte{1, 2, 255}) {
				t.Fatal("extension column changed", extra, err)
			}
			if err := store.db.QueryRow(`SELECT value FROM operator_extension`).Scan(&extension); err != nil || extension != "keep extension" {
				t.Fatal("extension table changed", extension, err)
			}
			snapshot, err := store.Load(context.Background(), "keep")
			if err != nil || len(snapshot.Messages) != 1 || snapshot.Messages[0].Content != "preserved message" {
				t.Fatal("legacy messages changed", snapshot.Messages, err)
			}
			if err := store.AppendMessage(context.Background(), "keep", agentcore.Message{Role: "assistant", Content: "new message"}); err != nil {
				t.Fatal(err)
			}
			if err := store.migrate(); err != nil {
				t.Fatalf("current format was not idempotent: %v", err)
			}
		})
	}
}

func TestSessionCompatibilityStampFailureRollsBackCompleteMigration(t *testing.T) {
	dir := t.TempDir()
	compatibilityFixture(t, dir, `
		CREATE TABLE schema_version(version INTEGER PRIMARY KEY);
		CREATE TRIGGER reject_version BEFORE INSERT ON schema_version BEGIN SELECT RAISE(ABORT,'stamp refused'); END;
		CREATE TABLE sessions(id TEXT PRIMARY KEY); INSERT INTO sessions VALUES('keep');
		CREATE TABLE messages(rowid INTEGER PRIMARY KEY,session_id TEXT NOT NULL,seq INTEGER NOT NULL,role TEXT NOT NULL,content TEXT);
		INSERT INTO messages VALUES(1,'keep',0,'user','中文记录');
		CREATE VIRTUAL TABLE messages_fts USING fts5(content,session_id UNINDEXED,role UNINDEXED,content='messages',content_rowid='rowid');
		INSERT INTO messages_fts(rowid,content,session_id,role) SELECT rowid,content,session_id,role FROM messages;
	`)
	store, err := NewStore(dir)
	if store != nil || err == nil || !strings.Contains(err.Error(), "stamp refused") {
		t.Fatalf("injected final stamp failure was hidden: %v", err)
	}
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var versionRows, id, summaryColumns, payloadColumns, queueTables, messages int
	for query, dest := range map[string]*int{
		`SELECT count(*) FROM schema_version`: &versionRows,
		`PRAGMA application_id`:               &id,
		`SELECT count(*) FROM pragma_table_info('sessions') WHERE name='summary'`:      &summaryColumns,
		`SELECT count(*) FROM pragma_table_info('messages') WHERE name='payload_json'`: &payloadColumns,
		`SELECT count(*) FROM sqlite_schema WHERE name='prompt_queue'`:                 &queueTables,
		`SELECT count(*) FROM messages`:                                                &messages,
	} {
		if err := db.QueryRow(query).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	var ftsSQL string
	if err := db.QueryRow(`SELECT sql FROM sqlite_schema WHERE name='messages_fts'`).Scan(&ftsSQL); err != nil {
		t.Fatal(err)
	}
	if versionRows != 0 || id != 0 || summaryColumns != 0 || payloadColumns != 0 || queueTables != 0 ||
		messages != 1 || strings.Contains(ftsSQL, "trigram") {
		t.Fatal("a failed final stamp left a partial migration")
	}
	if _, err := db.Exec(`DROP TRIGGER reject_version`); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(dir)
	if err != nil {
		t.Fatalf("retry after removing the obstruction failed: %v", err)
	}
	defer store.Close()
	if err := requireCurrentSessionFormat(store.db); err != nil {
		t.Fatal(err)
	}
}

func TestSessionCompatibilityRejectsUnrecognizedDerivedIndexAtomically(t *testing.T) {
	dir := t.TempDir()
	compatibilityFixture(t, dir, `CREATE TABLE sessions(id TEXT PRIMARY KEY); CREATE TABLE messages_fts(trigram TEXT); INSERT INTO messages_fts VALUES('operator data');`)
	if store, err := NewStore(dir); store != nil || !errors.Is(err, ErrSessionCompatibility) {
		t.Fatalf("unrecognized table was treated as disposable FTS: %v", err)
	}
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var columns int
	var value string
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('sessions')`).Scan(&columns); err != nil || columns != 1 {
		t.Fatal("schema repair was not rolled back", columns, err)
	}
	if err := db.QueryRow(`SELECT trigram FROM messages_fts`).Scan(&value); err != nil || value != "operator data" {
		t.Fatal("unrecognized index data changed", value, err)
	}
}

func TestSessionCompatibilityStopsAlreadyOpenWriter(t *testing.T) {
	for _, tamper := range []string{
		`UPDATE schema_version SET version=2`,
		`DELETE FROM schema_version`,
		`DROP TABLE schema_version`,
		`PRAGMA application_id=1234`,
	} {
		t.Run(tamper, func(t *testing.T) {
			store := newTestStore(t)
			ctx := context.Background()
			if err := store.AppendMessage(ctx, "keep", agentcore.Message{Role: "user", Content: "original"}); err != nil {
				t.Fatal(err)
			}

			if _, err := store.db.Exec(tamper); err != nil {
				t.Fatal(err)
			}
			executed := false
			err := store.writeTx(ctx, func(*sql.Tx) error { executed = true; return nil })
			if executed || !errors.Is(err, ErrSessionCompatibility) || errors.Is(err, ErrWriteOutcomeUnknown) {
				t.Fatalf("stale writer entered its transaction body: executed=%v error=%v", executed, err)
			}
			if err := store.AppendMessage(ctx, "keep", agentcore.Message{Role: "assistant", Content: "must not appear"}); !errors.Is(err, ErrSessionCompatibility) {
				t.Fatal("append ignored the compatibility gate", err)
			}
			if count, err := store.MessageCount(ctx, "keep"); err != nil || count != 1 {
				t.Fatal("rejected write changed messages", count, err)
			}
		})
	}
}

func TestSessionCompatibilityGuardsAllSnapshotAndQueueWrites(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if err := store.AppendMessage(ctx, "keep", agentcore.Message{Role: "user", Content: "original"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE schema_version SET version=2`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		write func() error
	}{
		{"save", func() error {
			return store.Save(ctx, "keep", agentcore.StateSnapshot{Messages: []agentcore.Message{{Role: "user", Content: "replaced"}}})
		}},
		{"transition", func() error { return store.ReplaceTransitionSnapshot(ctx, "keep", agentcore.StateSnapshot{}) }},
		{"delete", func() error { return store.DeleteSession(ctx, "keep") }},
		{"queue-clear", func() error { return store.SavePromptQueue(ctx, "keep", nil) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.write(); !errors.Is(err, ErrSessionCompatibility) {
				t.Fatal("mutation ignored changed format", err)
			}
		})
	}
	if count, err := store.MessageCount(ctx, "keep"); err != nil || count != 1 {
		t.Fatal("blocked snapshots/deletion changed messages", count, err)
	}
}

func TestSessionCompatibilityMigrationCommitAcknowledgementFailure(t *testing.T) {
	dir := t.TempDir()
	compatibilityFixture(t, dir, `CREATE TABLE sessions(id TEXT PRIMARY KEY); INSERT INTO sessions VALUES('keep');`)
	lostAck := errors.New("injected migration acknowledgement failure")
	db := sql.OpenDB(commitErrorConnector{dsn: sqlitefs.BuildDSN(dir), err: lostAck})
	defer db.Close()
	store := &Store{db: db}
	err := store.migrate()
	if !errors.Is(err, ErrWriteOutcomeUnknown) || !errors.Is(err, lostAck) || store.formatGated {
		t.Fatal("ambiguous migration was published or silently retried", err)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatal("committed migration could not be reconciled by reopen", err)
	}
	defer reopened.Close()
	if err := requireCurrentSessionFormat(reopened.db); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := reopened.db.QueryRow(`SELECT count(*) FROM schema_version`).Scan(&rows); err != nil || rows != 1 {
		t.Fatal("migration stamp was replayed", rows, err)
	}
}

func TestSessionCompatibilityRechecksMigrationWithoutPreflight(t *testing.T) {
	dir := t.TempDir()
	compatibilityFixture(t, dir, `CREATE TABLE sessions(id TEXT PRIMARY KEY); INSERT INTO sessions VALUES('keep');
		CREATE TABLE schema_version(version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES(2);`)
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	before := compatibilityFileHash(t, dir)
	store := &Store{db: db}
	if err := store.migrate(); !errors.Is(err, ErrSessionCompatibility) || store.formatGated {
		t.Fatal("migration trusted a stale or absent preflight", err)
	}
	var columns int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('sessions')`).Scan(&columns); err != nil || columns != 1 {
		t.Fatal("migration changed an incompatible schema", columns, err)
	}
	if before != compatibilityFileHash(t, dir) {
		t.Fatal("transactional compatibility refusal modified the database")
	}
}

func TestSessionCompatibilityPreflightEscapedAndRelativePaths(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(fmt.Sprint(relative), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "sessions #?&")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			compatibilityFixture(t, dir, `CREATE TABLE foreign_data(value TEXT); INSERT INTO foreign_data VALUES('preserve');`)
			before := compatibilityFileHash(t, dir)
			if relative {
				cwd, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				dir, err = filepath.Rel(cwd, dir)
				if err != nil {
					t.Fatal(err)
				}
			}
			if store, err := NewStore(dir); store != nil || !errors.Is(err, ErrSessionCompatibility) {
				t.Fatal("special path skipped preflight", err)
			}
			if before != compatibilityFileHash(t, dir) {
				t.Fatal("relative/escaped preflight applied mutating pragmas")
			}
		})
	}
}
