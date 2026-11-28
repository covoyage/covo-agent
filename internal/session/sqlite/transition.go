package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/covoyage/covonaut/agentcore"
)

// ReplaceTransitionSnapshot is reserved for an admitted model/mode transition.
// The ordinary append-oriented Save path is deliberately unchanged.
func (s *Store) ReplaceTransitionSnapshot(ctx context.Context, id string, snapshot agentcore.StateSnapshot) error {
	return s.replaceSnapshot(ctx, id, snapshot)
}

func (s *Store) ReplaceCompactionSnapshot(ctx context.Context, id string, snapshot agentcore.StateSnapshot) error {
	return s.replaceSnapshot(ctx, id, snapshot)
}

func (s *Store) ReplaceForkSnapshot(ctx context.Context, id string, snapshot agentcore.StateSnapshot) error {
	return s.replaceSnapshot(ctx, id, snapshot)
}

func (s *Store) ReplaceACPSnapshot(ctx context.Context, id string, snapshot agentcore.StateSnapshot) error {
	return s.replaceSnapshot(ctx, id, snapshot)
}

func (s *Store) replaceSnapshot(ctx context.Context, id string, snapshot agentcore.StateSnapshot) error {
	if id == "" {
		return fmt.Errorf("snapshot session ID is required")
	}
	type encoded struct {
		message        agentcore.Message
		payload, calls string
	}
	messages := make([]encoded, len(snapshot.Messages))
	for i, message := range snapshot.Messages {
		payload, err := json.Marshal(message)
		if err != nil {
			return fmt.Errorf("encode snapshot message %d: %w", i, err)
		}
		calls, err := json.Marshal(message.ToolCalls)
		if err != nil {
			return err
		}
		messages[i] = encoded{message: message, payload: string(payload), calls: string(calls)}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET status=?,turn=?,total_tokens=?,updated_at=unixepoch() WHERE id=?`,
			snapshot.Status, snapshot.Turn, snapshot.TotalUsage.TotalTokens, id)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows != 1 {
			return fmt.Errorf("snapshot session %q does not exist", id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id=?`, id); err != nil {
			return err
		}
		for i, entry := range messages {
			message := entry.message
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(session_id,seq,role,content,tool_name,tool_call_id,tool_calls,payload_json)
				VALUES(?,?,?,?,?,?,?,?)`, id, i, message.Role, message.Content, message.Name, message.ToolCallID, entry.calls, entry.payload); err != nil {
				return err
			}
		}
		return nil
	})
}
