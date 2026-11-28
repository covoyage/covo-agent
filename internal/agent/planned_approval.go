package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	"github.com/covoyage/covo-agent/internal/tools/capability"
	"github.com/covoyage/covo-agent/internal/tools/fileops"
	"github.com/covoyage/covonaut/agentcore"
)

func (ca *CovoAgent) deferPlannedApproval(ctx context.Context, hc *agentcore.HookContext, policyAsk bool) (bool, error) {
	metadata, declared := capability.FromContext(ctx)
	if ca.plannedPermissionChecker == nil || !declared || !metadata.PlannedMutation {
		return false, nil
	}
	planner, ok := any(ca.core).(interface {
		DeferToolMutationApprovalForContext(context.Context, func(context.Context, json.RawMessage) error) error
	})
	if !ok {
		return true, fmt.Errorf("planned mutation approval requires the coordinated covonaut SDK")
	}
	args := append([]byte(nil), hc.Arguments...)
	name := hc.ToolName
	checker := ca.plannedPermissionChecker
	err := planner.DeferToolMutationApprovalForContext(ctx, func(callCtx context.Context, previews json.RawMessage) error {
		callCtx = capability.WithMetadata(callCtx, metadata)
		if policyAsk {
			callCtx = approval.WithRequiredApproval(callCtx)
		}
		if err := callCtx.Err(); err != nil {
			return err
		}
		var endWait func(time.Time)
		if ca.requestObserver != nil {
			endWait = ca.requestObserver.enter(wallApproval)
		}
		allowed := checker(callCtx, name, args, previews)
		if endWait != nil {
			endWait(time.Now())
		}
		if err := callCtx.Err(); err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("tool %q rejected by user", name)
		}
		return fileops.RevalidateMutation(callCtx)
	})
	return true, err
}
