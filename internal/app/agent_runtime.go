package app

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/agentcore"

	"github.com/covoyage/covo-agent/internal/agent"
)

// AgentReplacement describes one completed agent lifecycle replacement.
type AgentReplacement struct {
	Agent    *agent.CovoAgent
	Core     *agentcore.Agent
	Snapshot *agentcore.StateSnapshot
}

// AgentRuntime owns the current CovoAgent and serializes lifecycle replacement.
type AgentRuntime struct {
	factory *AgentFactory
	mu      sync.Mutex
	core    atomic.Pointer[agentcore.Agent]
	agent   atomic.Pointer[agent.CovoAgent]
	prepare func(*agent.CovoAgent)
	hooks   []func(AgentReplacement)
	closed  bool
}

func NewAgentRuntime(factory *AgentFactory, initial *agent.CovoAgent) *AgentRuntime {
	runtime := &AgentRuntime{factory: factory}
	if initial != nil {
		runtime.agent.Store(initial)
		runtime.core.Store(initial.Core())
	}
	return runtime
}

func (runtime *AgentRuntime) Current() *agent.CovoAgent { return runtime.agent.Load() }
func (runtime *AgentRuntime) Core() *agentcore.Agent    { return runtime.core.Load() }

// AgentPointer and CorePointer provide compatibility for read-heavy slash handlers.
func (runtime *AgentRuntime) AgentPointer() *atomic.Pointer[agent.CovoAgent] { return &runtime.agent }
func (runtime *AgentRuntime) CorePointer() *atomic.Pointer[agentcore.Agent]  { return &runtime.core }

func (runtime *AgentRuntime) SetPrepare(prepare func(*agent.CovoAgent)) {
	runtime.mu.Lock()
	runtime.prepare = prepare
	runtime.mu.Unlock()
}

func (runtime *AgentRuntime) OnReplace(hook func(AgentReplacement)) {
	if hook == nil {
		return
	}
	runtime.mu.Lock()
	runtime.hooks = append(runtime.hooks, hook)
	runtime.mu.Unlock()
}

// Replace creates and installs an agent. When preserveState is true, the
// current core snapshot is restored into the replacement before publication.
func (runtime *AgentRuntime) Replace(request AgentRequest, preserveState bool) (AgentReplacement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return runtime.ReplaceContext(ctx, request, preserveState)
}

func (runtime *AgentRuntime) ReplaceContext(ctx context.Context, request AgentRequest, preserveState bool) (AgentReplacement, error) {
	var hooks []func(AgentReplacement)
	event, err := func() (AgentReplacement, error) {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return AgentReplacement{}, err
		}
		if runtime.closed {
			return AgentReplacement{}, fmt.Errorf("agent runtime is closed")
		}

		var snapshot *agentcore.StateSnapshot
		var sessionID string
		currentAgent := runtime.agent.Load()
		if currentAgent != nil {
			release, err := currentAgent.BeginConfigurationTransition()
			if err != nil {
				return AgentReplacement{}, err
			}
			defer release()
		}
		var baseline *agentcore.StateSnapshot
		var sessionVersion uint64
		var phaseVersion uint64
		if currentAgent != nil {
			_, phaseVersion = currentAgent.ExecutionIdentity()
		}
		if preserveState {
			if current := runtime.agent.Load(); current != nil {
				sessionID, sessionVersion = current.SessionManager().CurrentIdentity()
			}
			if current := runtime.core.Load(); current != nil {
				captured := current.State().Snapshot()
				snapshot = &captured
				base := current.State().Snapshot()
				baseline = &base
			}
		}

		replacement, err := runtime.factory.New(request)
		if err != nil {
			if currentAgent != nil {
				currentAgent.ActivateFileWriteObserver()
			}
			return AgentReplacement{}, err
		}
		if currentAgent != nil {
			currentAgent.ActivateFileWriteObserver()
		}
		discard := func() {
			replacement.SessionManager().SetCurrentSessionID("")
			replacement.Close()
			if currentAgent != nil {
				currentAgent.ActivateFileWriteObserver()
			}
		}
		published := false
		defer func() {
			if !published {
				discard()
			}
		}()
		if snapshot != nil && currentAgent != nil {
			currentAgent.RebaseOwnedSystemPrompt(replacement, snapshot)
		}
		if err := ctx.Err(); err != nil {
			return AgentReplacement{}, err
		}
		if baseline != nil {
			id, version := currentAgent.SessionManager().CurrentIdentity()
			_, currentPhase := currentAgent.ExecutionIdentity()
			if id != sessionID || version != sessionVersion || currentPhase != phaseVersion || !reflect.DeepEqual(currentAgent.Core().State().Snapshot(), *baseline) {
				return AgentReplacement{}, fmt.Errorf("model transition superseded by changed conversation or session")
			}
		}
		if sessionID != "" {
			if err := replacement.SessionManager().EnsureSessionRow(ctx, sessionID, ""); err != nil {
				return AgentReplacement{}, fmt.Errorf("preserve replacement session: %w", err)
			}
			replacement.SessionManager().SetCurrentSessionID(sessionID)
		}
		if runtime.prepare != nil {
			runtime.prepare(replacement)
		}
		newCore := replacement.Core()
		if snapshot != nil {
			newCore.State().Restore(*snapshot)
		}
		if snapshot != nil && currentAgent != nil &&
			(currentAgent.UsesTransitionBudget() || currentAgent.Mode() != replacement.Mode() || currentAgent.Config().Model != replacement.Config().Model || currentAgent.ProviderName() != replacement.ProviderName() || currentAgent.Config().ContextWindow != replacement.Config().ContextWindow) {
			prepared, err := currentAgent.PrepareModelTransition(ctx, replacement, *snapshot)
			if err != nil {
				return AgentReplacement{}, err
			}
			snapshot = &prepared
			newCore.State().Restore(prepared)
		}
		if snapshot != nil && replacement.UsesTransitionBudget() && sessionID != "" {
			id, version := currentAgent.SessionManager().CurrentIdentity()
			_, phase := currentAgent.ExecutionIdentity()
			if err := ctx.Err(); err != nil {
				return AgentReplacement{}, err
			}
			if id != sessionID || version != sessionVersion || phase != phaseVersion || !reflect.DeepEqual(currentAgent.Core().State().Snapshot(), *baseline) {
				return AgentReplacement{}, fmt.Errorf("model transition superseded before snapshot commit")
			}
			if err := replacement.SessionManager().DB().ReplaceTransitionSnapshot(ctx, sessionID, *snapshot); err != nil {
				return AgentReplacement{}, fmt.Errorf("persist model transition before publication (uncertain commits must be reconciled, not automatically retried): %w", err)
			}
		}

		replacement.ActivateFileWriteObserver()
		old := runtime.agent.Swap(replacement)
		runtime.core.Store(newCore)
		published = true
		if old != nil && old != replacement {
			if id := old.SessionManager().CurrentID(); id != "" && id == replacement.SessionManager().CurrentID() {
				old.SessionManager().SetCurrentSessionID("")
			}
			old.Close()
		}

		event := AgentReplacement{Agent: replacement, Core: newCore, Snapshot: snapshot}
		hooks = append([]func(AgentReplacement){}, runtime.hooks...)
		return event, nil
	}()
	if err != nil {
		return AgentReplacement{}, err
	}
	for _, hook := range hooks {
		hook(event)
	}
	return event, nil
}

func (runtime *AgentRuntime) Close() {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.closed = true
	runtime.core.Store(nil)
	if current := runtime.agent.Swap(nil); current != nil {
		current.Close()
	}
}
