package commands

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/covoyage/covonaut/agentcore"

	"github.com/covoyage/covo-agent/internal/agent"
	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/cli/commands/shared"
	sessiondb "github.com/covoyage/covo-agent/internal/session/sqlite"
)

// prepareAgent applies session-wide wiring (permission checking, YOLO mode)
// to a freshly created agent. It runs both for the initial agent and for
// every replacement produced by agentRuntime.
func (s *interactiveSession) prepareAgent(newCA *agent.CovoAgent) {
	if newCA == nil {
		return
	}
	if s.permissionGate != nil {
		newCA.SetPermissionChecker(s.permissionGate.Checker())
		s.bindHumanCheckpoint(newCA)
		s.permissionGate.YoloMode = shared.RuntimeState.SessionYolo()
	}
	mode := agent.PermissionMode(shared.RuntimeState.PermissionMode())
	if mode == "" {
		mode = agent.PermissionAsk
	}
	agent.ApplyPermissionMode(newCA.ApprovalSystem(), mode)
}

func (s *interactiveSession) requestFor(m agent.AgentMode, provider agentcore.Provider, providerName, modelName string) runtimeapp.AgentRequest {
	return runtimeapp.AgentRequest{
		Mode:          m,
		Provider:      provider,
		ProviderName:  providerName,
		Model:         modelName,
		ContextLength: shared.ResolveModelContextLength(s.cfg, providerName, modelName),
	}
}

func (s *interactiveSession) createAgent(m agent.AgentMode) *agent.CovoAgent {
	newCA, err := s.agentFactory.New(s.requestFor(m, s.llm, s.providerType, s.model))
	if err != nil {
		log.Printf("create agent: %v", err)
		return nil
	}
	s.prepareAgent(newCA)
	return newCA
}

func sideQuestionToolAllowed(name string) bool {
	return agent.SideQuestionAllowedTools[name]
}

func (s *interactiveSession) createSideAgent(m agent.AgentMode) *agent.CovoAgent {
	req := s.requestFor(m, s.llm, s.providerType, s.model)
	req.ToolNameFilter = sideQuestionToolAllowed
	newCA, err := s.agentFactory.New(req)
	if err != nil {
		log.Printf("create side agent: %v", err)
		return nil
	}
	s.prepareAgent(newCA)
	return newCA
}

func (s *interactiveSession) replaceAgent(request runtimeapp.AgentRequest, preserveState bool) (*agent.CovoAgent, error) {
	s.turnMu.Lock()
	if s.turnClosed || s.turnActive != nil || !s.busy.CompareAndSwap(false, true) {
		s.turnMu.Unlock()
		return nil, fmt.Errorf("agent is busy; stop the current run before switching")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	handle := &cancel
	s.cancelRun.Store(handle)
	s.turnMu.Unlock()
	defer func() {
		cancel()
		s.turnMu.Lock()
		s.cancelRun.CompareAndSwap(handle, nil)
		s.busy.Store(false)
		s.turnMu.Unlock()
	}()
	replacement, err := s.agentRuntime.ReplaceContext(ctx, request, preserveState)
	if err != nil {
		if errors.Is(err, sessiondb.ErrWriteOutcomeUnknown) {
			s.invalidateAutomaticWork()
		}
		loadUIBus().PrintError(err)
		return nil, err
	}
	return replacement.Agent, nil
}

func (s *interactiveSession) switchToMode(newMode agent.AgentMode) {
	_, err := s.replaceAgent(s.requestFor(newMode, s.llm, s.providerType, s.model), true)
	defer s.continueAfterModelChange()
	if err != nil {
		log.Printf("replace agent: %v", err)
		return
	}
	s.mode = newMode
	s.cfg.Mode = string(newMode)
	if err := cli.SaveConfig(s.cfg); err != nil {
		log.Printf("save config: %v", err)
	}
	if s.stickyFooter != nil {
		s.stickyFooter.SetMode(string(newMode))
	}
	if s.app != nil && s.app.Host() != nil {
		s.app.Host().RequestRender()
	}
}

func (s *interactiveSession) switchModel(newModel string) {
	_, err := s.replaceAgent(s.requestFor(s.mode, s.llm, s.providerType, newModel), true)
	defer s.continueAfterModelChange()
	if err != nil {
		log.Printf("replace agent: %v", err)
		return
	}
	s.model = newModel
	s.modelContextLen = shared.ResolveModelContextLength(s.cfg, s.providerType, newModel)
	s.cfg.Model = newModel
	if err := cli.SaveConfig(s.cfg); err != nil {
		log.Printf("save config: %v", err)
	}
	if s.app != nil {
		loadUIBus().UpdateStatusBar(s.providerType, newModel, string(s.mode))
	}
}

func (s *interactiveSession) switchProviderModel(newProvider, newModel string) error {
	if err := cli.ValidateProvider(newProvider); err != nil {
		return err
	}
	if !cli.HasProviderConfiguredFor(newProvider) {
		env := cli.ProviderAPIKeyEnv(newProvider)
		return fmt.Errorf("%s is not set", env)
	}

	newLLM, err := cli.BuildProvider(newProvider)
	if err != nil {
		return fmt.Errorf("build provider %s: %w", newProvider, err)
	}

	normalizedProvider := cli.ProviderName(newProvider)
	_, err = s.replaceAgent(s.requestFor(s.mode, newLLM, normalizedProvider, newModel), true)
	defer s.continueAfterModelChange()
	if err != nil {
		return fmt.Errorf("create agent for provider %s: %w", normalizedProvider, err)
	}
	s.providerType = normalizedProvider
	s.model = newModel
	s.cfg.Provider = s.providerType
	s.modelContextLen = shared.ResolveModelContextLength(s.cfg, s.providerType, newModel)
	s.cfg.Model = s.model
	if err := cli.SaveConfig(s.cfg); err != nil {
		log.Printf("save config: %v", err)
	}
	s.llm = newLLM
	if s.app != nil {
		loadUIBus().UpdateStatusBar(newProvider, newModel, string(s.mode))
	}
	return nil
}

func (s *interactiveSession) switchProvider(newProvider string) error {
	return s.switchProviderModel(newProvider, cli.DefaultModel(newProvider))
}

func (s *interactiveSession) continueAfterModelChange() {
	s.turnMu.Lock()
	idle := !s.busy.Load() && s.turnActive == nil && !s.turnClosed
	s.turnMu.Unlock()
	if idle {
		s.continueAfterTurn(context.Background())
	}
}
