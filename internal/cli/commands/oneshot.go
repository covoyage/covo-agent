package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"os"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/cli/commands/shared"
	"github.com/covoyage/covo-agent/internal/cyber"
	"github.com/covoyage/covo-agent/internal/headless"
	"github.com/covoyage/covo-agent/internal/logutil"
	"github.com/covoyage/covo-agent/internal/telemetry"
	"github.com/covoyage/covonaut/agentcore"
)

func runOneshot(prompt, modeStr, providerStr, modelStr string, yolo, trust, jsonOutput bool, outputFormat, outputSchema, systemPrompt, appendSystemPrompt, permission string, addDir []string) {
	exitCode, err := runOneshotErr(prompt, modeStr, providerStr, modelStr, yolo, trust, jsonOutput, outputFormat, outputSchema, systemPrompt, appendSystemPrompt, permission, addDir)
	if err != nil {
		log.Fatalf("%v", err)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func runOneshotErr(prompt, modeStr, providerStr, modelStr string, yolo, trust, jsonOutput bool, outputFormat, outputSchema, systemPrompt, appendSystemPrompt, permission string, addDir []string) (int, error) {
	defer telemetry.ShutdownOtel(context.Background())

	cfg, err := cli.LoadNonInteractiveConfig("", trust)
	if err != nil {
		return 0, fmt.Errorf("load config: %w", err)
	}
	cli.RegisterCustomProviders(cfg)
	shared.RegisterCustomModes(cfg)
	homeDir, err := cli.EnsureHomeDir()
	if err != nil {
		return 0, fmt.Errorf("home dir: %w", err)
	}

	if providerStr == "" {
		providerStr = cli.ResolveProvider(cfg)
	}
	if modelStr == "" {
		modelStr = cli.ResolveModel(cfg)
	}
	if modeStr == "" {
		modeStr = cli.ResolveMode(cfg)
	}

	mode, err := agent.RequireMode(modeStr)
	if err != nil {
		return 0, err
	}

	llm, err := cli.BuildProvider(providerStr)
	if err != nil {
		return 0, fmt.Errorf("build provider %q: %w", providerStr, err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logutil.ResolveLevel(slog.LevelError)}))
	workingDir, _ := os.Getwd()
	permMode, extraRoots, err := applyCLIPermissionAndDirs(permission, addDir, workingDir, false, yolo)
	if err != nil {
		return 0, err
	}

	schema, err := headless.ParseOutputSchema(outputSchema)
	if err != nil {
		return 0, fmt.Errorf("output schema: %w", err)
	}
	var responseFormat *agentcore.ResponseFormat
	if schema != nil {
		responseFormat = agentcore.NewJSONSchemaResponseFormat("output", schema)
	}

	agentCfg := agent.CovoAgentConfig{
		Mode:                mode,
		Provider:            llm,
		ProviderName:        providerStr,
		Model:               modelStr,
		WorkingDir:          workingDir,
		HomeDir:             homeDir,
		Logger:              logger,
		ApprovalCfg:         shared.ApprovalConfigFromCLI(cfg, yolo),
		ToolProfile:         shared.RuntimeState.ActiveProfile(),
		SystemPrompt:        systemPrompt,
		AppendSystemPrompt:  appendSystemPrompt,
		ResponseFormat:      responseFormat,
		ExtraWorkspaceRoots: extraRoots,
		Surface:             agent.SurfaceExec,
	}
	shared.ApplyCommonAgentConfig(&agentCfg, cfg)
	covoAgent, err := agent.NewCovoAgent(agentCfg)
	if err != nil {
		return 0, fmt.Errorf("create agent: %w", err)
	}
	defer covoAgent.Close()

	// Oneshot mode has no user present to approve dangerous commands — mark
	// the session as non-interactive so the manual-approval fallback auto-denies.
	if sys := covoAgent.ApprovalSystem(); sys != nil {
		sys.SetNonInteractive(true)
		agent.ApplyPermissionMode(sys, permMode)
	}

	ctx := context.Background()
	result, err := covoAgent.RunDirect(ctx, prompt)
	if err != nil {
		return 0, fmt.Errorf("agent run: %w", err)
	}

	payload := result
	if schema != nil {
		payload = headless.ExtractJSONPayload(result)
		if valErr := agentcore.ValidateJSON(schema, payload); valErr != nil {
			return 0, fmt.Errorf("structured output invalid: %w", valErr)
		}
	}

	format := headless.NormalizeOutputFormat(outputFormat)
	if jsonOutput && format == "text" {
		format = "json"
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	switch format {
	case "json":
		if schema != nil {
			var parsed any
			if unmarshalErr := json.Unmarshal([]byte(payload), &parsed); unmarshalErr != nil {
				return 0, fmt.Errorf("decode structured output: %w", unmarshalErr)
			}
			if encodeErr := enc.Encode(parsed); encodeErr != nil {
				return 0, fmt.Errorf("encode output: %w", encodeErr)
			}
			return cyberExitCode(covoAgent, modeStr), nil
		}
		usage := covoAgent.Core().State().TotalUsage()
		out := oneshotJSONResult{
			Result:   result,
			Provider: providerStr,
			Model:    modelStr,
			Tokens: tokenInfo{
				Prompt:     usage.PromptTokens,
				Completion: usage.CompletionTokens,
				Total:      usage.TotalTokens,
			},
		}
		if encodeErr := enc.Encode(out); encodeErr != nil {
			return 0, fmt.Errorf("encode output: %w", encodeErr)
		}
	default:
		fmt.Print(payload)
	}
	return cyberExitCode(covoAgent, modeStr), nil
}

type oneshotJSONResult struct {
	Result   string    `json:"result"`
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	Tokens   tokenInfo `json:"tokens"`
}

type tokenInfo struct {
	Prompt     int64 `json:"prompt"`
	Completion int64 `json:"completion"`
	Total      int64 `json:"total"`
}

func cyberExitCode(covoAgent *agent.CovoAgent, modeStr string) int {
	mode, ok := agent.ParseMode(modeStr)
	if !ok || !mode.IsCyberFamily() || covoAgent == nil {
		return 0
	}
	cat := covoAgent.FindingCatalog()
	if cat == nil {
		return 0
	}
	n := 0
	if report, err := cat.LoadReport(); err == nil && !report.FinishedAt.IsZero() {
		if !report.Complete {
			return 2
		}
		n = report.Confirmed
	} else if items, err := cat.ListFindings(); err == nil {
		for _, f := range items {
			if f.Status == cyber.StatusConfirmed {
				n++
			}
		}
	}
	if n > 0 {
		return 1
	}
	return 0
}

func isTerminalFd(fd uintptr) bool {
	return cli.IsTerminal(fd)
}
