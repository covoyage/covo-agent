package app

import (
	"context"
	"fmt"
	"time"
)

// RebindPromptQueueSession replaces a closed agent's persistence handle without
// reloading or dropping prompts enqueued while its replacement was preparing.
func (state *RuntimeState) RebindPromptQueueSession(ctx context.Context, persister PromptQueuePersister, sessionID string) error {
	if persister == nil || sessionID == "" {
		return fmt.Errorf("prompt queue rebind requires a persister and session")
	}
	state.queueMu.Lock()
	defer state.queueMu.Unlock()
	if state.queueSessionID != sessionID {
		return fmt.Errorf("prompt queue rebind cannot change its owning session")
	}
	state.queuePersister = persister
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if state.promptQueue != nil {
		if err := persister.SavePromptQueue(ctx, sessionID, state.promptQueue.All()); err != nil {
			return fmt.Errorf("persist rebound prompt queue: %w", err)
		}
	}
	return nil
}
