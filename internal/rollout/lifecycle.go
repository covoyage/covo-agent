package rollout

import (
	"context"
	"log/slog"

	"github.com/covoyage/covonaut/agentcore"
)

// Hook implements agentcore.LifecycleHook and wires agent events to
// the Recorder for automatic rollout capture.
type Hook struct {
	agentcore.BaseLifecycleHook
	recorder *Recorder
	store    *Store
	logger   *slog.Logger
}

// NewHook creates a lifecycle hook that records agent events into a Rollout.
func NewHook(recorder *Recorder, store *Store, logger *slog.Logger) *Hook {
	if logger == nil {
		logger = slog.Default()
	}
	return &Hook{
		recorder: recorder,
		store:    store,
		logger:   logger,
	}
}

func (h *Hook) BeforeTurn(ctx context.Context, arc *agentcore.AgentRunContext) error {
	h.recorder.BeginTurn()
	return h.recorder.Err()
}

func (h *Hook) BeforeModelCall(context.Context, *agentcore.AgentRunContext, *agentcore.ModelCallContext) error {
	return h.recorder.Err()
}

func (h *Hook) AfterTurn(ctx context.Context, arc *agentcore.AgentRunContext, info agentcore.TurnInfo) {
	if err := h.recorder.CompleteTurn(); err != nil {
		h.logger.Error("complete rollout turn", "error", err)
	}
}

func (h *Hook) AfterToolExecution(ctx context.Context, arc *agentcore.AgentRunContext, tec *agentcore.ToolExecutionContext) {
	if tec == nil {
		return
	}
	if err := h.recorder.RecordToolResultsBatch(tec.Results); err != nil {
		h.logger.Error("persist rollout tool results", "error", err)
	}
}

func (h *Hook) AfterAgentRun(ctx context.Context, arc *agentcore.AgentRunContext, output string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalWriteTimeout)
	defer cancel()
	if err != nil {
		if recordErr := h.recorder.SetError(err); recordErr != nil {
			h.logger.Error("record rollout run error", "error", recordErr)
		}
	}
	if err := h.recorder.MarkComplete(); err != nil {
		h.logger.Error("finalize rollout", "error", err)
	}
	if flushErr := h.recorder.Flush(ctx); flushErr != nil {
		h.logger.Error("flush rollout", "error", flushErr)
		return
	}
	if h.store != nil && h.recorder.store == nil {
		r, err := h.recorder.Rollout()
		if err != nil {
			h.logger.Error("snapshot rollout", "error", err)
			return
		}
		if err := h.store.Save(ctx, r); err != nil {
			h.logger.Error("failed to save rollout",
				"id", r.ID,
				"error", err)
		} else {
			h.logger.Info("rollout saved",
				"id", r.ID,
				"turns", len(r.Turns))
		}
	}
}
