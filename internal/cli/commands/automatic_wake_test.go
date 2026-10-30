package commands

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/agent"
	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
	"github.com/covoyage/covonaut/agentcore"
)

type wakeTestProvider struct {
	calls atomic.Int64
	fail  atomic.Bool
}

func (p *wakeTestProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	p.calls.Add(1)
	if p.fail.Load() {
		return nil, errors.New("fixture provider failure")
	}
	return &agentcore.ProviderResponse{Content: "done"}, nil
}
func (p *wakeTestProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	p.calls.Add(1)
	if p.fail.Load() {
		return nil, errors.New("fixture provider failure")
	}
	out := make(chan agentcore.StreamDelta, 1)
	out <- agentcore.StreamDelta{Done: true, Content: "done"}
	close(out)
	return out, nil
}

func wakeSessionFixture(t *testing.T, hooks ...agentcore.LifecycleHook) (*interactiveSession, *agent.CovoAgent, *wakeTestProvider) {
	t.Helper()
	provider := &wakeTestProvider{}
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{
		Mode: agent.ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		WorkingDir: t.TempDir(), HomeDir: t.TempDir(), ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler), LifecycleHooks: hooks,
	})
	if err != nil {
		t.Fatal(err)
	}
	ca.SessionManager().EnsureCurrentSession(context.Background(), "")
	s := &interactiveSession{agentRuntime: runtimeapp.NewAgentRuntime(nil, ca)}
	t.Cleanup(func() { s.invalidateAutomaticWork(); s.agentRuntime.Close() })
	return s, ca, provider
}

func armWakeScope(t *testing.T, s *interactiveSession) toolssubagent.SpawnOrigin {
	t.Helper()
	reservation, busy := s.reserveTurn(context.Background(), false, toolssubagent.SpawnOrigin{})
	if busy || reservation == nil {
		t.Fatal("could not reserve explicit turn")
	}
	if _, err := s.commitTurn(reservation); err != nil {
		t.Fatal(err)
	}
	origin := reservation.origin
	s.releaseTurn(reservation)
	return origin
}

func TestAutomaticWakeStopRequiresExplicitCommittedRequest(t *testing.T) {
	s, _, _ := wakeSessionFixture(t)
	old := armWakeScope(t, s)
	if s.interruptCurrentRun() {
		t.Fatal("idle stop claimed a running task")
	}
	if reservation, _ := s.reserveTurn(context.Background(), true, old); reservation != nil {
		t.Fatal("stopped generation restarted")
	}
	explicit, _ := s.reserveTurn(context.Background(), false, toolssubagent.SpawnOrigin{})
	if !s.wakeStopped {
		t.Fatal("preprocessing alone re-enabled automatic work")
	}
	s.releaseTurn(explicit)
	if reservation, _ := s.reserveTurn(context.Background(), true, old); reservation != nil {
		t.Fatal("rejected explicit preparation re-enabled wake")
	}
	explicit, _ = s.reserveTurn(context.Background(), false, toolssubagent.SpawnOrigin{})
	if _, err := s.commitTurn(explicit); err != nil {
		t.Fatal(err)
	}
	fresh := explicit.origin
	s.releaseTurn(explicit)
	if fresh.WakeScope == old.WakeScope {
		t.Fatal("explicit recovery reused stopped generation")
	}
	if reservation, _ := s.reserveTurn(context.Background(), true, old); reservation != nil {
		t.Fatal("late old child entered fresh user work")
	}
	reservation, _ := s.reserveTurn(context.Background(), true, fresh)
	if reservation == nil {
		t.Fatal("fresh generation could not wake")
	}
	s.releaseTurn(reservation)
}

func TestAutomaticWakeRechecksStopPlanSessionAndReplacementAfterPreparation(t *testing.T) {
	for _, change := range []string{"stop", "plan", "plan-and-act", "session-and-back", "replacement"} {
		t.Run(change, func(t *testing.T) {
			s, ca, _ := wakeSessionFixture(t)
			origin := armWakeScope(t, s)
			reservation, _ := s.reserveTurn(context.Background(), true, origin)
			if reservation == nil {
				t.Fatal("automatic reservation missing")
			}
			switch change {
			case "stop":
				s.interruptCurrentRun()
			case "plan":
				ca.SetExecutionPhase(agent.PhasePlan)
			case "plan-and-act":
				ca.SetExecutionPhase(agent.PhasePlan)
				ca.SetExecutionPhase(agent.PhaseAct)
			case "session-and-back":
				id := ca.SessionManager().CurrentID()
				ca.SessionManager().SetCurrentSessionID("other")
				ca.SessionManager().SetCurrentSessionID(id)
			case "replacement":
				s.agentRuntime = runtimeapp.NewAgentRuntime(nil, nil)
				t.Cleanup(ca.Close)
			}
			if _, err := s.commitTurn(reservation); err == nil {
				t.Fatal("stale automatic reservation committed")
			}
			s.releaseTurn(reservation)
		})
	}
}

