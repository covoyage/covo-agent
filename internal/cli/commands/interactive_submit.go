package commands

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/covoyage/covonaut/agentcore"

	"github.com/covoyage/covo-agent/internal/agent"
	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	"github.com/covoyage/covo-agent/internal/cli/commands/shared"
	"github.com/covoyage/covo-agent/internal/i18n"
	"github.com/covoyage/covo-agent/internal/safego"
	"github.com/covoyage/covo-agent/internal/security"
	"github.com/covoyage/covo-agent/internal/slashcmd"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
)

// handleSubmit is the single entry point for all user input in the TUI:
// pending approval responses, shell escapes, slash commands, and plain
// prompts (which run on a background goroutine).
func (s *interactiveSession) handleSubmit(ctx context.Context, input string) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return
	}

	s.dispatchInput(ctx, trimmed)
}

func (s *interactiveSession) handleQueue(ctx context.Context, input string) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return
	}
	s.enqueuePrompt(trimmed, false)
}

func (s *interactiveSession) dispatchInput(ctx context.Context, trimmed string) {

	// Handle pending approval via text input (y/s/a/n keys).
	if s.permissionGate != nil && s.permissionGate.HasPending() {
		lower := strings.ToLower(trimmed)
		switch lower {
		case "y", "yes", "o", "once":
			s.permissionGate.Respond(ChoiceOnce)
		case "s", "session":
			s.permissionGate.Respond(ChoiceSession)
		case "a", "always":
			s.permissionGate.Respond(ChoiceAlways)
		case "n", "no", "d", "deny":
			s.permissionGate.Respond(ChoiceDeny)
		}
		return
	}

	// Route reply to an active TUI ask_user / handoff free-text prompt.
	if s.deliverComposerReply(trimmed) {
		return
	}

	if strings.HasPrefix(trimmed, "!!") && trimmed != "!!" {
		cmdStr := strings.TrimSpace(trimmed[2:])
		if cmdStr != "" {
			executeShellCommand(ctx, cmdStr, s.workingDir, s.app, &s.busy)
		}
		return
	}

	if strings.HasPrefix(trimmed, bashModePrefix) && !strings.HasPrefix(trimmed, "!/") && trimmed != "!" {
		cmdStr := strings.TrimSpace(trimmed[1:])
		if cmdStr != "" {
			executeShellCommand(ctx, cmdStr, s.workingDir, s.app, &s.busy)
		}
		return
	}

	if strings.HasPrefix(trimmed, "/") {
		if s.handleSlashCommand(ctx, trimmed) {
			return
		}
	}

	s.submitPrompt(ctx, trimmed)
}

// handleSlashCommand processes "/"-prefixed input and reports whether the
// input was consumed. /yolo and /approve are handled inline because they
// touch per-session state; everything else is delegated to the slash command
// framework. Unhandled slash input falls through to the agent as plain text.
func (s *interactiveSession) handleSlashCommand(ctx context.Context, trimmed string) bool {
	if trimmed == "/plan" || strings.HasPrefix(trimmed, "/plan ") || trimmed == "/permissions plan" || trimmed == "/permission plan" {
		s.invalidateAutomaticWork()
	}
	// Handle /yolo inline since it needs per-session state
	if trimmed == "/yolo" || strings.HasPrefix(trimmed, "/yolo ") {
		nowYolo := shared.RuntimeState.ToggleSessionYolo()
		if ca := s.agentRuntime.Current(); ca != nil {
			if approvalSys := ca.ApprovalSystem(); approvalSys != nil {
				if nowYolo {
					approvalSys.EnableSessionYolo("cli")
				} else {
					approvalSys.DisableSessionYolo("cli")
				}
			}
		}
		if s.permissionGate != nil {
			s.permissionGate.YoloMode = nowYolo
		}
		if nowYolo {
			loadUIBus().PrintSystem(i18n.T("system.yolo_on"))
		} else {
			loadUIBus().PrintSystem(i18n.T("system.yolo_off"))
		}
		return true
	}

	// Handle /approve inline since it needs per-session permission gate state
	if trimmed == "/approve" || strings.HasPrefix(trimmed, "/approve ") {
		s.handleApproveCommand(trimmed)
		return true
	}
	if s.slashContext == nil {
		return true
	}
	handled := slashcmd.HandleSlashCommand(s.slashContext.Build(trimmed, ctx, s.providerType, s.model))
	if handled {
		return true
	}
	return false
}

