package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	"github.com/covoyage/covo-agent/internal/fslock"
	"github.com/covoyage/covo-agent/internal/session/sqlite"
	"github.com/covoyage/covo-agent/internal/workspace"
	acplib "github.com/covoyage/covonaut/acp"
	"github.com/covoyage/covonaut/agentcore"
)

func (*covoAgentFactory) SupportsPromptContent(kind string) bool {
	return kind == "text" || kind == "image" || kind == "resource" || kind == "resource_link"
}

func (*covoAgentFactory) SupportsAdditionalDirectories() bool { return true }

func (a *covoAgentInstance) ContextUsage(ctx context.Context) (used, size int64, err error) {
	return a.runtime.Current().ContextUsage(ctx)
}

func (*covoAgentInstance) AvailableCommands() []acplib.AvailableCommand {
	return []acplib.AvailableCommand{{Name: "compact", Description: "Compact the session", InputHint: "Optional focus for the handoff summary"}}
}

func (a *covoAgentInstance) RunCommand(ctx context.Context, name, args string) error {
	if name != "compact" {
		return fmt.Errorf("unsupported ACP command /%s", name)
	}
	if !a.busy.CompareAndSwap(false, true) {
		return fmt.Errorf("ACP session is busy; stop the current operation before continuing")
	}
	defer a.busy.Store(false)
	current := a.runtime.Current()
	release, err := current.BeginConfigurationTransition()
	if err != nil {
		return err
	}
	defer release()
	return current.Core().ForceCompactWithTopic(ctx, args)
}

func resolveACPDirectories(cwd string, directories []string) ([]string, error) {
	var roots []string
	for _, directory := range directories {
		if !filepath.IsAbs(directory) {
			return nil, fmt.Errorf("ACP additional directory must be absolute: %q", directory)
		}
		var err error
		roots, _, err = workspace.AddExtraRoot(cwd, roots, directory)
		if err != nil {
			return nil, fmt.Errorf("ACP additional directory %q: %w", directory, err)
		}
	}
	return roots, nil
}

func acpModelEfforts(providerName, model string, provider agentcore.Provider) []string {
	if native, ok := provider.(interface{ SupportedThinkingEfforts(string) []string }); ok {
		return append([]string(nil), native.SupportedThinkingEfforts(model)...)
	}
	switch providerName {
	case "openai", "azure-foundry":
		model = strings.ToLower(model)
		if strings.HasPrefix(model, "gpt-5") || strings.HasPrefix(model, "o1") || strings.HasPrefix(model, "o3") || strings.HasPrefix(model, "o4") {
			return []string{"low", "medium", "high"}
		}
	}
	return nil
}

func validACPEffort(providerName, model string, provider agentcore.Provider, effort string) bool {
	return effort == "default" || slices.Contains(acpModelEfforts(providerName, model, provider), effort)
}

func (a *covoAgentInstance) AvailableEfforts() []string {
	current := a.runtime.Current()
	values := acpModelEfforts(current.ProviderName(), current.Model(), current.BaseConfig().Provider)
	if len(values) == 0 {
		return nil
	}
	return append([]string{"default"}, values...)
}

func (a *covoAgentInstance) Effort() string {
	config := a.runtime.Current().Config().Thinking
	if config == nil || config.Effort == "" {
		return "default"
	}
	return string(config.Effort)
}

func (a *covoAgentInstance) SetEffortContext(ctx context.Context, effort string) error {
	if !a.busy.CompareAndSwap(false, true) {
		return fmt.Errorf("ACP session is running; stop the current run before switching")
	}
	defer a.busy.Store(false)
	current := a.runtime.Current()
	if !slices.Contains(a.AvailableEfforts(), effort) {
		return fmt.Errorf("unsupported ACP effort %q for %s", effort, a.Model())
	}
	thinking := agentcore.CloneThinkingConfig(current.Config().Thinking)
	if thinking == nil {
		thinking = &agentcore.ThinkingConfig{}
	}
	thinking.Effort = agentcore.ThinkingEffort(effort)
	if effort == "default" {
		thinking.Effort = agentcore.ThinkingEffortDefault
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err := a.runtime.ReplaceContext(ctx, runtimeapp.AgentRequest{
		Mode: current.Mode(), Provider: current.BaseConfig().Provider, ProviderName: current.ProviderName(),
		Model: current.Model(), ContextLength: current.Config().ContextWindow, ThinkingCfg: thinking,
	}, true)
	return err
}

func (f *covoAgentFactory) ForkAgentWithOptions(ctx context.Context, sessionID, cwd, model, mode string, options json.RawMessage, snapshot agentcore.StateSnapshot) (acplib.AgentInstance, error) {
	host, _, err := parseHostOptions(options, nil)
	if err != nil {
		return nil, err
	}
	if (host.Model != "" && host.Model != model) || (host.Mode != "" && host.Mode != mode) {
		return nil, fmt.Errorf("ACP forks inherit model/mode; use session/set_config_option after forking")
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, fmt.Errorf("encode ACP fork snapshot: %w", err)
	}
	var copied agentcore.StateSnapshot
	if err := json.Unmarshal(raw, &copied); err != nil {
		return nil, fmt.Errorf("copy ACP fork snapshot: %w", err)
	}
	copied.Messages = slices.DeleteFunc(copied.Messages, func(message agentcore.Message) bool {
		return message.Name == "covo_project_context"
	})
	instance, err := f.createAgent(ctx, sessionID, cwd, model, mode, options, false)
	if err != nil {
		return nil, err
	}
	created := instance.(*covoAgentInstance)
	current := created.runtime.Current()
	if err := current.SessionManager().DB().ReplaceForkSnapshot(ctx, sessionID, copied); err != nil {
		created.Close()
		return nil, fmt.Errorf("persist ACP fork (uncertain commits require reconciliation): %w", err)
	}
	current.State().Restore(copied)
	return created, nil
}

func (f *covoAgentFactory) DeleteAgentSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("ACP session ID is required")
	}
	store, err := sqlite.NewStore(filepath.Join(f.homeDir, "sessions"))
	if err != nil {
		return fmt.Errorf("open ACP history for deletion: %w", err)
	}
	return errors.Join(store.DeleteSession(ctx, sessionID), store.Close())
}

func (f *covoAgentFactory) SaveAgentSession(ctx context.Context, sessionID string, snapshot agentcore.StateSnapshot) error {
	store, err := sqlite.NewStore(filepath.Join(f.homeDir, "sessions"))
	if err != nil {
		return fmt.Errorf("open ACP history for snapshot: %w", err)
	}
	return errors.Join(store.ReplaceACPSnapshot(ctx, sessionID, snapshot), store.Close())
}

func (s *fileSessionStore) DeleteSessionMeta(sessionID string) error {
	release, err := fslock.Acquire(s.path + ".lock")
	if err != nil {
		return err
	}
	defer release()
	all, err := s.loadAll()
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(meta acplib.SessionMeta) bool { return meta.SessionID == sessionID })
	return s.saveAll(all)
}
