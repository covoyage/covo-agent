package inbox

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

func openDeliveryDatabase(filename string) (*sql.DB, error) {
	path := (&url.URL{Path: filepath.ToSlash(filename)}).EscapedPath()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout%285000%29")
	if err != nil {
		return nil, fmt.Errorf("inbox: reopen delivery database: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// PeekScope never consumes messages. The scope is a host-generated wake token.
func (s *Store) PeekScope(ctx context.Context, sessionID, scope string) ([]Message, error) {
	if sessionID == "" || scope == "" {
		return nil, fmt.Errorf("inbox: session and wake scope are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT id,recipient_session_id,sender_session_id,message,created_at,status
		FROM inbox WHERE recipient_session_id=? AND wake_scope=? AND status='pending' ORDER BY created_at,id`, sessionID, scope)
	if err != nil {
		return nil, fmt.Errorf("inbox: peek wake scope: %w", err)
	}
	defer rows.Close()
	var messages []Message
	for rows.Next() {
		var message Message
		var created int64
		if err := rows.Scan(&message.ID, &message.RecipientSession, &message.SenderSession, &message.Message, &created, &message.Status); err != nil {
			return nil, err
		}
		message.CreatedAt = time.Unix(created, 0)
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func (s *Store) Acknowledge(ctx context.Context, sessionID string, ids []int64) error {
	if sessionID == "" || len(ids) == 0 {
		return fmt.Errorf("inbox: session and message IDs are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// One transaction preserves all-or-nothing acknowledgement for a batch.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for start := 0; start < len(ids); start += 100 {
		end := min(start+100, len(ids))
		args := []any{sessionID}
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox SET status='drained' WHERE recipient_session_id=? AND status='pending' AND id IN (`+
			strings.TrimSuffix(strings.Repeat("?,", end-start), ",")+`)`, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
