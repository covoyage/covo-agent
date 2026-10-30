package agent

import (
	"context"
	"log/slog"
	"time"

	"github.com/covoyage/covo-agent/internal/inbox"
	"github.com/covoyage/covonaut/agentcore"
)

// inboxDrainHook drains the persistent inbox at the start of each agent run
// and injects pending messages as named lower-trust user data, so the agent sees
// asynchronous notifications from sub-agents or other sessions without
// needing to call inbox_check explicitly.
//
// Implements a fork-and-forget wake-up: a background sub-agent that
// completed while the parent was idle can drop a message in the inbox; on
// the parent's next run, the message is auto-injected.
type inboxDrainHook struct {
	agentcore.BaseLifecycleHook
	ca *CovoAgent
}

func newInboxDrainHook(ca *CovoAgent) *inboxDrainHook {
	return &inboxDrainHook{ca: ca}
}

// BeforeAgentRun drains the inbox and injects any pending messages.
func (h *inboxDrainHook) BeforeAgentRun(ctx context.Context, arc *agentcore.AgentRunContext) error {
	if run, ok := automaticInboxFromContext(ctx, h.ca.core); ok {
		return run.check(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.ca.agentTools == nil {
		return nil
	}
	store := h.ca.agentTools.InboxStore()
	if store == nil {
		return nil
	}
	sessionID := h.ca.SessionManager().CurrentID()
	if sessionID == "" {
		return nil
	}
	msgs, err := store.Drain(sessionID)
	if err != nil {
		slog.Warn("inbox drain failed", "error", err)
		return nil
	}
	if len(msgs) == 0 {
		return nil
	}

	message, err := inboxContextMessage(msgs, "")
	if err != nil {
		return err
	}
	h.ca.core.State().AddMessage(message)
	return nil
}

func inboxContextMessage(messages []inbox.Message, scope string) (agentcore.Message, error) {
	type entry struct {
		ID        int64  `json:"id"`
		From      string `json:"from"`
		CreatedAt string `json:"created_at"`
		Message   string `json:"message"`
	}
	entries := make([]entry, len(messages))
	for i, message := range messages {
		entries[i] = entry{ID: message.ID, From: message.SenderSession, CreatedAt: message.CreatedAt.Format(time.RFC3339), Message: message.Message}
	}
	return NewExternalContextMessage(InboxContextName, struct {
		WakeScope string  `json:"wake_scope,omitempty"`
		Messages  []entry `json:"messages"`
	}{WakeScope: scope, Messages: entries})
}
