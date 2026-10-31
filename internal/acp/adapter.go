package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	acplib "github.com/covoyage/covonaut/acp"
	"github.com/covoyage/covonaut/agentcore"

	"github.com/covoyage/covo-agent/internal/agent"
	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/cli/commands/shared"
)

type covoAgentInstance struct {
	runtime    *runtimeapp.AgentRuntime
	config     *cli.Config
	busy       atomic.Bool
	mu         sync.Mutex
	permission func(context.Context, string, []byte) bool
	fileSystem acplib.ACPFileSystem
}

func (a *covoAgentInstance) Run(ctx context.Context, input string) (string, error) {
	if !a.busy.CompareAndSwap(false, true) {
		return "", fmt.Errorf("ACP session is busy; stop the current operation before continuing")
	}
	defer a.busy.Store(false)
	return a.runtime.Current().Run(ctx, input)
}

func (a *covoAgentInstance) Core() *agentcore.Agent {
	return a.runtime.Core()
}

func (a *covoAgentInstance) Close() { a.runtime.Close() }

func (a *covoAgentInstance) Model() string {
	return a.runtime.Current().Config().Model
}

func (a *covoAgentInstance) Mode() string {
	return string(a.runtime.Current().Mode())
}

func (a *covoAgentInstance) Rebuild(mode, model string) error {
	return a.RebuildContext(context.Background(), mode, model)
}

func (a *covoAgentInstance) RebuildContext(ctx context.Context, mode, model string) error {
	if !a.busy.CompareAndSwap(false, true) {
		return fmt.Errorf("ACP session is running; stop the current run before switching")
	}
	defer a.busy.Store(false)
	agentMode, err := agent.RequireMode(mode)
	if err != nil {
		return err
	}
	current := a.runtime.Current()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err = a.runtime.ReplaceContext(ctx, runtimeapp.AgentRequest{Mode: agentMode, Provider: current.BaseConfig().Provider, ProviderName: current.ProviderName(), Model: model,
		ContextLength: shared.ResolveModelContextLength(a.config, current.ProviderName(), model)}, true)
	return err
}

// SetPermissionRequester implements acplib.PermissionAware: it bridges the
// agent's dangerous-tool permission gate to the ACP client. The ACP requester
// receives (toolCallID, name, rawInput); covo-agent's checker only has
// (ctx, name, args), so toolCallID is passed empty.
func (a *covoAgentInstance) SetPermissionRequester(fn func(toolCallID, name string, rawInput any) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.permission = func(ctx context.Context, toolName string, args []byte) bool {
		return fn("", toolName, json.RawMessage(args))
	}
	a.runtime.Current().SetPermissionChecker(a.permission)
}

// SetFileSystem implements acplib.FileSystemAware: it routes the agent's file
// read/write tools through the editor's filesystem (seeing unsaved buffers).
func (a *covoAgentInstance) SetFileSystem(fs acplib.ACPFileSystem) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fileSystem = fs
	a.runtime.Current().SetFileBackend(fs)
}

func newCovoAgentInstance(ca *agent.CovoAgent, config *cli.Config) *covoAgentInstance {
	instance := &covoAgentInstance{config: config}
	instance.runtime = runtimeapp.NewAgentRuntime(runtimeapp.NewAgentFactory(ca.BaseConfig(), nil), ca)
	instance.runtime.SetPrepare(func(candidate *agent.CovoAgent) {
		instance.mu.Lock()
		defer instance.mu.Unlock()
		if instance.permission != nil {
			candidate.SetPermissionChecker(instance.permission)
		}
		if instance.fileSystem != nil {
			candidate.SetFileBackend(instance.fileSystem)
		}
	})
	return instance
}

type covoAgentFactory struct {
	homeDir string
	logger  *slog.Logger
}

func newCovoAgentFactory(homeDir string, logger *slog.Logger) *covoAgentFactory {
	return &covoAgentFactory{homeDir: homeDir, logger: logger}
}

