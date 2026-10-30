package agent

import (
	"context"
	"log/slog"

	"github.com/covoyage/covonaut/agentcore"
)

type acceptedHistoryHook struct {
	agentcore.BaseLifecycleHook
	ca *CovoAgent
}

func (ca *CovoAgent) CaptureObservedHistory(boundary string) error {
	if ca.rolloutRecorder == nil || ca.core == nil {
		return nil
	}
	return ca.rolloutRecorder.RecordHistory(ca.sessionMgr.CurrentID(), boundary, ca.core.State().Messages())
}

func (h *acceptedHistoryHook) capture(arc *agentcore.AgentRunContext, boundary string) error {
	if arc != nil && arc.Agent != h.ca.core {
		slog.Debug("skip history observation from superseded agent", "boundary", boundary)
		return nil
	}
	return h.ca.CaptureObservedHistory(boundary)
}

func (h *acceptedHistoryHook) observe(arc *agentcore.AgentRunContext, boundary string) {
	if err := h.capture(arc, boundary); err != nil {
		slog.Error("record observed conversation history", "boundary", boundary, "error", err)
	}
}

func (h *acceptedHistoryHook) BeforeAgentRun(_ context.Context, arc *agentcore.AgentRunContext) error {
	return h.capture(arc, "run_start")
}
func (h *acceptedHistoryHook) BeforeTurn(_ context.Context, arc *agentcore.AgentRunContext) error {
	return h.capture(arc, "turn_start")
}
func (h *acceptedHistoryHook) BeforeModelCall(_ context.Context, arc *agentcore.AgentRunContext, _ *agentcore.ModelCallContext) error {
	return h.capture(arc, "before_model")
}
func (h *acceptedHistoryHook) AfterTurn(_ context.Context, arc *agentcore.AgentRunContext, _ agentcore.TurnInfo) {
	h.observe(arc, "turn_end")
}
func (h *acceptedHistoryHook) AfterAgentRun(_ context.Context, arc *agentcore.AgentRunContext, _ string, _ error) {
	h.observe(arc, "run_end")
}
func (h *acceptedHistoryHook) AfterMessagePersist(_ context.Context, arc *agentcore.AgentRunContext, message agentcore.Message) {
	if message.Role == agentcore.RoleUser && !isExternalContextMessage(message) && h.ca.trajectory != nil {
		h.ca.trajectory.RecordUser(RedactSensitiveTextForce(message.Content))
	}
	h.observe(arc, "message_added")
}
