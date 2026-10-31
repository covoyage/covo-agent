package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	modernsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	// ErrWriteRetryable indicates writer admission failed without executing a write.
	ErrWriteRetryable = errors.New("sqlite writer busy; write was not started")
	// ErrWriteOutcomeUnknown indicates a commit failed; callers must reconcile
	// persisted state rather than blindly replaying a non-idempotent operation.
	ErrWriteOutcomeUnknown = errors.New("sqlite write outcome unknown")
)

func isSQLiteBusy(err error) bool {
	var sqliteErr *modernsqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY
}

// RetryWriterAdmission retries only operations that have not started a write,
// such as opening a connection or beginning an immediate transaction.
func RetryWriterAdmission(ctx context.Context, admit func() error) error {
	return retryWriterAdmission(ctx, admit)
}

// retryWriterAdmission never runs transaction bodies or retries commits.
func retryWriterAdmission(ctx context.Context, admit func() error) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := admit()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isSQLiteBusy(err) {
			return err
		}
		if attempt == 2 {
			return fmt.Errorf("%w: %w", ErrWriteRetryable, err)
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Store) writeTx(ctx context.Context, write func(*sql.Tx) error) error {
	var tx *sql.Tx
	if err := retryWriterAdmission(ctx, func() error {
		var err error
		tx, err = s.db.BeginTx(ctx, nil)
		return err
	}); err != nil {
		return fmt.Errorf("begin write: %w", err)
	}
	defer tx.Rollback()

	if s.formatGated {
		if err := requireCurrentSessionFormat(tx); err != nil {
			return err
		}
	}
	if err := write(tx); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			return errors.Join(err, fmt.Errorf("rollback write: %w", rollbackErr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: %w", ErrWriteOutcomeUnknown, err)
	}
	return nil
}

func (s *Store) execWrite(ctx context.Context, query string, args ...any) error {
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}
