package commands

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/cli/commands/shared"
	"github.com/covoyage/covo-agent/internal/i18n"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
	"github.com/google/uuid"
)

type turnReservation struct {
	ca        *agent.CovoAgent
	origin    toolssubagent.SpawnOrigin
	automatic bool
	committed bool
	ctx       context.Context
	cancel    context.CancelFunc
	handle    *context.CancelFunc
}

func (s *interactiveSession) currentOrigin() (toolssubagent.SpawnOrigin, *agent.CovoAgent) {
	if s.agentRuntime == nil {
		return toolssubagent.SpawnOrigin{}, nil
	}
	ca := s.agentRuntime.Current()
	if ca == nil {
		return toolssubagent.SpawnOrigin{}, nil
	}
	session, version := ca.SessionManager().CurrentIdentity()
	_, phase := ca.ExecutionIdentity()
	return toolssubagent.SpawnOrigin{Parent: ca.Core(), SessionID: session, SessionVersion: version, PhaseVersion: phase}, ca
}

func sameWakeOwner(a, b toolssubagent.SpawnOrigin) bool {
	return a.Parent == b.Parent && a.SessionID == b.SessionID && a.SessionVersion == b.SessionVersion && a.PhaseVersion == b.PhaseVersion
}

func (s *interactiveSession) wakeAllowedLocked(origin toolssubagent.SpawnOrigin) bool {
	current, ca := s.currentOrigin()
	if ca == nil {
		return false
	}
	phase, version := ca.ExecutionIdentity()
	return phase != agent.PhasePlan && version == current.PhaseVersion && !s.wakeStopped && !s.turnClosed && origin.WakeScope != "" &&
		origin.WakeScope == s.wakeScope && sameWakeOwner(s.wakeOwner, current) && sameWakeOwner(origin, current)
}

func (s *interactiveSession) reserveTurn(ctx context.Context, automatic bool, origin toolssubagent.SpawnOrigin) (*turnReservation, bool) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if !automatic && s.turnActive != nil && s.turnActive.automatic && !s.turnActive.committed {
		s.turnActive.cancel()
		s.cancelRun.CompareAndSwap(s.turnActive.handle, nil)
		s.turnActive = nil
		s.busy.Store(false)
	}
	if s.busy.Load() || s.turnActive != nil {
		return nil, true
	}
	current, ca := s.currentOrigin()
	if ca == nil || current.SessionID == "" || ctx.Err() != nil || s.turnClosed {
		return nil, false
	}
	if automatic {
		if !s.wakeAllowedLocked(origin) {
			return nil, false
		}
	} else {
		scope := s.wakeScope
		if s.wakeScope == "" || s.wakeStopped || !sameWakeOwner(s.wakeOwner, current) {
			scope = uuid.NewString()
		}
		origin = current
		origin.WakeScope = scope
	}
	if !s.busy.CompareAndSwap(false, true) {
		return nil, true
	}
	ctx, cancel := context.WithCancel(ctx)
	reservation := &turnReservation{ca: ca, origin: origin, automatic: automatic, ctx: ctx, cancel: cancel, handle: &cancel}
	s.turnActive = reservation
	s.cancelRun.Store(reservation.handle)
	return reservation, false
}

func (s *interactiveSession) validateReservationLocked(reservation *turnReservation) error {
	if s.turnActive != reservation {
		return agent.ErrAutomaticRunSuperseded
	}
	if err := reservation.ctx.Err(); err != nil {
		return err
	}
	current, ca := s.currentOrigin()
	if ca != reservation.ca || current.Parent != reservation.origin.Parent ||
		current.SessionID != reservation.origin.SessionID || current.SessionVersion != reservation.origin.SessionVersion {
		return agent.ErrAutomaticRunSuperseded
	}
	if reservation.automatic && !s.wakeAllowedLocked(reservation.origin) {
		return agent.ErrAutomaticRunSuperseded
	}
	return nil
}

