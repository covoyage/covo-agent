package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/lifecycle"
	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covo-agent/internal/security"
	"github.com/covoyage/covo-agent/internal/telemetry"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
	"github.com/covoyage/covonaut/agentcore"
	"github.com/google/uuid"
)

type requestObserver struct {
	agentcore.BaseLifecycleHook
	mu        sync.Mutex
	registry  *lifecycle.Registry
	logger    *slog.Logger
	agentID   string
	provider  string
	sessionID func() string
	runID     string
	session   string
	turn      int
	attempt   int
	callID    string
	runClock  *wallClock
	turnClock *wallClock
	toolsEnd  func(time.Time)
	lastRun   lifecycle.TimingEvent
	lastTurn  lifecycle.TimingEvent
}

func newRequestObserver(registry *lifecycle.Registry, logger *slog.Logger, provider string, sessionID func() string) *requestObserver {
	if registry == nil {
		registry = lifecycle.Global()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &requestObserver{registry: registry, logger: logger, agentID: uuid.NewString(), provider: provider, sessionID: sessionID}
}

func requestStatus(ctx context.Context, err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return "cancelled"
	}
	if err != nil {
		return "failed"
	}
	return "completed"
}

func (o *requestObserver) configure(provider string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.provider = provider
}

func (o *requestObserver) BeforeAgentRun(ctx context.Context, _ *agentcore.AgentRunContext) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.runID = uuid.NewString()
	if info, ok := agentcore.RunInfoFromContext(ctx); ok && info.Component == "agent" && info.RunID != "" {
		o.runID = info.RunID
	}
	o.session = ""
	if o.sessionID != nil {
		o.session = o.sessionID()
	}
	o.turn, o.attempt, o.callID = 0, 0, ""
	o.runClock = newWallClock(time.Now())
	o.turnClock, o.toolsEnd = nil, nil
	return nil
}

func (o *requestObserver) BeforeTurn(ctx context.Context, arc *agentcore.AgentRunContext) error {
	o.finishTiming(ctx, "turn", "incomplete")
	o.mu.Lock()
	defer o.mu.Unlock()
	o.turn = int(arc.Turn)
	o.attempt = 0
	o.callID = uuid.NewString()
	o.turnClock = newWallClock(time.Now())
	return nil
}

func (o *requestObserver) enter(category wallCategory) func(time.Time) {
	o.mu.Lock()
	run, turn := o.runClock, o.turnClock
	o.mu.Unlock()
	return enterClocks(run, turn, category)
}

func enterClocks(run, turn *wallClock, category wallCategory) func(time.Time) {
	at := time.Now()
	var endRun, endTurn func(time.Time)
	if run != nil {
		endRun = run.enter(category, at)
	}
	if turn != nil {
		endTurn = turn.enter(category, at)
	}
	return func(at time.Time) {
		if endRun != nil {
			endRun(at)
		}
		if endTurn != nil {
			endTurn(at)
		}
	}
}

func (o *requestObserver) BeforeToolExecution(context.Context, *agentcore.AgentRunContext, *agentcore.ToolExecutionContext) error {
	end := o.enter(wallTools)
	o.mu.Lock()
	o.toolsEnd = end
	o.mu.Unlock()
	return nil
}

func (o *requestObserver) AfterToolExecution(context.Context, *agentcore.AgentRunContext, *agentcore.ToolExecutionContext) {
	o.mu.Lock()
	end := o.toolsEnd
	o.toolsEnd = nil
	o.mu.Unlock()
	if end != nil {
		end(time.Now())
	}
}

func (o *requestObserver) publishTiming(ctx context.Context, event lifecycle.TimingEvent) {
	o.registry.ObserveTiming(event)
	telemetry.MetricsRecorder().RecordWallTiming(ctx, event)
	o.logger.DebugContext(ctx, "exclusive wall time", "scope", event.Scope, "run_id", event.RunID, "turn", event.Turn,
		"status", event.Status, "total", event.Total, "model", event.Model, "auxiliary", event.Auxiliary,
		"approval", event.Approval, "tools", event.Tools, "overhead", event.Overhead)
}

func (o *requestObserver) finishTiming(ctx context.Context, scope, status string) {
	o.mu.Lock()
	clock := o.turnClock
	if scope == "run" {
		clock = o.runClock
	}
	if clock == nil {
		o.mu.Unlock()
		return
	}
	event := clock.finish(time.Now())
	event.Scope, event.Status = scope, status
	event.RunID, event.SessionID, event.AgentID, event.Turn = o.runID, o.session, o.agentID, o.turn
	if scope == "run" {
		o.lastRun = event
		o.runClock = nil
		o.runID, o.session = "", ""
		o.turn, o.attempt, o.callID = 0, 0, ""
	} else {
		o.lastTurn = event
		o.turnClock = nil
	}
	o.mu.Unlock()
	o.publishTiming(ctx, event)
}

func (o *requestObserver) AfterTurn(ctx context.Context, _ *agentcore.AgentRunContext, _ agentcore.TurnInfo) {
	o.finishTiming(ctx, "turn", "completed")
}

func (o *requestObserver) AfterAgentRun(ctx context.Context, _ *agentcore.AgentRunContext, _ string, err error) {
	status := requestStatus(ctx, err)
	o.AfterToolExecution(ctx, nil, nil)
	o.finishTiming(ctx, "turn", status)
	o.finishTiming(ctx, "run", status)
}

