package rollout

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

// HistoryRevision replaces the suffix after Prefix messages. Revisions are
// positional: identical messages never stand in for one another's identity.
type HistoryRevision struct {
	Revision      int                 `json:"revision"`
	SessionID     string              `json:"session_id,omitempty"`
	Boundary      string              `json:"boundary"`
	Turn          int                 `json:"turn"`
	At            time.Time           `json:"at"`
	Prefix        int                 `json:"prefix"`
	Messages      []agentcore.Message `json:"messages"`
	Omitted       bool                `json:"omitted,omitempty"`
	OmittedBytes  int                 `json:"omitted_bytes,omitempty"`
	OmittedSHA256 string              `json:"omitted_sha256,omitempty"`
	OmittedReason string              `json:"omitted_reason,omitempty"`
}

// ObservedHistory reconstructs the latest observed state. Legacy traces return
// known=false; inference responses must never be treated as accepted history.
func (r *Rollout) ObservedHistory() (messages []agentcore.Message, known bool, err error) {
	session := ""
	for i, revision := range r.History {
		if revision.Omitted {
			return nil, false, fmt.Errorf("history revision %d omitted (%s)", revision.Revision, revision.OmittedReason)
		}
		if revision.Revision != i+1 || revision.Prefix < 0 || revision.Prefix > len(messages) ||
			(revision.SessionID != session && revision.Prefix != 0) {
			return nil, false, fmt.Errorf("invalid history revision %d", revision.Revision)
		}
		messages = append(messages[:revision.Prefix], revision.Messages...)
		session = revision.SessionID
		known = true
	}
	data, err := json.Marshal(messages)
	if err != nil {
		return nil, false, fmt.Errorf("encode observed history: %w", err)
	}
	var detached []agentcore.Message
	if err := json.Unmarshal(data, &detached); err != nil {
		return nil, false, err
	}
	return detached, known, nil
}

func (r *Recorder) RecordHistory(session, boundary string, messages []agentcore.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Reserve journal space before deriving a revision from the previous one.
	// Waiting releases mu, so doing this later could reorder concurrent revisions.
	for r.store != nil && len(r.pending) >= MaxPendingEvents {
		space := r.pendingSpace
		r.mu.Unlock()
		<-space
		r.mu.Lock()
	}
	hashes := make([][sha256.Size]byte, len(messages))
	prefix := 0
	for i, message := range messages {
		data, err := json.Marshal(message)
		if err != nil {
			r.recordErr = fmt.Errorf("encode observed history message %d: %w", i, err)
			r.logger.Error("rollout history recording failed", "error", r.recordErr)
			return r.recordErr
		}
		hashes[i] = sha256.Sum256(data)
		if session == r.historySession && i == prefix && i < len(r.historyHashes) && hashes[i] == r.historyHashes[i] {
			prefix++
		}
	}
	if r.historyRevision > 0 && session == r.historySession && prefix == len(messages) && prefix == len(r.historyHashes) {
		return r.recordErr
	}
	data, err := json.Marshal(messages[prefix:])
	if err != nil {
		return err
	}
	var suffix []agentcore.Message
	if err := json.Unmarshal(data, &suffix); err != nil {
		return err
	}
	revision := HistoryRevision{Revision: r.historyRevision + 1, SessionID: session, Boundary: boundary, Turn: r.currentTurn, At: time.Now(), Prefix: prefix, Messages: suffix}
	r.historyRevision = revision.Revision
	r.historySession = session
	r.historyHashes = hashes
	if r.store != nil {
		return r.appendEventLocked(journalEvent{Kind: "history", History: &revision})
	}
	ev := journalEvent{Kind: "history", History: &revision}
	if !r.prepareBudgetedEventLocked(&ev) || ev.History == nil {
		return r.recordErr
	}
	r.rollout.History = append(r.rollout.History, *ev.History)
	return r.recordErr
}
