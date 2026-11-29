package code

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/cli/commands/shared"
	"github.com/covoyage/covo-agent/internal/logutil"
	"github.com/covoyage/covo-agent/internal/telemetry"
	"github.com/spf13/cobra"
)

func NewReviewCommand() *cobra.Command {
	var apply bool
	cmd := &cobra.Command{
		Use:   "review [base]",
		Short: "Review changes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			base := ""
			if len(args) > 0 {
				base = args[0]
			}
			trust, _ := cmd.Flags().GetBool("trust")
			return runReview(cmd.OutOrStdout(), base, apply, trust)
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "write review.patch from suggestions")
	return cmd
}

func runReview(w io.Writer, base string, apply, trust bool) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git is required for review")
	}
	repoCheck := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	if err := repoCheck.Run(); err != nil {
		return fmt.Errorf("not in a git repository")
	}

	if base == "" {
		base = detectBaseBranch()
	}

	diffCmd := exec.Command("git", "diff", base+"...HEAD")
	diffOut, err := diffCmd.Output()
	if err != nil {
		return fmt.Errorf("error getting diff: %w", err)
	}
	diff := string(diffOut)
	if diff == "" {
		fmt.Fprintln(w, "No changes detected.")
		return nil
	}

	logCmd := exec.Command("git", "log", base+"..HEAD", "--oneline", "--no-decorate")
	logOut, _ := logCmd.Output()
	commits := strings.TrimSpace(string(logOut))

	branchCmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	branchOut, _ := branchCmd.Output()
	branch := strings.TrimSpace(string(branchOut))

	diffStatCmd := exec.Command("git", "diff", base+"...HEAD", "--stat")
	diffStatOut, _ := diffStatCmd.Output()
	diffStat := strings.TrimSpace(string(diffStatOut))

	var promptBuilder strings.Builder
	promptBuilder.WriteString("Review the following code changes.\n\n")
	promptBuilder.WriteString(fmt.Sprintf("Branch: %s\n", branch))
	if commits != "" {
		promptBuilder.WriteString(fmt.Sprintf("\nCommits:\n%s\n", commits))
	}
	if diffStat != "" {
		promptBuilder.WriteString(fmt.Sprintf("\nFiles changed:\n%s\n", diffStat))
	}
	promptBuilder.WriteString(fmt.Sprintf("\n```diff\n%s\n```\n\n", diff))
	promptBuilder.WriteString(`Provide a concise code review covering:

1. **Summary** — what does this change do?
2. **Issues** — bugs, edge cases, security, performance
3. **Suggestions** — specific, actionable improvements

Be direct and focus on meaningful problems.`)

	cfg, err := cli.LoadNonInteractiveConfig("", trust)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cli.RegisterCustomProviders(cfg)
	homeDir, err := cli.EnsureHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}

	providerType := cli.ResolveProvider(cfg)
	modelStr := cli.ResolveModel(cfg)

	llm, err := cli.BuildProvider(providerType)
	if err != nil {
		return fmt.Errorf("build provider %q: %w", providerType, err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logutil.ResolveLevel(slog.LevelError)}))
	workingDir, _ := os.Getwd()
	skillCfgGet, skillCfgSet := shared.SkillConfigFns(cfg)

	agentCfg := agent.CovoAgentConfig{
		Mode:                     agent.ModeCode,
		Provider:                 llm,
		ProviderName:             providerType,
		Model:                    modelStr,
		WorkingDir:               workingDir,
		HomeDir:                  homeDir,
		Logger:                   logger,
		ApprovalCfg:              shared.ApprovalConfigFromCLI(cfg, false),
		ToolProfile:              shared.RuntimeState.ActiveProfile(),
		ThinkingCfg:              shared.ThinkingConfigFromCLI(cfg),
		FrequencyPenalty:         shared.FrequencyPenaltyFromCLI(cfg),
		PresencePenalty:          shared.PresencePenaltyFromCLI(cfg),
		SystemPrompt:             "",
		AppendSystemPrompt:       "You are an expert code reviewer. Analyze the provided diff carefully and produce a structured, actionable review. Focus on correctness, security, and performance. Be concise and direct.",
		Auxiliary:                shared.AuxiliaryConfigFromCLI(cfg),
		AuxiliaryProviderBuilder: cli.ResolveAuxiliaryProviderBuilder(),
		SkillConfigGet:           skillCfgGet,
		SkillConfigSet:           skillCfgSet,
		LeanTools:                shared.LeanToolsEnabledFor(cfg, string(agent.ModeCode)),
	}
	shared.ApplyCommonAgentConfig(&agentCfg, cfg)
	covoAgent, err := agent.NewCovoAgent(agentCfg)
	if err != nil {
		return fmt.Errorf("create agent: %w", err)
	}
	defer covoAgent.Close()

	ctx := context.Background()
	// Flush buffered OTel spans before the process exits.
	defer telemetry.ShutdownOtel(context.Background())
	result, err := covoAgent.RunDirect(ctx, promptBuilder.String())
	if err != nil {
		return fmt.Errorf("agent run: %w", err)
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "── Code Review ──")
	fmt.Fprintln(w, result)

	if apply && result != "" {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "── Generating patch from review suggestions... ──")
		patchPrompt := fmt.Sprintf(
			"Based on this code review, produce a unified diff patch that implements the suggested improvements.\n\n%s\n\n```diff\n%s\n```\n\nOutput ONLY the patch (unified diff format) with no explanation.",
			result, diff,
		)
		patchResult, err := covoAgent.RunDirect(ctx, patchPrompt)
		if err != nil {
			return fmt.Errorf("generate patch: %w", err)
		}

		patchPath := "review.patch"
		if err := os.WriteFile(patchPath, []byte(patchResult), 0644); err != nil {
			return fmt.Errorf("write patch: %w", err)
		}
		fmt.Fprintf(w, "Patch saved to %s. Review and apply with: git apply %s\n", patchPath, patchPath)
	}
	return nil
}
