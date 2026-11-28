package agent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestContextUsageSharesProjectedRequestBudgetWithoutExecution(t *testing.T) {
	ca := historyAgentFixture(t)
	ca.State().ReplaceMessages([]agentcore.Message{{Role: agentcore.RoleUser, Content: "current history"}})
	before := ca.State().Snapshot()
	request, err := ca.transitionRequest(context.Background(), before.Messages)
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := requestInputBudget(request, ca.cfg.ContextWindow)
	if err != nil {
		t.Fatal(err)
	}
	used, size, err := ca.ContextUsage(context.Background())
	if err != nil || used != want || size != ca.cfg.ContextWindow || size <= 0 || !reflect.DeepEqual(before, ca.State().Snapshot()) {
		t.Fatalf("context estimation differs from preflight or mutates history: used=%d want=%d size=%d err=%v", used, want, size, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ca.ContextUsage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled context estimation proceeded")
	}
}
