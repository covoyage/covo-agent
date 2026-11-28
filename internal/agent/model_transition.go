package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/covoyage/covo-agent/internal/agent/compression"
	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covo-agent/internal/tools/fileops"
	"github.com/covoyage/covonaut/agentcore"
)

var ErrModelTransitionSDK = errors.New("model switching requires a covonaut SDK with request-preview and strict-compaction support")

func (ca *CovoAgent) BeginConfigurationTransition() (func(), error) {
	if ca.core.State().Status() == agentcore.StatusRunning || ca.lease.Busy() {
		return nil, fmt.Errorf("agent is running; stop the current run before switching")
	}
	if err := ca.lease.begin(0); err != nil {
		return nil, err
	}
	if ca.commands != nil && ca.commands.Len() > 0 {
		ca.lease.end()
		return nil, fmt.Errorf("agent has queued work; finish or cancel it before switching")
	}
	return ca.lease.end, nil
}

func (ca *CovoAgent) BaseConfig() CovoAgentConfig { return ca.baseCfg }

func (ca *CovoAgent) ActivateFileWriteObserver() {
	if ca.afterWriteUnsubscribe != nil {
		ca.afterWriteUnsubscribe()
	}
	ca.afterWriteUnsubscribe = fileops.SetAfterWriteHook(fmt.Sprintf("agent-%p", ca), func(path, toolName, toolCallID string) {
		if ca.hunkTracker != nil {
			ca.hunkTracker.RecordAgentEdit(path, toolName, toolCallID)
		}
	})
}

func (ca *CovoAgent) UsesTransitionBudget() bool { return ca.transitionBudget.Load() }

func (ca *CovoAgent) RebaseOwnedSystemPrompt(target *CovoAgent, snapshot *agentcore.StateSnapshot) {
	if ca.cfg.SystemPrompt == "" || ca.cfg.SystemPrompt == target.cfg.SystemPrompt {
		return
	}
	for i, message := range snapshot.Messages {
		if message.Role == agentcore.RoleSystem && message.Type == agentcore.MessageTypeStandard {
			if suffix, owned := strings.CutPrefix(message.Content, ca.cfg.SystemPrompt); owned {
				snapshot.Messages[i].Content = target.cfg.SystemPrompt + suffix
				return
			}
		}
	}
}

func requestInputBudget(request *agentcore.ProviderRequest, window int64) (used, limit int64, err error) {
	if window <= 0 {
		window = 128000
	}
	reserve := window / 4
	if window%4 != 0 {
		reserve++
	}
	if reserve < 1 {
		reserve = 1
	}
	if request.MaxTokens > reserve {
		reserve = request.MaxTokens
	}
	limit = window - reserve
	for _, definition := range request.Tools {
		if _, err := json.Marshal(definition.Parameters); err != nil {
			return 0, limit, fmt.Errorf("estimate tool %q: %w", definition.Name, err)
		}
	}
	used = agentcore.EstimateMessagesTokens(request.Messages) + agentcore.EstimateToolDefinitionsTokens(request.Tools)
	return used, limit, nil
}

func (ca *CovoAgent) ContextUsage(ctx context.Context) (used, size int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	size = ca.cfg.ContextWindow
	if size <= 0 {
		return 0, 0, nil
	}
	request, err := ca.transitionRequest(ctx, ca.core.State().Messages())
	if err != nil {
		return 0, 0, err
	}
	used, _, err = requestInputBudget(request, size)
	return used, size, err
}

func (ca *CovoAgent) transitionRequest(ctx context.Context, messages []agentcore.Message) (*agentcore.ProviderRequest, error) {
	preview, ok := any(ca.core).(interface {
		PreviewModelRequest(context.Context, []agentcore.Message) (*agentcore.ProviderRequest, error)
	})
	if !ok {
		return nil, ErrModelTransitionSDK
	}
	hasSystem := false
	for _, message := range messages {
		hasSystem = hasSystem || message.Role == agentcore.RoleSystem
	}
	if !hasSystem && ca.cfg.SystemPrompt != "" {
		messages = append(append([]agentcore.Message(nil), messages...), agentcore.Message{Role: agentcore.RoleSystem, Content: ca.cfg.SystemPrompt})
	}
	request, err := preview.PreviewModelRequest(ctx, messages)
	if err != nil {
		return nil, err
	}
	call := &agentcore.ModelCallContext{Request: request}
	if err := ca.toolsetFilter.BeforeModelCall(ctx, nil, call); err != nil {
		return nil, err
	}
	if err := (&externalContextPolicyHook{ca: ca}).BeforeModelCall(ctx, nil, call); err != nil {
		return nil, err
	}
	return request, nil
}

