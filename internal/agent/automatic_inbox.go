package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

var ErrAutomaticRunSuperseded = errors.New("automatic run is no longer admitted")

type automaticInboxKey struct{}

type automaticInboxRun struct {
	core            *agentcore.Agent
	scope           string
	session         string
	validate        func() error
	mu              sync.Mutex
	note            *agentcore.Message
	ids             []int64
	delivered       bool
	acknowledged    bool
	finalized       bool
	finalizationErr error
}

func WithAutomaticRun(ctx context.Context, core *agentcore.Agent, session, scope string, validate func() error) context.Context {
	return context.WithValue(ctx, automaticInboxKey{}, &automaticInboxRun{core: core, session: session, scope: scope, validate: validate})
}

func WithoutAutomaticRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, automaticInboxKey{}, (*automaticInboxRun)(nil))
}

func automaticInboxFromContext(ctx context.Context, core *agentcore.Agent) (*automaticInboxRun, bool) {
	run, ok := ctx.Value(automaticInboxKey{}).(*automaticInboxRun)
	return run, ok && run != nil && run.core == core
}

func (run *automaticInboxRun) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if run.scope == "" || run.session == "" || run.validate == nil {
		return ErrAutomaticRunSuperseded
	}
	return run.validate()
}

type automaticInboxHook struct {
	agentcore.BaseLifecycleHook
	ca *CovoAgent
}

func (hook *automaticInboxHook) BeforeModelCall(ctx context.Context, _ *agentcore.AgentRunContext, call *agentcore.ModelCallContext) error {
	run, ok := automaticInboxFromContext(ctx, hook.ca.core)
	if !ok {
		return nil
	}
	if err := run.check(ctx); err != nil {
		return err
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.delivered {
		return nil
	}
	store := hook.ca.InboxStore()
	if store == nil {
		return fmt.Errorf("automatic run inbox is unavailable")
	}
	messages, err := store.PeekScope(ctx, run.session, run.scope)
	if err != nil {
		return err
	}
	if len(messages) == 0 {
		return fmt.Errorf("%w: no pending messages in wake scope", ErrAutomaticRunSuperseded)
	}
	if err := run.check(ctx); err != nil {
		return err
	}
	run.ids = make([]int64, len(messages))
	for i, message := range messages {
		run.ids[i] = message.ID
	}
	message, err := inboxContextMessage(messages, run.scope)
	if err != nil {
		return err
	}
	run.note = &message
	call.Request.Messages = append(call.Request.Messages, message)
	return nil
}

func (hook *automaticInboxHook) AfterModelCall(ctx context.Context, _ *agentcore.AgentRunContext, call *agentcore.ModelCallContext) {
	run, ok := automaticInboxFromContext(ctx, hook.ca.core)
	if !ok || call.Err != nil || call.Response == nil || run.check(ctx) != nil {
		return
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.delivered || run.note == nil {
		return
	}
	for _, message := range call.Request.Messages {
		if sameExternalContext(message, *run.note) {
			hook.ca.core.State().AddMessage(message)
			run.delivered = true
			return
		}
	}
}

func (hook *automaticInboxHook) AfterAgentRun(ctx context.Context, _ *agentcore.AgentRunContext, _ string, _ error) {
	if err := hook.ca.FinalizeAutomaticInbox(ctx); err != nil {
		slog.Error("finalize automatic inbox delivery", "error", err)
	}
}

// FinalizeAutomaticInbox also handles startup-hook rejection, for which the
// underlying core does not invoke AfterAgentRun.
func (ca *CovoAgent) FinalizeAutomaticInbox(ctx context.Context) (err error) {
	run, ok := automaticInboxFromContext(ctx, ca.core)
	if !ok {
		return nil
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.finalized {
		return run.finalizationErr
	}
	defer func() { run.finalized = true; run.finalizationErr = err }()
	if !run.delivered {
		if run.note != nil {
			return fmt.Errorf("automatic inbox context was not consumed; messages remain pending")
		}
		return nil
	}
	if run.acknowledged {
		return nil
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	snapshot, err := ca.sessionMgr.LoadSession(persistCtx, run.session)
	if err != nil {
		return fmt.Errorf("check automatic inbox persistence: %w", err)
	}
	persisted := false
	for _, message := range snapshot.Messages {
		persisted = persisted || (run.note != nil && sameExternalContext(message, *run.note))
	}
	if !persisted {
		return fmt.Errorf("automatic inbox delivery was not persisted; messages remain pending")
	}
	if err := ca.InboxStore().Acknowledge(persistCtx, run.session, run.ids); err != nil {
		return fmt.Errorf("acknowledge automatic inbox delivery: %w", err)
	}
	run.acknowledged = true
	return nil
}
