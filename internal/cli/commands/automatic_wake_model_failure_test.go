package commands

import (
	"context"
	"testing"
)

func TestAutomaticModelFailureDoesNotAcknowledgePreparedInboxContext(t *testing.T) {
	s, ca, provider := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	if _, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "unconsumed evidence", origin.WakeScope); err != nil {
		t.Fatal(err)
	}
	reservation, _ := s.reserveTurn(context.Background(), true, origin)
	ctx, err := s.commitTurn(reservation)
	if err != nil {
		t.Fatal(err)
	}
	provider.fail.Store(true)
	if _, err := ca.Core().Run(ctx, "automatic handling"); err == nil {
		t.Fatal("model failure disappeared")
	}
	if err := ca.FinalizeAutomaticInbox(ctx); err == nil {
		t.Fatal("unconsumed automatic context was reported delivered")
	}
	s.finishTurn(reservation, true)
	if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 1 {
		t.Fatalf("failed model consumed prepared inbox: %d %v", count, err)
	}
}