// PrepareModelTransition works only on detached history and a private
// compressor. No summary result is installed in the old agent.
func (ca *CovoAgent) PrepareModelTransition(ctx context.Context, target *CovoAgent, snapshot agentcore.StateSnapshot) (agentcore.StateSnapshot, error) {
	ctx = WithoutAutomaticRun(ctx)
	window := target.cfg.ContextWindow
	if window <= 0 {
		window = 128000
	}
	if target.baseCfg.ModelContextLength <= 0 {
		slog.Warn("target model capacity is unspecified; using configured 128k fallback", "model", target.model, "context_window", window)
	}
	var engine *compression.EnhancedContextEngine
	for attempt := 0; attempt <= 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return snapshot, err
		}
		request, err := target.transitionRequest(ctx, snapshot.Messages)
		if err != nil {
			return snapshot, err
		}
		used, limit, err := requestInputBudget(request, window)
		if err != nil {
			return snapshot, err
		}
		if limit > 0 && used <= limit {
			target.transitionBudget.Store(true)
			return snapshot, nil
		}
		if agentcore.EstimateToolDefinitionsTokens(request.Tools) > limit {
			return snapshot, fmt.Errorf("selected target tool schemas alone exceed the input budget; reduce the tool profile or choose a larger model")
		}
		if attempt == 3 || limit <= 0 {
			return snapshot, fmt.Errorf("target context budget exceeded: estimated input %d tokens, limit %d of %d; old model preserved", used, limit, window)
		}
		if engine == nil {
			config := ca.core.Config()
			keep := config.KeepRecentTokens
			if keep <= 0 || keep > limit/4 {
				keep = max(int64(1), limit/4)
			}
			base := agentcore.NewCompressorEngine(agentcore.ContextEngineConfig{
				Model: ca.model, Provider: ca.cfg.Provider, ContextWindow: window, CompressionThreshold: 0.75,
				KeepRecentTokens: keep, ProtectFirstN: config.ProtectFirstN, StructuredCompaction: config.StructuredCompaction,
				CompressionModel: config.CompressionModel, CompressionProvider: config.CompressionProvider,
			})
			if _, ok := base.(interface {
				CompressForTransition(context.Context, []agentcore.Message, string) ([]agentcore.Message, int64, error)
			}); !ok {
				return snapshot, ErrModelTransitionSDK
			}
			engine = compression.NewEnhancedContextEngine(base)
			engine.SetCompressionSwitch(ca.compressionSwitch)
			engine.SetStateProvider(ca.carriedStateForCompaction)
			engine.SetImageAssetDir(func() string {
				id := ca.sessionMgr.CurrentID()
				if id == "" || filepath.Base(id) != id || id == "." || id == ".." {
					return ""
				}
				return filepath.Join(ca.homeDir, "session-assets", id)
			})
		}
		before := agentcore.EstimateMessagesTokens(snapshot.Messages)
		messages, cut, err := engine.CompressForTransition(ctx, snapshot.Messages, "")
		if err != nil {
			return snapshot, fmt.Errorf("model switch compaction failed; old model preserved: %w", err)
		}
		if cut <= 0 || agentcore.EstimateMessagesTokens(messages) >= before {
			return snapshot, fmt.Errorf("model switch compaction did not shrink history; old model preserved")
		}
		snapshot.Messages = messages
	}
	return snapshot, fmt.Errorf("model transition exhausted")
}

type transitionBudgetProvider struct {
	ca    *CovoAgent
	inner agentcore.Provider
}

func (p *transitionBudgetProvider) validate(ctx context.Context, request *agentcore.ProviderRequest) error {
	if !p.ca.transitionBudget.Load() || request.Model != p.ca.model {
		return nil
	}
	if kind, ok := rollout.InteractionKindFromContext(ctx); ok && kind != "main" {
		return nil
	}
	if info, ok := agentcore.RunInfoFromContext(ctx); !ok || info.Component != "model" {
		return nil
	}
	used, limit, err := requestInputBudget(request, p.ca.cfg.ContextWindow)
	if err != nil {
		return err
	}
	if used > limit {
		return fmt.Errorf("final model request exceeds switched-model input budget: estimated %d tokens, limit %d; compact history or choose a larger model", used, limit)
	}
	return nil
}
func (p *transitionBudgetProvider) Complete(ctx context.Context, request *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	if err := p.validate(ctx, request); err != nil {
		return nil, err
	}
	return p.inner.Complete(ctx, request)
}
func (p *transitionBudgetProvider) Stream(ctx context.Context, request *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	if err := p.validate(ctx, request); err != nil {
		return nil, err
	}
	return p.inner.Stream(ctx, request)
}
