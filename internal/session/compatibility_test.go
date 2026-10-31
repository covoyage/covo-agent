package session

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	sessionsqlite "github.com/covoyage/covo-agent/internal/session/sqlite"
	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
)

func TestManagerPropagatesIncompatibleDatabaseWithoutFallback(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE sessions(id TEXT PRIMARY KEY); INSERT INTO sessions VALUES('keep');
		CREATE TABLE schema_version(version INTEGER PRIMARY KEY); INSERT INTO schema_version VALUES(2);
		PRAGMA application_id=1129272911; PRAGMA journal_mode=DELETE;`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	path := sqlitefs.EffectiveDBPath(dir)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(home)
	if manager != nil || !errors.Is(err, sessionsqlite.ErrSessionCompatibility) {
		t.Fatalf("manager substituted an empty/memory store: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || sha256.Sum256(before) != sha256.Sum256(after) {
		t.Fatal("manager changed an incompatible session database", err)
	}
}