// handleApproveCommand implements the /approve slash command.
func (s *interactiveSession) handleApproveCommand(trimmed string) {
	if s.permissionGate == nil {
		loadUIBus().PrintSystem("(approval gate not available)")
		return
	}
	parts := strings.Fields(trimmed)
	if len(parts) < 2 {
		loadUIBus().PrintSystem(s.permissionGate.FormatApprovalStatus())
		return
	}
	arg := strings.ToLower(parts[1])
	if arg == "all" {
		// Toggle all categories
		allOn := len(s.permissionGate.AutoApprovedCategories()) == len(categoryOrder)
		for _, cat := range categoryOrder {
			if allOn {
				// Turn all off
				if s.permissionGate.IsCategoryAutoApproved(cat) {
					s.permissionGate.ToggleCategoryAutoApprove(cat)
				}
			} else {
				// Turn all on
				if !s.permissionGate.IsCategoryAutoApproved(cat) {
					s.permissionGate.ToggleCategoryAutoApprove(cat)
				}
			}
		}
		if allOn {
			loadUIBus().PrintSystem("🔒 All categories set to manual approval.")
		} else {
			loadUIBus().PrintSystem("✅ All categories set to auto-approve.")
		}
		return
	}
	var cat ApprovalCategory
	switch arg {
	case "edit", "edits", "file", "files":
		cat = CatEdit
	case "bash", "shell", "cmd":
		cat = CatBash
	case "git":
		cat = CatGit
	case "delete", "del", "rm":
		cat = CatDelete
	case "exec", "code", "execute":
		cat = CatExec
	case "desktop", "computer":
		cat = CatDesktop
	default:
		loadUIBus().PrintSystem(fmt.Sprintf("Unknown category: %s\nUsage: /approve [edit|bash|git|delete|exec|desktop|all]", arg))
		return
	}
	now := s.permissionGate.ToggleCategoryAutoApprove(cat)
	if now {
		loadUIBus().PrintSystem(fmt.Sprintf("✅ Auto-approve ON: %s", categoryLabel(cat)))
	} else {
		loadUIBus().PrintSystem(fmt.Sprintf("🔒 Manual approval: %s", categoryLabel(cat)))
	}
}

func busyInputMode() string {
	switch mode := shared.RuntimeState.BusyInputMode(); mode {
	case "interrupt", "queue", "steer", "collect", "block":
		return mode
	default:
		return "block"
	}
}

func reportQueueFull() {
	n, max := 0, 0
	if q := shared.RuntimeState.PromptQueue(); q != nil {
		n, max = q.Len(), q.MaxSize()
	}
	loadUIBus().PrintSystem(i18n.T("system.queue_full", "count", strconv.Itoa(n), "max", strconv.Itoa(max)))
}

func (s *interactiveSession) enqueuePrompt(text string, front bool) bool {
	var result runtimeapp.EnqueueResult
	if front {
		result = shared.RuntimeState.EnqueuePromptFront(text)
	} else {
		result = shared.RuntimeState.EnqueuePrompt(text)
	}
	if result.Full {
		reportQueueFull()
		return false
	}
	loadUIBus().PrintSystem(i18n.T("system.queued"))
	return true
}

func (s *interactiveSession) enqueueMerged(text string) bool {
	result := shared.RuntimeState.EnqueueMerged(text)
	if result.Full {
		reportQueueFull()
		return false
	}
	if result.Merged {
		loadUIBus().PrintSystem(i18n.T("system.queued_merged"))
		return true
	}
	loadUIBus().PrintSystem(i18n.T("system.queued"))
	return true
}

func (s *interactiveSession) setSideCancel(cancel context.CancelFunc) {
	if cancel == nil {
		s.cancelSide.Store(nil)
		return
	}
	s.cancelSide.Store(&cancel)
}

func (s *interactiveSession) cancelSideRun() {
	if cf := s.cancelSide.Load(); cf != nil && *cf != nil {
		(*cf)()
	}
	s.cancelSide.Store(nil)
}

func (s *interactiveSession) interruptCurrentRun() bool {
	s.turnMu.Lock()
	s.wakeStopped = true
	cf := s.cancelRun.Swap(nil)
	s.turnMu.Unlock()
	if cf == nil || *cf == nil {
		return false
	}
	if s.agentRuntime != nil {
		if ag := s.agentRuntime.Core(); ag != nil {
			ag.ClearSteering()
		}
	}
	if s.app != nil {
		s.app.Interrupt()
	}
	(*cf)()
	return true
}

const steerInterruptGrace = 1200 * time.Millisecond

func (s *interactiveSession) handleUserInterrupt() bool {
	if last := s.lastSteeredAt.Load(); last > 0 && time.Since(time.Unix(0, last)) < steerInterruptGrace {
		// Consume the grace once so an intentional second Esc interrupts immediately.
		if s.lastSteeredAt.CompareAndSwap(last, 0) {
			if s.app != nil {
				loadUIBus().PrintSystem("Steer just sent — press Esc again to interrupt the run.")
			}
			return false
		}
	}
	if !s.interruptCurrentRun() {
		return false
	}
	s.userInterrupted.Store(true)
	return true
}