func (f *covoAgentFactory) CreateAgent(ctx context.Context, sessionID, cwd, model, mode string) (acplib.AgentInstance, error) {
	if err := cli.LoadDotEnv(); err != nil {
		f.logger.Warn("load .env", "err", err)
	}
	cfg, err := cli.LoadHostedConfig(cwd)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	shared.RegisterCustomModes(cfg)

	providerType := cli.ResolveProvider(cfg)
	if model == "" {
		model = cli.ResolveModel(cfg)
	}
	if mode == "" {
		mode = cli.ResolveMode(cfg)
	}

	llm, err := cli.BuildProvider(providerType)
	if err != nil {
		return nil, fmt.Errorf("create LLM provider: %w", err)
	}

	agentMode, err := agent.RequireMode(mode)
	if err != nil {
		return nil, err
	}

	skillCfgGet, skillCfgSet := shared.SkillConfigFns(cfg)
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{
		Mode:                     agentMode,
		Provider:                 llm,
		ProviderName:             providerType,
		Model:                    model,
		ModelContextLength:       shared.ResolveModelContextLength(cfg, providerType, model),
		WorkingDir:               cwd,
		HomeDir:                  f.homeDir,
		Logger:                   f.logger,
		Auxiliary:                convertAuxiliary(cfg),
		AuxiliaryProviderBuilder: cli.ResolveAuxiliaryProviderBuilder(),
		SkillConfigGet:           skillCfgGet,
		SkillConfigSet:           skillCfgSet,
		LeanTools:                shared.LeanToolsEnabledFor(cfg, string(agentMode)),
		Surface:                  agent.SurfaceACP,
		MCPServers:               shared.MCPAgentConfig(cfg),
	})
	if err != nil {
		return nil, fmt.Errorf("create agent: %w", err)
	}
	if sessionID != "" {
		exists, err := ca.SessionManager().Store().Has(ctx, sessionID)
		if err != nil {
			ca.Close()
			return nil, fmt.Errorf("check ACP session history: %w", err)
		}
		if err := ca.SessionManager().EnsureSessionRow(ctx, sessionID, cwd); err != nil {
			ca.Close()
			return nil, err
		}
		ca.SessionManager().SetCurrentSessionID(sessionID)
		if exists {
			snapshot, err := ca.SessionManager().LoadSession(ctx, sessionID)
			if err != nil {
				ca.Close()
				return nil, fmt.Errorf("restore ACP session history: %w", err)
			}
			ca.State().Restore(snapshot)
		}
	}

	return newCovoAgentInstance(ca, cfg), nil
}

func (f *covoAgentFactory) DefaultModel() string {
	cfg, err := cli.LoadHostedConfig("")
	if err != nil {
		return "openrouter/owl-alpha"
	}
	return cli.ResolveModel(cfg)
}

func (f *covoAgentFactory) DefaultMode() string {
	cfg, err := cli.LoadHostedConfig("")
	if err != nil {
		return "general"
	}
	return cli.ResolveMode(cfg)
}

func (f *covoAgentFactory) AvailableModes() []acplib.SessionMode {
	if cfg, err := cli.LoadHostedConfig(""); err == nil {
		shared.RegisterCustomModes(cfg)
	}
	modes := []acplib.SessionMode{
		{ID: "general", Name: "General", Description: "General-purpose assistant"},
		{ID: "code", Name: "Code", Description: "Coding-focused assistant"},
		{ID: "cyber", Name: "Cyber", Description: "In-scope recon and verification"},
	}
	for _, def := range agent.ListCustomModes() {
		if def == nil || def.Name == "" {
			continue
		}
		desc := def.Description
		if desc == "" {
			desc = "Custom agent mode"
		}
		modes = append(modes, acplib.SessionMode{
			ID:          def.Name,
			Name:        def.Name,
			Description: desc,
		})
	}
	return modes
}