func (o *requestObserver) begin(ctx context.Context, req *agentcore.ProviderRequest, streaming bool, provider string) (lifecycle.ModelRequestEvent, func(time.Time)) {
	kind, ok := rollout.InteractionKindFromContext(ctx)
	if !ok {
		info, _ := agentcore.RunInfoFromContext(ctx)
		kind = "auxiliary"
		if info.Component == "model" {
			kind = "main"
		}
	}
	o.mu.Lock()
	event := lifecycle.ModelRequestEvent{
		Phase: lifecycle.PreModelRequest, InvocationID: uuid.NewString(),
		RunID: o.runID, SessionID: o.session, AgentID: o.agentID, Turn: o.turn,
		Provider: o.provider, Model: req.Model, Kind: kind, Streaming: streaming, At: time.Now(), Attempt: 1,
	}
	if kind == "main" && o.turnClock != nil {
		o.attempt++
		event.Attempt, event.CallID = o.attempt, o.callID
	} else {
		event.CallID = event.InvocationID
	}
	runClock, turnClock := o.runClock, o.turnClock
	o.mu.Unlock()
	if provider != "" {
		event.Provider = provider
	}
	event.SubagentID = toolssubagent.SubagentViewRefFromContext(ctx)
	if info, ok := agentcore.RunInfoFromContext(ctx); ok {
		event.ComponentRunID, event.ParentComponentRunID = info.RunID, info.ParentRunID
	}
	o.registry.ObserveModelRequest(event)
	category := wallAuxiliary
	if event.Kind == "main" {
		category = wallModel
	}
	return event, enterClocks(runClock, turnClock, category)
}

func (o *requestObserver) end(ctx context.Context, event lifecycle.ModelRequestEvent, started time.Time, usage *agentcore.TokenUsage, err error) {
	event.Phase, event.At = lifecycle.PostModelRequest, time.Now()
	event.Duration = event.At.Sub(started)
	event.Status = requestStatus(ctx, err)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		event.Error = security.ErrorSummary(err)
	}
	if usage != nil {
		event.HasUsage = true
		event.PromptTokens, event.CompletionTokens, event.TotalTokens = usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens
	}
	o.registry.ObserveModelRequest(event)
}

type observedProvider struct {
	inner    agentcore.Provider
	observer *requestObserver
	provider string
}

func (o *requestObserver) wrap(inner agentcore.Provider) agentcore.Provider {
	return &observedProvider{inner: inner, observer: o}
}

func (p *observedProvider) Complete(ctx context.Context, req *agentcore.ProviderRequest) (response *agentcore.ProviderResponse, err error) {
	event, end := p.observer.begin(ctx, req, false, p.provider)
	started := time.Now()
	returned := false
	defer func() {
		end(time.Now())
		var usage *agentcore.TokenUsage
		if response != nil {
			copy := response.Usage
			usage = &copy
		}
		observedErr := err
		if !returned {
			observedErr = errors.New("provider execution panicked")
		}
		p.observer.end(ctx, event, started, usage, observedErr)
	}()
	response, err = p.inner.Complete(ctx, req)
	returned = true
	return response, err
}

func (p *observedProvider) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	event, end := p.observer.begin(ctx, req, true, p.provider)
	started := time.Now()
	startupReturned := false
	defer func() {
		if !startupReturned {
			end(time.Now())
			p.observer.end(ctx, event, started, nil, errors.New("provider stream startup panicked"))
		}
	}()
	stream, err := p.inner.Stream(ctx, req)
	startupReturned = true
	if err != nil {
		end(time.Now())
		p.observer.end(ctx, event, started, nil, err)
		return stream, err
	}
	out := make(chan agentcore.StreamDelta)
	go func() {
		defer close(out)
		var usage *agentcore.TokenUsage
		var terminalErr error
		for {
			var delta agentcore.StreamDelta
			var ok bool
			select {
			case <-ctx.Done():
				terminalErr = ctx.Err()
				end(time.Now())
				p.observer.end(ctx, event, started, usage, terminalErr)
				return
			case delta, ok = <-stream:
			}
			if !ok {
				end(time.Now())
				p.observer.end(ctx, event, started, usage, terminalErr)
				return
			}
			if delta.Usage != nil {
				if usage == nil {
					usage = &agentcore.TokenUsage{}
				}
				usage.Merge(*delta.Usage)
			}
			if delta.Err != nil {
				terminalErr = delta.Err
			}
			if delta.Err != nil {
				end(time.Now())
				p.observer.end(ctx, event, started, usage, terminalErr)
				select {
				case out <- delta:
				case <-ctx.Done():
				}
				return
			}
			select {
			case out <- delta:
			case <-ctx.Done():
				end(time.Now())
				p.observer.end(ctx, event, started, usage, ctx.Err())
				return
			}
		}
	}()
	return out, nil
}

// Core skips AfterAgentRun when an earlier lifecycle hook rejects startup.
// Finalize at the CovoAgent call boundary as well, without changing its outcome.
func (ca *CovoAgent) runObservedCore(ctx context.Context, input string) (output string, err error) {
	returned := false
	defer func() {
		if historyErr := ca.CaptureObservedHistory("run_return"); historyErr != nil {
			err = errors.Join(err, historyErr)
		}
		if ca.requestObserver != nil {
			observedErr := err
			if !returned {
				observedErr = errors.New("agent execution did not return")
			}
			ca.requestObserver.AfterAgentRun(ctx, nil, output, observedErr)
		}
	}()
	if message, ok := ctx.Value(promptMessageKey{}).(agentcore.Message); ok {
		core, supported := any(ca.core).(interface {
			RunWithMessage(context.Context, agentcore.Message) (string, error)
		})
		if !supported {
			return "", fmt.Errorf("rich prompts require the coordinated covonaut ACP SDK")
		}
		output, err = core.RunWithMessage(ctx, message)
	} else {
		output, err = ca.core.Run(ctx, input)
	}
	returned = true
	return output, err
}
