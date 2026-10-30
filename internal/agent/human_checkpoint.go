package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covonaut/agentcore"
	"github.com/google/uuid"
)

func (ca *CovoAgent) requireHumanCheckpoint(ctx context.Context, hc *agentcore.HookContext, rule, command string) error {
	if ca.humanCheckpointRequester == nil {
		return fmt.Errorf("tool %q requires a fresh human checkpoint, but no capable human UI is available", hc.ToolName)
	}
	session, version := ca.sessionMgr.CurrentIdentity()
	_, phase := ca.ExecutionIdentity()
	core := ca.core
	digest := sha256.Sum256(hc.Arguments)
	request := approval.HumanCheckpointRequest{ID: uuid.NewString(), ToolName: hc.ToolName, Command: command,
		Arguments: append([]byte(nil), hc.Arguments...), ArgumentsSHA256: hex.EncodeToString(digest[:]), Rule: rule, SessionID: session}
	if ca.requestObserver != nil {
		end := ca.requestObserver.enter(wallApproval)
		defer func() { end(time.Now()) }()
	}
	response, err := ca.humanCheckpointRequester(ctx, request)
	if err != nil {
		return fmt.Errorf("human checkpoint failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current, currentVersion := ca.sessionMgr.CurrentIdentity()
	_, currentPhase := ca.ExecutionIdentity()
	if ca.core != core || current != session || currentVersion != version || currentPhase != phase || sha256.Sum256(hc.Arguments) != digest {
		return fmt.Errorf("human checkpoint superseded by changed execution identity or arguments")
	}
	if response.RequestID != request.ID {
		return fmt.Errorf("human checkpoint response belongs to a different request")
	}
	switch response.Choice {
	case approval.HumanAccept:
		return nil
	case approval.HumanDecline, approval.HumanCancel:
		return fmt.Errorf("human checkpoint %s; command was not dispatched; do not retry automatically", response.Choice)
	default:
		return fmt.Errorf("invalid human checkpoint choice %q; only accept, decline or cancel are allowed", response.Choice)
	}
}
