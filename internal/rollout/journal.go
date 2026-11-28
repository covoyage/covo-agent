package rollout

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

const journalWriteTimeout = 5 * time.Second
const MaxPendingEvents = 64

type journalEvent struct {
	Kind        string             `json:"kind"`
	Turn        int                `json:"turn,omitempty"`
	StartedAt   time.Time          `json:"started_at,omitempty"`
	EndedAt     time.Time          `json:"ended_at,omitempty"`
	Interaction *Interaction       `json:"interaction,omitempty"`
	Results     []ToolCallSnapshot `json:"results,omitempty"`
	Error       string             `json:"error,omitempty"`
	Edge        *InteractionEdge   `json:"edge,omitempty"`
	History     *HistoryRevision   `json:"history,omitempty"`
	MCPEvidence *MCPEvidence       `json:"mcp_evidence,omitempty"`
}

type pendingEvent struct {
	header *Rollout
	turns  int
	seq    int
	event  journalEvent
}

func (s *Store) appendEvent(ctx context.Context, pending *pendingEvent) error {
	data, err := json.Marshal(pending.event)
	if err != nil {
		return fmt.Errorf("encode rollout event: %w", err)
	}
	config, err := json.Marshal(pending.header.Config)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(pending.header.Metadata)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var journaled int
	err = tx.QueryRowContext(ctx, `SELECT journaled FROM rollouts WHERE id = ?`, pending.header.ID).Scan(&journaled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && journaled != 1 {
		return fmt.Errorf("rollout ID already contains a legacy snapshot")
	}
	var persisted string
	err = tx.QueryRowContext(ctx, `SELECT data_json FROM rollout_events WHERE rollout_id=? AND seq=?`, pending.header.ID, pending.seq).Scan(&persisted)
	if err == nil {
		if persisted != string(data) {
			return fmt.Errorf("rollout event sequence collision at %d", pending.seq)
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var last int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM rollout_events WHERE rollout_id=?`, pending.header.ID).Scan(&last); err != nil {
		return err
	}
	if pending.seq != last+1 {
		return fmt.Errorf("rollout journal expected event %d, received %d", last+1, pending.seq)
	}
	h := pending.header
	_, err = tx.ExecContext(ctx, `
		INSERT INTO rollouts(id,session_id,provider,model,cwd,started_at,ended_at,turn_count,config_json,metadata,turns_json,parent_id,edges_json,created_at,journaled,event_count)
		VALUES(?,?,?,?,?,?,?,?,?,?,'[]',?,'[]',unixepoch(),1,?)
		ON CONFLICT(id) DO UPDATE SET ended_at=excluded.ended_at,turn_count=excluded.turn_count,
			config_json=excluded.config_json,metadata=excluded.metadata,event_count=excluded.event_count
	`, h.ID, h.SessionID, h.Provider, h.Model, h.CWD, h.StartedAt.Unix(), h.EndedAt.Unix(), pending.turns, string(config), string(metadata), h.ParentID, pending.seq)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO rollout_events(rollout_id,seq,data_json) VALUES(?,?,?)
		ON CONFLICT(rollout_id,seq) DO NOTHING`, h.ID, pending.seq, string(data))
	if err != nil {
		return err
	}
	persisted = ""
	if err := tx.QueryRowContext(ctx, `SELECT data_json FROM rollout_events WHERE rollout_id=? AND seq=?`, h.ID, pending.seq).Scan(&persisted); err != nil {
		return err
	}
	if persisted != string(data) {
		return fmt.Errorf("rollout event sequence collision at %d", pending.seq)
	}
	return tx.Commit()
}

func (s *Store) loadEvents(ctx context.Context, tx *sql.Tx, r *Rollout, count int) error {
	rows, err := tx.QueryContext(ctx, `SELECT seq,data_json FROM rollout_events WHERE rollout_id=? ORDER BY seq`, r.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	positions := make(map[int]int)
	ensureTurn := func(event journalEvent) *Turn {
		position, exists := positions[event.Turn]
		if !exists {
			position = len(r.Turns)
			positions[event.Turn] = position
			r.Turns = append(r.Turns, Turn{Number: event.Turn, StartedAt: event.StartedAt})
		}
		return &r.Turns[position]
	}
	expected := 1
	for rows.Next() {
		var seq int
		var data string
		if err := rows.Scan(&seq, &data); err != nil {
			return err
		}
		if seq != expected {
			return fmt.Errorf("rollout journal missing event %d", expected)
		}
		expected++
		var event journalEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return fmt.Errorf("decode rollout event %d: %w", seq, err)
		}
		switch event.Kind {
		case "mcp_evidence":
			if event.MCPEvidence == nil {
				return fmt.Errorf("rollout event %d has no MCP evidence", seq)
			}
			r.MCPEvidence = append(r.MCPEvidence, *event.MCPEvidence)
		case "history":
			if event.History == nil {
				return fmt.Errorf("rollout event %d has no history revision", seq)
			}
			r.History = append(r.History, *event.History)
		case "begin":
			ensureTurn(event)
		case "interaction":
			if event.Interaction == nil {
				return fmt.Errorf("rollout event %d has no interaction", seq)
			}
			turn := ensureTurn(event)
			turn.Interactions = append(turn.Interactions, *event.Interaction)
			if event.Interaction.Kind == "main" {
				turn.ToolCalls = append(append([]ToolCallSnapshot{}, event.Interaction.ToolCalls...), turn.ToolCalls...)
			}
		case "results":
			turn := ensureTurn(event)
			for _, result := range event.Results {
				var resultErr error
				if result.Error != "" {
					resultErr = errors.New(result.Error)
				}
				setToolResult(&turn.ToolCalls, result.ID, result.Result, resultErr, time.Duration(result.Duration)*time.Millisecond)
				for i := range turn.Interactions {
					setToolResult(&turn.Interactions[i].ToolCalls, result.ID, result.Result, resultErr, time.Duration(result.Duration)*time.Millisecond)
				}
			}
		case "end":
			ensureTurn(event).EndedAt = event.EndedAt
		case "error":
			if event.Turn > 0 {
				ensureTurn(event).Error = event.Error
			}
		case "edge":
			if event.Edge == nil {
				return fmt.Errorf("rollout event %d has no edge", seq)
			}
			r.Edges = append(r.Edges, *event.Edge)
		case "complete":
		default:
			return fmt.Errorf("unknown rollout journal event %q", event.Kind)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if expected-1 != count {
		return fmt.Errorf("rollout journal missing event %d; expected %d events", expected, count)
	}
	sort.Slice(r.Turns, func(i, j int) bool { return r.Turns[i].Number < r.Turns[j].Number })
	return nil
}

func isSkeletonLifecycleEvent(kind string) bool {
	return kind == "begin" || kind == "end" || kind == "error" || kind == "complete"
}

func (r *Recorder) prepareBudgetedEventLocked(event *journalEvent) bool {
	if r.budget == nil || event.Kind == "complete" {
		return true
	}
	if r.budgetStopped && event.Kind != "complete" {
		return false
	}
	if r.budget.applyPerPayloadBounds(event) {
		r.markPartialLocked("exceeds_max_payload_bytes")
	}
	allowReserve := isSkeletonLifecycleEvent(event.Kind)
	encoded, err := json.Marshal(event)
	if err != nil {
		return true // let downstream encoder surface error
	}
	if r.budget.reserve(int64(len(encoded)), allowReserve) {
		return true
	}
	r.markPartialLocked("bundle_budget_exhausted")
	stripEventPayloadsForExhaustedBudget(event)
	stripped, err := json.Marshal(event)
	if err != nil {
		return false
	}
	if r.budget.reserve(int64(len(stripped)), true) {
		return true
	}
	// Hard ceiling reached even for stripped event: stop cleanly at last complete event.
	r.budgetStopped = true
	return false
}

func (r *Recorder) markPartialLocked(reason string) {
	r.partialPayloads = true
	if r.rollout.Metadata == nil {
		r.rollout.Metadata = make(map[string]string)
	}
	r.rollout.Metadata["partial_payloads"] = "true"
	if reason == "bundle_budget_exhausted" {
		r.rollout.Metadata["bundle_budget_exhausted"] = "true"
	}
}

func (r *Recorder) appendEventLocked(event journalEvent) error {
	for len(r.pending) >= MaxPendingEvents {
		space := r.pendingSpace
		r.mu.Unlock()
		<-space
		r.mu.Lock()
	}
	if !r.prepareBudgetedEventLocked(&event) {
		return r.recordErr
	}
	header, err := deepCopyRollout(r.rollout)
	if err != nil {
		r.recordErr = err
		r.logger.Error("snapshot rollout header", "error", err)
		return err
	}
	r.pending = append(r.pending, &pendingEvent{header: header, turns: r.currentTurn, seq: r.sequence + len(r.pending) + 1, event: event})
	if r.recordErr != nil {
		return r.recordErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), journalWriteTimeout)
	defer cancel()
	return r.flushLocked(ctx)
}

func (r *Recorder) flushLocked(ctx context.Context) error {
	for len(r.pending) > 0 {
		if err := r.store.appendEvent(ctx, r.pending[0]); err != nil {
			if r.recordErr == nil {
				r.logger.Error("rollout persistence failed; further model calls stopped", "id", r.rollout.ID, "error", err)
			}
			r.recordErr = fmt.Errorf("rollout persistence failed: %w", err)
			return r.recordErr
		}
		r.sequence = r.pending[0].seq
		r.pending[0] = nil
		r.pending = r.pending[1:]
		close(r.pendingSpace)
		r.pendingSpace = make(chan struct{})
	}
	r.recordErr = nil
	return nil
}

func (r *Recorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushLocked(ctx)
}

func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recordErr
}
