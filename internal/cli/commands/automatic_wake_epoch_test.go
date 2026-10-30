package commands

import (
	"context"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent"
)

func TestPendingWakeCannotRebindScopeToChangedConfiguration(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	old := armWakeScope(t, s)
	ca.SetExecutionPhase(agent.PhasePlan)
	ca.SetExecutionPhase(agent.PhaseAct)
	current, _ := s.currentOrigin()
	current.WakeScope = old.WakeScope
	if reservation, _ := s.reserveTurn(context.Background(), true, current); reservation != nil {
		t.Fatal("pending wake rebound old scope to a new phase version")
	}
}

func TestNoopActSelectionDoesNotInvalidateWakeOwner(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	ca.SetExecutionPhase(agent.PhaseAct)
	reservation, _ := s.reserveTurn(context.Background(), true, origin)
	if reservation == nil {
		t.Fatal("default Act to explicit Act was treated as a policy change")
	}
	s.releaseTurn(reservation)
}