func hasUnansweredInterrupt(beforeCount int, after []agentcore.Message) bool {
	if beforeCount < 0 || beforeCount > len(after) {
		return false
	}
	for _, msg := range after[beforeCount:] {
		switch msg.Role {
		case agentcore.RoleTool:
			return false
		case agentcore.RoleAssistant:
			if strings.TrimSpace(msg.Content) != "" || len(msg.ToolCalls) > 0 || len(msg.Blocks) > 0 {
				return false
			}
		}
	}
	return true
}

func (s *interactiveSession) undoUnansweredInterrupt(ag *agentcore.Agent, preRunSnap agentcore.StateSnapshot, rawSubmitted string) bool {
	if ag == nil || !s.userInterrupted.Swap(false) {
		return false
	}
	if !hasUnansweredInterrupt(len(preRunSnap.Messages), ag.State().Messages()) {
		return false
	}
	ag.State().Restore(preRunSnap)
	if s.app != nil && rawSubmitted != "" {
		if ed := s.app.Editor(); ed != nil && strings.TrimSpace(ed.GetValue()) == "" {
			ed.SetValue(rawSubmitted)
			if host := s.app.Host(); host != nil {
				host.RequestRender()
			}
		}
	}
	return true
}

func (s *interactiveSession) steerCurrentRun(text string) bool {
	if s.agentRuntime == nil {
		loadUIBus().PrintSystem(i18n.T("system.no_active_agent"))
		return false
	}
	ag := s.agentRuntime.Core()
	if ag == nil {
		loadUIBus().PrintSystem(i18n.T("system.no_active_agent"))
		return false
	}
	ag.Steer(agentcore.Message{Role: agentcore.RoleUser, Content: text})
	s.lastSteeredAt.Store(time.Now().UnixNano())
	loadUIBus().PrintSystem(i18n.T("system.steered", "text", shared.Truncate(text, 60)))
	return true
}

// Completion notification arrives only after the durable inbox send attempt.
// Automatic work is admitted separately from explicit input and busy-mode policy.
func subagentCompletionMessage(childID, task, output string, err error) (string, string) {
	status := "completed"
	body := output
	if err != nil {
		status = "failed"
		body = security.ErrorSummary(err)
	}
	if errors.Is(err, context.Canceled) {
		status = "interrupted"
	}
	text := fmt.Sprintf(
		"[subagent %s %s] task: %s\nresult:\n%s",
		childID, status, shared.Truncate(security.RedactDiagnostic(task), 200), shared.Truncate(body, 4000))
	notice := fmt.Sprintf("↩ subagent %s %s", shared.Truncate(childID, 12), status)
	if err != nil {
		notice += ": " + shared.Truncate(body, 240)
		text += "\nThis child did not succeed."
	}
	return text, notice
}

func (s *interactiveSession) onSubagentComplete(ctx context.Context, childID, task, output string, err error) {
	if s.agentRuntime == nil {
		return
	}
	text, notice := subagentCompletionMessage(childID, task, output, err)
	origin, _ := toolssubagent.SpawnOriginFromContext(ctx)
	if origin.MessageID <= 0 {
		loadUIBus().PrintSystem(i18n.T("system.subagent_result_unsaved", "notice", notice))
		return
	}
	contextMessage, contextErr := agent.NewExternalContextMessage(agent.SubagentContextName, text)
	if contextErr != nil {
		log.Printf("prepare subagent completion context: %v", contextErr)
		loadUIBus().PrintSystem(i18n.T("system.subagent_result_saved", "notice", notice))
		return
	}
	s.turnMu.Lock()
	allowed := s.wakeAllowedLocked(origin)
	if allowed && s.turnActive != nil && s.turnActive.committed && s.turnActive.ctx.Err() == nil &&
		origin.Parent.State().Status() == agentcore.StatusRunning {
		origin.Parent.Steer(contextMessage)
		s.turnMu.Unlock()
		loadUIBus().PrintSystem(i18n.T("system.subagent_result_steered", "notice", notice))
		return
	}
	busy := s.busy.Load()
	s.turnMu.Unlock()
	loadUIBus().PrintSystem(i18n.T("system.subagent_result_saved", "notice", notice))
	if allowed && !busy {
		s.submitAutomaticPrompt(origin)
	}
}

// submitPrompt dispatches a plain prompt to the agent, handling busy-mode
// (interrupt/queue/steer/collect/block) and context preprocessing first.
func (s *interactiveSession) submitPrompt(ctx context.Context, trimmed string) {
	s.submitPromptWithOrigin(ctx, trimmed, nil)
}

