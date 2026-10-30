package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/promptqueue"
	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
	"github.com/covoyage/covonaut/agentcore"
	modernsqlite "modernc.org/sqlite"
)

func openWriteTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestConnectionSettingsSurviveReconnect(t *testing.T) {
	dir := t.TempDir()
	store := openWriteTestStore(t, dir)
	check := func() {
		t.Helper()
		var mode string
		if err := store.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if !strings.EqualFold(mode, sqlitefs.EffectiveJournalMode(dir).String()) {
			t.Fatalf("journal_mode = %q", mode)
		}
		for pragma, want := range map[string]int{"busy_timeout": 5000, "foreign_keys": 1} {
			var got int
			if err := store.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
				t.Fatalf("%s = %d, want %d: %v", pragma, got, want, err)
			}
		}
		if err := store.EnsureSession(context.Background(), "cascade", ""); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendMessage(context.Background(), "cascade", agentcore.Message{Role: "user", Content: "delete me"}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteSession(context.Background(), "cascade"); err != nil {
			t.Fatal(err)
		}
		if n, err := store.MessageCount(context.Background(), "cascade"); err != nil || n != 0 {
			t.Fatalf("foreign key cascade after reconnect: count=%d err=%v", n, err)
		}
	}
	check()
	store.db.SetMaxIdleConns(0)
	check()
}