func (s *interactiveSession) commitTurn(reservation *turnReservation) (context.Context, error) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if err := s.validateReservationLocked(reservation); err != nil {
		return nil, err
	}
	if !reservation.automatic {
		_, reservation.origin.PhaseVersion = reservation.ca.ExecutionIdentity()
		if !sameWakeOwner(s.wakeOwner, reservation.origin) && reservation.origin.WakeScope == s.wakeScope {
			reservation.origin.WakeScope = uuid.NewString()
		}
		s.wakeScope = reservation.origin.WakeScope
		s.wakeStopped = false
		s.wakeOwner = reservation.origin
	}
	reservation.committed = true
	ctx := toolssubagent.WithSpawnOrigin(reservation.ctx, reservation.origin)
	if reservation.automatic {
		ctx = agent.WithAutomaticRun(ctx, reservation.origin.Parent, reservation.origin.SessionID, reservation.origin.WakeScope, func() error {
			s.turnMu.Lock()
			defer s.turnMu.Unlock()
			return s.validateReservationLocked(reservation)
		})
	}
	return ctx, nil
}

func (s *interactiveSession) releaseTurn(reservation *turnReservation) bool {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	reservation.cancel()
	if s.turnActive != reservation {
		return false
	}
	s.cancelRun.CompareAndSwap(reservation.handle, nil)
	s.turnActive = nil
	s.busy.Store(false)
	return true
}

func (s *interactiveSession) finishTurn(reservation *turnReservation, failed bool) bool {
	s.turnMu.Lock()
	paused := false
	if reservation.automatic && s.turnActive == reservation && failed {
		paused = !s.wakeStopped
		s.wakeStopped = true
	}
	s.turnMu.Unlock()
	released := s.releaseTurn(reservation)
	if paused {
		loadUIBus().PrintSystem(i18n.T("system.subagent_auto_paused"))
	}
	return released
}

func (s *interactiveSession) continueAfterTurn(ctx context.Context) {
	s.turnMu.Lock()
	closed := s.turnClosed
	s.turnMu.Unlock()
	if closed {
		return
	}
	if queued := shared.RuntimeState.TakePendingInput(); queued != "" {
		if s.app != nil {
			loadUIBus().PrintSystem(i18n.T("system.processing_queued", "text", shared.Truncate(queued, 60)))
		}
		s.submitPrompt(agent.WithoutAutomaticRun(context.WithoutCancel(ctx)), queued)
		return
	}
	s.turnMu.Lock()
	origin, ca := s.currentOrigin()
	origin.WakeScope = s.wakeScope
	allowed := s.turnActive == nil && !s.busy.Load() && s.wakeAllowedLocked(origin)
	s.turnMu.Unlock()
	if !allowed || ca == nil || ca.InboxStore() == nil {
		return
	}
	peekCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	messages, err := ca.InboxStore().PeekScope(peekCtx, origin.SessionID, origin.WakeScope)
	if err != nil {
		log.Printf("check pending automatic messages: %v", err)
		return
	}
	if len(messages) > 0 {
		s.submitAutomaticPrompt(origin)
	}
}

func (s *interactiveSession) invalidateAutomaticWork() {
	s.turnMu.Lock()
	s.wakeStopped = true
	if active := s.turnActive; active != nil && active.automatic {
		active.cancel()
		if !active.committed {
			s.cancelRun.CompareAndSwap(active.handle, nil)
			s.turnActive = nil
			s.busy.Store(false)
		}
	}
	s.turnMu.Unlock()
}

func (s *interactiveSession) submitAutomaticPrompt(origin toolssubagent.SpawnOrigin) {
	s.submitPromptWithOrigin(context.Background(), i18n.T("system.subagent_wake_prompt"), &origin)
}

func reportWakeAdmission(err error) {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, agent.ErrAutomaticRunSuperseded) {
		log.Printf("automatic wake admission: %v", err)
	}
}