func (s *interactiveSession) submitPromptWithOrigin(ctx context.Context, trimmed string, automaticOrigin *toolssubagent.SpawnOrigin) {
	s.turnMu.Lock()
	closed := s.turnClosed
	s.turnMu.Unlock()
	if closed {
		return
	}
	if automaticOrigin == nil {
		ctx = agent.WithoutAutomaticRun(ctx)
	}
	if s.agentRuntime == nil {
		return
	}
	ag := s.agentRuntime.Core()
	if ag == nil {
		if automaticOrigin != nil {
			return
		}
		newCA, err := s.replaceAgent(s.requestFor(s.mode, s.llm, s.providerType, s.model), false)
		if err != nil {
			log.Printf("replace agent: %v", err)
			return
		}
		ag = newCA.Core()
	}
	if automaticOrigin == nil {
		if ca := s.agentRuntime.Current(); ca != nil && ca.SessionManager().CurrentID() == "" {
			id, err := ca.SessionManager().NewSession(ctx, s.workingDir)
			if err != nil {
				log.Printf("create submission session: %v", err)
				loadUIBus().PrintError(err)
				return
			}
			s.switchPromptQueue(id)
		}
	}
	origin := toolssubagent.SpawnOrigin{}
	if automaticOrigin != nil {
		origin = *automaticOrigin
	}
	reservation, busy := s.reserveTurn(ctx, automaticOrigin != nil, origin)
	if reservation == nil && busy {
		if automaticOrigin != nil {
			return
		}
		switch busyInputMode() {
		case "interrupt":
			if !s.enqueuePrompt(trimmed, true) {
				return
			}
			if s.interruptCurrentRun() {
				loadUIBus().PrintSystem(i18n.T("system.interrupt_next", "text", shared.Truncate(trimmed, 60)))
			}
		case "queue":
			s.enqueuePrompt(trimmed, false)
		case "collect":
			s.enqueueMerged(trimmed)
		case "steer":
			s.steerCurrentRun(trimmed)
		default: // "block"
			loadUIBus().PrintSystem(i18n.T("system.busy"))
		}
		return
	}
	if reservation == nil {
		return
	}
	launched := false
	defer func() {
		if !launched {
			if s.releaseTurn(reservation) {
				s.continueAfterTurn(ctx)
			}
		}
	}()
	ag = reservation.origin.Parent

	ctxLen := int64(128000)
	if s.modelContextLen > 0 {
		ctxLen = s.modelContextLen
	}
	if ca := s.agentRuntime.Current(); ca != nil {
		if ce := ca.Core().ContextEngine(); ce != nil {
			if cl := ce.ContextLength(); cl > 0 {
				ctxLen = cl
			}
		}
	}

	rawSubmitted := trimmed
	result := agent.PreprocessContextReferences(trimmed, s.workingDir, ctxLen)
	if len(result.Warnings) > 0 && s.app != nil {
		for _, w := range result.Warnings {
			loadUIBus().PrintSystem("⚠ " + w)
		}
	}
	if result.Blocked {
		return
	}
	trimmed = result.Message

	// Expand [image:name] placeholders to full file paths from pasted images,
	// removing owned temp paste files whose placeholders were deleted by the user.
	if automaticOrigin == nil {
		trimmed = s.expandPendingImages(trimmed)
	}
	runCtx, admitErr := s.commitTurn(reservation)
	if admitErr != nil {
		reportWakeAdmission(admitErr)
		return
	}
	var preRunSnap agentcore.StateSnapshot
	hasPreRunSnap := false
	if automaticOrigin == nil && ag != nil {
		preRunSnap = ag.State().Snapshot()
		hasPreRunSnap = true
		s.userInterrupted.Store(false)
	}
	launched = true
	safego.SafeGo(func() {
		var runErr error
		returned := false
		defer func() {
			if hasPreRunSnap && (errors.Is(runErr, context.Canceled) || agentcore.IsInterrupt(runErr)) {
				s.undoUnansweredInterrupt(ag, preRunSnap, rawSubmitted)
			}
			if historyErr := reservation.ca.CaptureObservedHistory("run_return"); historyErr != nil {
				log.Printf("record final conversation history: %v", historyErr)
				runErr = errors.Join(runErr, historyErr)
			}
			if finalizeErr := reservation.ca.FinalizeAutomaticInbox(runCtx); finalizeErr != nil {
				log.Printf("finalize automatic inbox: %v", finalizeErr)
				runErr = errors.Join(runErr, finalizeErr)
			}
			if s.finishTurn(reservation, runErr != nil || !returned) {
				s.continueAfterTurn(runCtx)
			}
		}()
		_, runErr = ag.Run(runCtx, trimmed)
		returned = true
	}, nil)
}
