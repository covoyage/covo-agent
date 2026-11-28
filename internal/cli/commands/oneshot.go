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
	cfg, err := cli.LoadNonInteractiveConfig("", trust)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	cli.RegisterCustomProviders(cfg)
	shared.RegisterCustomModes(cfg)
	homeDir, err := cli.EnsureHomeDir()
	if err != nil {
		log.Fatalf("home dir: %v", err)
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
		log.Fatalf("%v", err)
	}

	llm, err := cli.BuildProvider(providerStr)
	if err != nil {
		log.Fatalf("build provider %q: %v", providerStr, err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logutil.ResolveLevel(slog.LevelError)}))
	workingDir, _ := os.Getwd()
	permMode, extraRoots, err := applyCLIPermissionAndDirs(permission, addDir, workingDir, false, yolo)
	if err != nil {
		log.Fatalf("%v", err)
	}
	skillCfgGet, skillCfgSet := shared.SkillConfigFns(cfg)

	schema, err := headless.ParseOutputSchema(outputSchema)
	if err != nil {
		log.Fatalf("output schema: %v", err)
	}
	var responseFormat *agentcore.ResponseFormat
	if schema != nil {
		responseFormat = agentcore.NewJSONSchemaResponseFormat("output", schema)
	}

	covoAgent, err := agent.NewCovoAgent(agent.CovoAgentConfig{
		Mode:                     mode,
		Provider:                 llm,
		ProviderName:             providerStr,
		Model:                    modelStr,
		WorkingDir:               workingDir,
		HomeDir:                  homeDir,
		Logger:                   logger,
		ApprovalCfg:              shared.ApprovalConfigFromCLI(cfg, yolo),
		ToolProfile:              shared.RuntimeState.ActiveProfile(),
		ThinkingCfg:              shared.ThinkingConfigFromCLI(cfg),
		FrequencyPenalty:         shared.FrequencyPenaltyFromCLI(cfg),
		PresencePenalty:          shared.PresencePenaltyFromCLI(cfg),
		SystemPrompt:             systemPrompt,
		AppendSystemPrompt:       appendSystemPrompt,
		Auxiliary:                shared.AuxiliaryConfigFromCLI(cfg),
		AuxiliaryProviderBuilder: cli.ResolveAuxiliaryProviderBuilder(),
		SkillExtraDirs:           shared.SkillExtraDirs(cfg),
		SkillDisabled:            shared.SkillDisabled(cfg),
		SkillConfigGet:           skillCfgGet,
		SkillConfigSet:           skillCfgSet,
		LeanTools:                shared.LeanToolsEnabledFor(cfg, string(mode)),
		ResponseFormat:           responseFormat,
		ExtraWorkspaceRoots:      extraRoots,
		ComputerUse:              shared.ComputerUseFromConfig(cfg),
		ComputerUsePolicy:        shared.ComputerUsePolicyFromConfig(cfg),
		BrowserPolicy:            shared.BrowserPolicyFromConfig(cfg),
		Surface:                  agent.SurfaceExec,
	})
	if err != nil {
		log.Fatalf("create agent: %v", err)
	}
	defer covoAgent.Close()

	// Oneshot mode has no user present to approve dangerous commands — mark
	// the session as non-interactive so the manual-approval fallback auto-denies.
	if sys := covoAgent.ApprovalSystem(); sys != nil {
		sys.SetNonInteractive(true)
		agent.ApplyPermissionMode(sys, permMode)
	}

	ctx := context.Background()
	// Flush buffered OTel spans before the process exits; the fatal error
	// path above already flushes explicitly.
	defer telemetry.ShutdownOtel(context.Background())
	result, err := covoAgent.RunDirect(ctx, prompt)
	if err != nil {
		telemetry.ShutdownOtel(context.Background())
		log.Fatalf("agent run: %v", err)
	}

	payload := result
	if schema != nil {
		payload = headless.ExtractJSONPayload(result)
		if valErr := agentcore.ValidateJSON(schema, payload); valErr != nil {
			telemetry.ShutdownOtel(context.Background())
			log.Fatalf("structured output invalid: %v", valErr)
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
				log.Fatalf("decode structured output: %v", unmarshalErr)
			}
			if encodeErr := enc.Encode(parsed); encodeErr != nil {
				log.Fatalf("encode output: %v", encodeErr)
			}
			exitCyberIfConfirmed(covoAgent, modeStr)
			return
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
			log.Fatalf("encode output: %v", encodeErr)
		}
	default:
		fmt.Print(payload)
	}
	exitCyberIfConfirmed(covoAgent, modeStr)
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

func exitCyberIfConfirmed(covoAgent *agent.CovoAgent, modeStr string) {
	mode, ok := agent.ParseMode(modeStr)
	if !ok || !mode.IsCyberFamily() || covoAgent == nil {
		return
	}
	cat := covoAgent.FindingCatalog()
	if cat == nil {
		return
	}
	n := 0
	if report, err := cat.LoadReport(); err == nil && !report.FinishedAt.IsZero() {
		if !report.Complete {
			telemetry.ShutdownOtel(context.Background())
			os.Exit(2)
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
		telemetry.ShutdownOtel(context.Background())
		os.Exit(1)
	}
}

func isTerminalFd(fd uintptr) bool {
	return cli.IsTerminal(fd)
}
