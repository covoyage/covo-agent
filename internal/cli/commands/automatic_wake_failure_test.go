package commands

import (
	"context"
	"errors"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
	"github.com/covoyage/covonaut/agentcore"
)

func TestFailedAutomaticTurnDoesNotRetryPersistentInboxForever(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	if _, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "pending result", origin.WakeScope); err != nil {
		t.Fatal(err)
	}
	reservation, _ := s.reserveTurn(context.Background(), true, origin)
	if _, err := s.commitTurn(reservation); err != nil {
		t.Fatal(err)
	}
	if !s.finishTurn(reservation, true) {
		t.Fatal("failed automatic turn did not release its execution gate")
	}
	if next, _ := s.reserveTurn(context.Background(), true, origin); next != nil {
		t.Fatal("failed automatic work retried without explicit input")
	}
	if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 1 {
		t.Fatalf("failure discarded result: %d %v", count, err)
	}
}

func TestAutomaticInboxAcknowledgementFailureRemainsPending(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	if _, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "evidence", origin.WakeScope); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.InboxStore().DB().Exec(`CREATE TRIGGER reject_ack BEFORE UPDATE ON inbox
		WHEN new.status='drained' BEGIN SELECT RAISE(ABORT,'ack unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	reservation, _ := s.reserveTurn(context.Background(), true, origin)
	ctx, err := s.commitTurn(reservation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Core().Run(ctx, "consume result"); err != nil {
		t.Fatal(err)
	}
	finalizeErr := ca.FinalizeAutomaticInbox(ctx)
	if finalizeErr == nil {
		t.Fatal("acknowledgement failure was hidden")
	}
	s.finishTurn(reservation, true)
	if next, _ := s.reserveTurn(context.Background(), true, origin); next != nil {
		t.Fatal("ack failure started an automatic retry loop")
	}
	if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 1 {
		t.Fatalf("ack failure lost message: %d %v", count, err)
	}
}

func TestCompletionAfterStopIsSavedButNeverSteered(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	messageID, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "late", origin.WakeScope)
	if err != nil {
		t.Fatal(err)
	}
	reservation, _ := s.reserveTurn(context.Background(), true, origin)
	if _, err := s.commitTurn(reservation); err != nil {
		t.Fatal(err)
	}
	s.interruptCurrentRun()
	origin.MessageID = messageID
	s.onSubagentComplete(withWakeOrigin(origin), "child", "task", "late", nil)
	if ca.Core().SteeringPending() != 0 {
		t.Fatal("stopped generation injected steering")
	}
	if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 1 {
		t.Fatalf("late result was not preserved: %d %v", count, err)
	}
	if !errors.Is(reservation.ctx.Err(), context.Canceled) {
		t.Fatal("stop did not cancel active turn")
	}
	s.releaseTurn(reservation)
}

func TestPlanCompletionNeverSteersAnExplicitRun(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	id, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "plan result", origin.WakeScope)
	if err != nil {
		t.Fatal(err)
	}
	ca.SetExecutionPhase(agent.PhasePlan)
	ca.Core().State().SetStatus(agentcore.StatusRunning)
	origin.MessageID = id
	s.onSubagentComplete(withWakeOrigin(origin), "child", "task", "plan result", nil)
	if ca.Core().SteeringPending() != 0 || s.busy.Load() {
		t.Fatal("Plan-mode result started or steered work")
	}
}

func withWakeOrigin(origin toolssubagent.SpawnOrigin) context.Context {
	return toolssubagent.WithSpawnOrigin(context.Background(), origin)
}

func TestIdenticalOldInboxContextCannotAcknowledgeUnpersistedNewDelivery(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	deliver := func() {
		t.Helper()
		if _, err := ca.InboxStore().SendScoped(origin.SessionID, "same-child", "same evidence", origin.WakeScope); err != nil {
			t.Fatal(err)
		}
		if _, err := ca.InboxStore().DB().Exec(`UPDATE inbox SET created_at=1`); err != nil {
			t.Fatal(err)
		}
	}
	run := func() error {
		t.Helper()
		reservation, _ := s.reserveTurn(context.Background(), true, origin)
		ctx, err := s.commitTurn(reservation)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ca.Core().Run(ctx, "review evidence"); err != nil {
			t.Logf("run reported persistence failure: %v", err)
		}
		finalizeErr := ca.FinalizeAutomaticInbox(ctx)
		s.releaseTurn(reservation)
		return finalizeErr
	}
	deliver()
	if err := run(); err != nil {
		t.Fatal(err)
	}
	deliver()
	if _, err := ca.SessionManager().DB().DB().Exec(`CREATE TRIGGER reject_new_history BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'history offline'); END`); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("previous identical context was mistaken for the new persisted delivery")
	}
	if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 1 {
		t.Fatalf("unpersisted duplicate was consumed: %d %v", count, err)
	}
}
