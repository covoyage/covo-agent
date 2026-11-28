package acp

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/covoyage/covo-agent/internal/cli"
	acplib "github.com/covoyage/covonaut/acp"
)

var Version = "0.1.0-dev"

func NewServer(ctx context.Context, logger *slog.Logger) (*acplib.Server, error) {
	return NewServerWithStateDir(ctx, logger, os.Getenv("COVO_ACP_STATE_DIR"))
}

func NewServerWithStateDir(ctx context.Context, logger *slog.Logger, stateDir string) (*acplib.Server, error) {
	return NewServerWithSkills(ctx, logger, stateDir, nil)
}

func NewServerWithSkills(ctx context.Context, logger *slog.Logger, stateDir string, skills []string) (*acplib.Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if support, ok := any(acplib.NewServer(acplib.ServerConfig{Logger: logger})).(interface {
		SupportsFullStandardACP() bool
		SupportsPlannedMutationApproval() bool
		SupportsURLElicitation() bool
	}); !ok || !support.SupportsFullStandardACP() || !support.SupportsPlannedMutationApproval() || !support.SupportsURLElicitation() {
		return nil, fmt.Errorf("ACP requires the coordinated covonaut full standard-ACP SDK; update the SDK before launching")
	}
	homeDir, err := acplib.EnsureHomeDir(stateDir)
	if err != nil {
		return nil, fmt.Errorf("ensure home dir: %w", err)
	}

	if err := os.MkdirAll(filepath.Join(homeDir, "sessions"), 0700); err != nil {
		return nil, fmt.Errorf("create ACP session directory: %w", err)
	}

	factory := newCovoAgentFactory(homeDir, logger)
	factory.extraSkills = append([]string(nil), skills...)
	sessionStore := newFileSessionStore(homeDir)
	authProvider := &covoAuthProvider{}

	sessionMgr := acplib.NewSessionManager(acplib.SessionManagerConfig{
		AgentFactory: factory,
		SessionStore: sessionStore,
		HomeDir:      homeDir,
		Logger:       logger,
	})

	server := acplib.NewServer(acplib.ServerConfig{
		SessionManager: sessionMgr,
		AgentInfo: acplib.AgentInfo{
			Name:    "covo-agent",
			Version: Version,
		},
		AuthProvider: authProvider,
		Logger:       logger,
	})
	return server, nil
}

func ListModels() ([]acplib.ModelInfo, error) {
	if err := cli.LoadDotEnv(); err != nil {
		return nil, err
	}
	cfg, err := cli.LoadHostedConfig("")
	if err != nil {
		return nil, err
	}
	cli.RegisterCustomProviders(cfg)
	return configuredACPModels(cfg), nil
}
