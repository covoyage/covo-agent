package commands

import (
	"context"
	"fmt"
	"strconv"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covo-agent/internal/i18n"
	"github.com/covoyage/covo-agent/internal/security"
)

type pendingHumanCheckpoint struct {
	ch chan approval.HumanCheckpointChoice
}

func (pg *PermissionGate) HumanCheckpoint(ctx context.Context, request approval.HumanCheckpointRequest) (approval.HumanCheckpointResponse, error) {
	response := approval.HumanCheckpointResponse{RequestID: request.ID, Choice: approval.HumanCancel}
	if err := ctx.Err(); err != nil {
		return response, err
	}
	pg.requestOnce.Do(func() { pg.requestSlot = make(chan struct{}, 1) })
	select {
	case pg.requestSlot <- struct{}{}:
	case <-ctx.Done():
		return response, ctx.Err()
	}
	defer func() { <-pg.requestSlot }()
	if err := ctx.Err(); err != nil {
		return response, err
	}
	pg.mu.Lock()
	show := pg.showHumanCheckpointOverlay
	if show == nil {
		pg.mu.Unlock()
		return response, fmt.Errorf("no capable native human-checkpoint UI is available")
	}
	pending := &pendingHumanCheckpoint{ch: make(chan approval.HumanCheckpointChoice, 1)}
	pg.humanPending = pending
	pg.mu.Unlock()
	defer func() {
		pg.mu.Lock()
		if pg.humanPending == pending {
			pg.humanPending = nil
		}
		pg.mu.Unlock()
	}()
	respond := func(choice approval.HumanCheckpointChoice) {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		if pg.humanPending != pending || ctx.Err() != nil {
			return
		}
		select {
		case pending.ch <- choice:
		default:
		}
	}
	if pg.app != nil {
		pg.app.PrintSystem(fmt.Sprintf("%s\nRequest: %s\nTool: %s\nRule: %s\nCommand: %s\nArguments SHA-256: %s",
			i18n.T("approval.human_details"), request.ID, request.ToolName, strconv.Quote(request.Rule),
			strconv.Quote(security.RedactDiagnostic(request.Command)), request.ArgumentsSHA256))
	}
	dismiss := show(i18n.T("approval.human_prompt", "tool", request.ToolName, "id", request.ID), respond, func() { respond(approval.HumanCancel) })
	if dismiss != nil {
		defer dismiss()
	}
	select {
	case choice := <-pending.ch:
		if err := ctx.Err(); err != nil {
			return response, err
		}
		switch choice {
		case approval.HumanAccept, approval.HumanDecline, approval.HumanCancel:
			response.Choice = choice
			return response, nil
		default:
			return response, fmt.Errorf("invalid fresh human choice %q", choice)
		}
	case <-ctx.Done():
		return response, ctx.Err()
	}
}

func (s *interactiveSession) bindHumanCheckpoint(ca *agent.CovoAgent) {
	if ca == nil || s.permissionGate == nil {
		return
	}
	ca.SetHumanCheckpointRequester(func(ctx context.Context, request approval.HumanCheckpointRequest) (approval.HumanCheckpointResponse, error) {
		cancelled := approval.HumanCheckpointResponse{RequestID: request.ID, Choice: approval.HumanCancel}
		if s.agentRuntime == nil || s.agentRuntime.Current() != ca {
			return cancelled, fmt.Errorf("human checkpoint agent was replaced")
		}
		response, err := s.permissionGate.HumanCheckpoint(ctx, request)
		if s.agentRuntime.Current() != ca {
			return cancelled, fmt.Errorf("human checkpoint agent was replaced")
		}
		return response, err
	})
}