type covoAuthProvider struct{}

func (p *covoAuthProvider) AuthMethods() []any {
	methods := []any{}

	if cli.HasProviderConfigured() {
		cfg, _ := cli.LoadHostedConfig("")
		if cfg != nil {
			provider := cli.ResolveProvider(cfg)
			methods = append(methods, acplib.AuthMethodAgent{
				ID:          provider,
				Name:        fmt.Sprintf("%s runtime credentials", provider),
				Description: fmt.Sprintf("Authenticate using configured %s credentials.", provider),
			})
		}
	}

	methods = append(methods, acplib.TerminalAuthMethod{
		ID:          "covo-setup",
		Name:        "Configure covo-agent provider",
		Description: "Run covo-agent interactive setup in a terminal.",
		Type:        "terminal",
		Args:        []string{"--setup"},
	})

	return methods
}

type fileSessionStore struct {
	path string
}

func newFileSessionStore(homeDir string) *fileSessionStore {
	return &fileSessionStore{path: filepath.Join(homeDir, "acp_sessions.json")}
}

func (s *fileSessionStore) LoadSessionMeta(sessionID string) (acplib.SessionMeta, error) {
	all, err := s.loadAll()
	if err != nil {
		return acplib.SessionMeta{}, fmt.Errorf("session %s not found", sessionID)
	}
	for _, m := range all {
		if m.SessionID == sessionID {
			return m, nil
		}
	}
	return acplib.SessionMeta{}, fmt.Errorf("session %s not found", sessionID)
}

func (s *fileSessionStore) SaveSessionMeta(meta acplib.SessionMeta) error {
	meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	all, err := s.loadAll()
	if err != nil {
		slog.Warn("load sessions for save", "err", err)
	}

	found := false
	for i, m := range all {
		if m.SessionID == meta.SessionID {
			all[i] = meta
			found = true
			break
		}
	}
	if !found {
		all = append(all, meta)
	}

	return s.saveAll(all)
}

func (s *fileSessionStore) ListSessions(cwd string) []acplib.SessionMeta {
	all, err := s.loadAll()
	if err != nil {
		slog.Warn("load sessions for list", "err", err)
		return nil
	}
	if cwd == "" {
		return all
	}
	var filtered []acplib.SessionMeta
	for _, m := range all {
		if m.CWD == cwd {
			filtered = append(filtered, m)
		}
	}
	return filtered
}

func (s *fileSessionStore) loadAll() ([]acplib.SessionMeta, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	var metas []acplib.SessionMeta
	if err := json.Unmarshal(data, &metas); err != nil {
		return nil, err
	}
	return metas, nil
}

func (s *fileSessionStore) saveAll(metas []acplib.SessionMeta) error {
	data, err := json.MarshalIndent(metas, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, data, 0644)
}

// convertAuxiliary converts cli.AuxiliaryConfig to agent.AuxiliaryConfig.
func convertAuxiliary(cfg *cli.Config) *agent.AuxiliaryConfig {
	if cfg == nil || cfg.Auxiliary == nil {
		return nil
	}
	return &agent.AuxiliaryConfig{
		Compression: convertAuxModel(cfg.Auxiliary.Compression),
		Vision:      convertAuxModel(cfg.Auxiliary.Vision),
		WebExtract:  convertAuxModel(cfg.Auxiliary.WebExtract),
		Title:       convertAuxModel(cfg.Auxiliary.Title),
		Review:      convertAuxModel(cfg.Auxiliary.Review),
	}
}

func convertAuxModel(m *cli.AuxiliaryModelConfig) *agent.AuxiliaryModelConfig {
	if m == nil {
		return nil
	}
	return &agent.AuxiliaryModelConfig{
		Model:    m.Model,
		Provider: m.Provider,
		BaseURL:  m.BaseURL,
		APIKey:   m.APIKey,
	}
}