func TestWriterAdmissionRetriesRealContention(t *testing.T) {
	dir := t.TempDir()
	holder := openWriteTestStore(t, dir)
	waiter := openWriteTestStore(t, dir)
	if _, err := waiter.db.Exec(`PRAGMA busy_timeout = 1`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	held, err := holder.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()

	var acquired *sql.Tx
	attempts := 0
	err = retryWriterAdmission(ctx, func() error {
		attempts++
		if attempts == 2 {
			if err := held.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		acquired, err = waiter.db.BeginTx(ctx, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acquired.Rollback()
	if attempts != 2 {
		t.Fatalf("attempts = %d; BEGIN must acquire the writer slot before any reads", attempts)
	}
}

func TestWritesReportBusyWithoutChangingData(t *testing.T) {
	dir := t.TempDir()
	holder := openWriteTestStore(t, dir)
	waiter := openWriteTestStore(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	original := []promptqueue.Entry{{ID: "original", Text: "keep payload", QueuedAt: time.UnixMilli(1234)}}
	if err := holder.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "original"}); err != nil {
		t.Fatal(err)
	}
	if err := holder.SavePromptQueue(ctx, "session", original); err != nil {
		t.Fatal(err)
	}
	if _, err := waiter.db.Exec(`PRAGMA busy_timeout = 1`); err != nil {
		t.Fatal(err)
	}
	held, err := holder.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	operations := []struct {
		name string
		run  func() error
	}{
		{"append", func() error {
			return waiter.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "new"})
		}},
		{"save", func() error {
			return waiter.Save(ctx, "session", agentcore.StateSnapshot{Messages: []agentcore.Message{{Role: "user", Content: "snapshot"}}})
		}},
		{"replace queue", func() error {
			return waiter.SavePromptQueue(ctx, "session", []promptqueue.Entry{{ID: "new", Text: "replacement"}})
		}},
		{"clear queue", func() error { return waiter.SavePromptQueue(ctx, "session", nil) }},
		{"rename", func() error { return waiter.SetTitle(ctx, "session", "new title") }},
		{"delete", func() error { return waiter.Delete(ctx, "session") }},
	}
	for _, operation := range operations {
		t.Run(operation.name, func(t *testing.T) {
			err := operation.run()
			if !errors.Is(err, ErrWriteRetryable) || !isSQLiteBusy(err) || errors.Is(err, ErrWriteOutcomeUnknown) {
				t.Fatalf("expected retryable admission failure, got %v", err)
			}
		})
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, err := waiter.MessageCount(ctx, "session"); err != nil || n != 1 {
		t.Fatalf("count = %d, err = %v", n, err)
	}
	queue, err := waiter.LoadPromptQueue(ctx, "session")
	if err != nil || len(queue) != 1 || queue[0].ID != original[0].ID || queue[0].Text != original[0].Text {
		t.Fatalf("queue changed on failed admission: %+v, %v", queue, err)
	}
	var title string
	if err := waiter.db.QueryRow(`SELECT title FROM sessions WHERE id = 'session'`).Scan(&title); err != nil || title != "" {
		t.Fatalf("title changed: %q, %v", title, err)
	}
	if err := waiter.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "after release"}); err != nil {
		t.Fatal(err)
	}
	if n, err := waiter.MessageCount(ctx, "session"); err != nil || n != 2 {
		t.Fatalf("count after release = %d, err = %v", n, err)
	}
}

func TestWriterAdmissionHonorsCancellation(t *testing.T) {
	store := openWriteTestStore(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.AppendMessage(ctx, "cancelled", agentcore.Message{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("already cancelled: %v", err)
	}

	dir := t.TempDir()
	holder := openWriteTestStore(t, dir)
	waiter := openWriteTestStore(t, dir)
	if _, err := waiter.db.Exec(`PRAGMA busy_timeout = 1`); err != nil {
		t.Fatal(err)
	}
	held, err := holder.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()
	attempts := 0
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	err = retryWriterAdmission(ctx, func() error {
		attempts++
		_, err := waiter.db.BeginTx(ctx, nil)
		if !isSQLiteBusy(err) {
			t.Fatalf("expected real writer contention, got %v", err)
		}
		cancel()
		return err
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("cancelled admission: attempts=%d err=%v", attempts, err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	attempts = 0
	err = retryWriterAdmission(ctx, func() error {
		attempts++
		_, err := waiter.db.BeginTx(ctx, nil)
		if !isSQLiteBusy(err) {
			t.Fatalf("expected real writer contention, got %v", err)
		}
		time.AfterFunc(10*time.Millisecond, cancel)
		return err
	})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("cancelled backoff: attempts=%d err=%v", attempts, err)
	}
}

func TestConcurrentMessageWritersKeepSequenceAndPayload(t *testing.T) {
	dir := t.TempDir()
	const writers, messages = 4, 20
	stores := make([]*Store, writers)
	for i := range stores {
		stores[i] = openWriteTestStore(t, dir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for writer, store := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < messages; i++ {
				msg := agentcore.Message{Role: "user", Content: fmt.Sprintf("writer-%d/message-%d", writer, i)}
				var err error
				if i%2 == 0 {
					err = store.AppendMessage(ctx, "shared", msg)
				} else {
					err = store.Save(ctx, "shared", agentcore.StateSnapshot{Messages: []agentcore.Message{msg}})
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	rows, err := stores[0].db.QueryContext(ctx, `SELECT seq, content FROM messages WHERE session_id = 'shared' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := make(map[string]bool)
	next := make([]int, writers)
	for rows.Next() {
		var seq, writer, message int
		var content string
		if err := rows.Scan(&seq, &content); err != nil {
			t.Fatal(err)
		}
		if seq != len(seen) || seen[content] {
			t.Fatalf("duplicate or noncontiguous sequence: seq=%d content=%q", seq, content)
		}
		if _, err := fmt.Sscanf(content, "writer-%d/message-%d", &writer, &message); err != nil {
			t.Fatal(err)
		}
		if writer < 0 || writer >= writers || message != next[writer] {
			t.Fatalf("writer order changed: %q, next=%v", content, next)
		}
		next[writer]++
		seen[content] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != writers*messages {
		t.Fatalf("messages = %d, want %d", len(seen), writers*messages)
	}
}

func TestFailedMessageWriteRollsBackSessionAndSequence(t *testing.T) {
	store := openWriteTestStore(t, t.TempDir())
	ctx := context.Background()
	if _, err := store.db.Exec(`
		CREATE TRIGGER reject_message BEFORE INSERT ON messages
		WHEN new.content = 'reject' BEGIN SELECT RAISE(ABORT, 'message rejected'); END
	`); err != nil {
		t.Fatal(err)
	}
	err := store.Save(ctx, "session", agentcore.StateSnapshot{Messages: []agentcore.Message{
		{Role: "user", Content: "first"}, {Role: "user", Content: "reject"},
	}})
	if err == nil || errors.Is(err, ErrWriteRetryable) || errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("expected nonretryable statement failure: %v", err)
	}
	if exists, err := store.Has(ctx, "session"); err != nil || exists {
		t.Fatalf("partial session committed: exists=%v err=%v", exists, err)
	}
	if err := store.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "reject"}); err == nil {
		t.Fatal("append should fail")
	}
	if err := store.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "valid"}); err != nil {
		t.Fatal(err)
	}
	var seq, count int
	if err := store.db.QueryRow(`SELECT min(seq), count(*) FROM messages WHERE session_id = 'session'`).Scan(&seq, &count); err != nil || seq != 0 || count != 1 {
		t.Fatalf("rollback consumed sequence or retained messages: seq=%d count=%d err=%v", seq, count, err)
	}
}

func TestFailedQueueReplacementPreservesOriginal(t *testing.T) {
	store := openWriteTestStore(t, t.TempDir())
	ctx := context.Background()
	if err := store.SavePromptQueue(ctx, "session", []promptqueue.Entry{{ID: "original", Text: "keep"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		CREATE TRIGGER reject_queue BEFORE INSERT ON prompt_queue
		WHEN new.id = 'reject' BEGIN SELECT RAISE(ABORT, 'queue rejected'); END
	`); err != nil {
		t.Fatal(err)
	}
	if err := store.SavePromptQueue(ctx, "session", []promptqueue.Entry{{ID: "first"}, {ID: "reject"}}); err == nil {
		t.Fatal("replacement should fail")
	}
	got, err := store.LoadPromptQueue(ctx, "session")
	if err != nil || len(got) != 1 || got[0].ID != "original" || got[0].Text != "keep" {
		t.Fatalf("partial queue replacement committed: %+v err=%v", got, err)
	}
}

type commitErrorConnector struct {
	dsn string
	err error
}

func (c commitErrorConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return commitErrorConn{Conn: conn, err: c.err}, nil
}

func (c commitErrorConnector) Driver() driver.Driver { return &modernsqlite.Driver{} }

type commitErrorConn struct {
	driver.Conn
	err error
}

func (c commitErrorConn) Begin() (driver.Tx, error) {
	tx, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	return commitErrorTx{Tx: tx, err: c.err}, nil
}

type commitErrorTx struct {
	driver.Tx
	err error
}

func (tx commitErrorTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	return tx.err
}

func TestCommitAcknowledgementFailureIsNotReplayed(t *testing.T) {
	dir := t.TempDir()
	observer := openWriteTestStore(t, dir)
	lostAck := errors.New("injected commit acknowledgement failure")
	db := sql.OpenDB(commitErrorConnector{dsn: sqlitefs.BuildDSN(dir), err: lostAck})
	defer db.Close()
	store := &Store{db: db}
	ctx := context.Background()
	err := store.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "exactly once"})
	if !errors.Is(err, ErrWriteOutcomeUnknown) || !errors.Is(err, lostAck) || errors.Is(err, ErrWriteRetryable) {
		t.Fatalf("expected unknown outcome preserving cause, got %v", err)
	}
	snap, err := observer.Load(ctx, "session")
	if err != nil || len(snap.Messages) != 1 || snap.Messages[0].Content != "exactly once" {
		t.Fatalf("committed write was lost or replayed: %+v err=%v", snap.Messages, err)
	}
}

func TestBusyCommitIsNotRetried(t *testing.T) {
	dir := t.TempDir()
	writer := openWriteTestStore(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := writer.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "original"}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.db.Exec(`PRAGMA journal_mode = DELETE; PRAGMA busy_timeout = 1`); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open("sqlite", sqlitefs.EffectiveDBPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	readTx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer readTx.Rollback()
	var n int
	if err := readTx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = writer.writeTx(ctx, func(tx *sql.Tx) error {
		calls++
		_, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, seq, role, content) VALUES ('session', 1, 'user', 'blocked commit')`)
		return err
	})
	if calls != 1 || !isSQLiteBusy(err) || !errors.Is(err, ErrWriteOutcomeUnknown) || errors.Is(err, ErrWriteRetryable) {
		t.Fatalf("commit busy must not replay the transaction: calls=%d err=%v", calls, err)
	}
	if err := readTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if n, err := writer.MessageCount(ctx, "session"); err != nil || n != 1 {
		t.Fatalf("failed commit not rolled back: count=%d err=%v", n, err)
	}
	if err := writer.AppendMessage(ctx, "session", agentcore.Message{Role: "user", Content: "after commit failure"}); err != nil {
		t.Fatalf("connection unusable after commit failure: %v", err)
	}
}

func TestConcurrentStoreStartup(t *testing.T) {
	dir := t.TempDir()
	const writers = 4
	start := make(chan struct{})
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			store, err := NewStore(dir)
			if err != nil {
				errs <- err
				return
			}
			errs <- store.Close()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestWriterAdmissionDoesNotRetryOtherErrors(t *testing.T) {
	for _, cause := range []error{errors.New("database is locked (SQLITE_BUSY)"), driver.ErrBadConn} {
		attempts := 0
		err := retryWriterAdmission(context.Background(), func() error {
			attempts++
			return cause
		})
		if attempts != 1 || !errors.Is(err, cause) || errors.Is(err, ErrWriteRetryable) {
			t.Fatalf("unexpected retry: attempts=%d err=%v", attempts, err)
		}
	}
}

func TestSQLiteBusyClassificationUsesDriverCode(t *testing.T) {
	store := openWriteTestStore(t, t.TempDir())
	_, err := store.db.Exec(`SELECT * FROM missing_table`)
	if err == nil || isSQLiteBusy(fmt.Errorf("wrapped: %w", err)) {
		t.Fatalf("non-busy SQLite error misclassified: %v", err)
	}
}

func TestDatabasePathEscaping(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions #?%")
	// NewStore expects its directory to exist.
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	store := openWriteTestStore(t, dir)
	if err := store.AppendMessage(context.Background(), "session", agentcore.Message{Role: "user", Content: "escaped path"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sqlitefs.EffectiveDBPath(dir)); err != nil {
		t.Fatalf("database not created at escaped path: %v", err)
	}
}

func TestRelativeDatabasePath(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.Rel(cwd, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := openWriteTestStore(t, dir)
	if err := store.AppendMessage(context.Background(), "relative", agentcore.Message{Role: "user", Content: "relative path"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sqlitefs.EffectiveDBPath(dir)); err != nil {
		t.Fatal(err)
	}
}