func TestExplicitInputPreemptsUncommittedWakeWithoutLosingNewCancel(t *testing.T) {
	s, _, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	old, _ := s.reserveTurn(context.Background(), true, origin)
	fresh, busy := s.reserveTurn(context.Background(), false, toolssubagent.SpawnOrigin{})
	if busy || fresh == nil || old.ctx.Err() == nil {
		t.Fatal("explicit input did not preempt automatic preparation")
	}
	if s.releaseTurn(old) {
		t.Fatal("old reservation released fresh execution gate")
	}
	if !s.busy.Load() || s.cancelRun.Load() != fresh.handle {
		t.Fatal("stale cleanup cleared fresh turn state")
	}
	s.releaseTurn(fresh)
}

func TestConcurrentCompletionsReserveOnlyOneAutomaticTurn(t *testing.T) {
	s, _, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	var count atomic.Int64
	var workers sync.WaitGroup
	var winner *turnReservation
	var mu sync.Mutex
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			reservation, _ := s.reserveTurn(context.Background(), true, origin)
			if reservation != nil {
				count.Add(1)
				mu.Lock()
				winner = reservation
				mu.Unlock()
			}
		}()
	}
	workers.Wait()
	if count.Load() != 1 {
		t.Fatalf("automatic turns admitted concurrently: %d", count.Load())
	}
	s.releaseTurn(winner)
}

type wakePreparationHook struct {
	agentcore.BaseLifecycleHook
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (hook *wakePreparationHook) BeforeModelCall(context.Context, *agentcore.AgentRunContext, *agentcore.ModelCallContext) error {
	hook.once.Do(func() { close(hook.entered); <-hook.release })
	return nil
}

func TestAutomaticWakeChangesDuringModelPreparationDoNotConsumeInbox(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{true: "stop", false: "plan"}[stop], func(t *testing.T) {
			hook := &wakePreparationHook{entered: make(chan struct{}), release: make(chan struct{})}
			s, ca, provider := wakeSessionFixture(t, hook)
			origin := armWakeScope(t, s)
			if _, err := ca.InboxStore().SendScoped(origin.SessionID, "child", "pending evidence", origin.WakeScope); err != nil {
				t.Fatal(err)
			}
			reservation, _ := s.reserveTurn(context.Background(), true, origin)
			ctx, err := s.commitTurn(reservation)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := ca.Core().Run(ctx, "automatic result processing")
				ca.FinalizeAutomaticInbox(ctx)
				s.releaseTurn(reservation)
				done <- err
			}()
			select {
			case <-hook.entered:
			case <-time.After(5 * time.Second):
				close(hook.release)
				t.Fatal("model preparation did not start")
			}
			if stop {
				s.interruptCurrentRun()
			} else {
				ca.SetExecutionPhase(agent.PhasePlan)
			}
			close(hook.release)
			select {
			case err := <-done:
				if err == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, agent.ErrAutomaticRunSuperseded)) {
					t.Fatalf("late admission not rejected: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("automatic preparation did not stop")
			}
			if provider.calls.Load() != 0 {
				t.Fatal("model called after rejected wake")
			}
			if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 1 {
				t.Fatalf("rejected wake consumed inbox: %d %v", count, err)
			}
			fresh, _ := s.reserveTurn(context.Background(), false, toolssubagent.SpawnOrigin{})
			explicitCtx, err := s.commitTurn(fresh)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ca.Core().Run(explicitCtx, "explicitly review saved results"); err != nil {
				t.Fatal(err)
			}
			s.releaseTurn(fresh)
			if count, err := ca.InboxStore().Count(origin.SessionID); err != nil || count != 0 {
				t.Fatalf("explicit request did not recover saved message: %d %v", count, err)
			}
		})
	}
}

func TestAutomaticWakeAcknowledgesOnlyPersistedCurrentScope(t *testing.T) {
	s, ca, _ := wakeSessionFixture(t)
	origin := armWakeScope(t, s)
	if _, err := ca.InboxStore().SendScoped(origin.SessionID, "old", "stopped generation evidence", "old-scope"); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.InboxStore().SendScoped(origin.SessionID, "new", "current evidence", origin.WakeScope); err != nil {
		t.Fatal(err)
	}
	reservation, _ := s.reserveTurn(context.Background(), true, origin)
	ctx, err := s.commitTurn(reservation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Core().Run(ctx, "review current scope"); err != nil {
		t.Fatal(err)
	}
	ca.FinalizeAutomaticInbox(ctx)
	s.releaseTurn(reservation)
	messages, err := ca.InboxStore().Peek(origin.SessionID)
	if err != nil || len(messages) != 1 || messages[0].Message != "stopped generation evidence" {
		t.Fatalf("scope consumption wrong: %+v %v", messages, err)
	}
}
