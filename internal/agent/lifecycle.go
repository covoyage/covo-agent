package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

func (ca *CovoAgent) isSubagent() bool {
	return ca.baseCfg.IsSubagent || ca.baseCfg.ParentRolloutID != "" || strings.TrimSpace(ca.baseCfg.SubagentRole) != ""
}

func (ca *CovoAgent) Close() {
	ca.closeOnce.Do(ca.close)
}

func (ca *CovoAgent) close() {
	if ca.afterWriteUnsubscribe != nil {
		ca.afterWriteUnsubscribe()
		ca.afterWriteUnsubscribe = nil
	}
	// Wait out the async baseline snapshot: after Close no new work arrives,
	// and the background goroutine must not outlive the store it writes to
	// (its data dir may be torn down right after this, e.g. in tests).
	if ca.snapshotMgr != nil {
		ca.snapshotMgr.Shutdown()
	}

	if ca.trajectory != nil {
		ca.trajectory.Save(false)
	}

	// Fire root-session-only SessionEnd shell hooks and curator pipeline.
	// Child subagent shutdowns must not emit SessionEnd while the parent is active.
	if !ca.isSubagent() {
		if ca.shellHooks != nil && ca.shellHooks.HasEvent("SessionEnd") {
			ca.shellHooks.Invoke("SessionEnd", ca.hookEventBase("SessionEnd"))
		}
		if ca.curator != nil {
			ca.curator.OnSessionEnd(context.Background(), trajectoryToMaps(ca.Trajectory().Snapshot()), ca.auxLLMCall())
		}
	}

	if ca.curatorCancel != nil {
		ca.curatorCancel()
	}
	if ca.dreamingCancel != nil {
		ca.dreamingCancel()
	}
	if ca.curatorDone != nil {
		<-ca.curatorDone
	}
	if ca.dreamingDone != nil {
		<-ca.dreamingDone
	}
	if ca.curator != nil {
		ca.curator.Wait()
	}
	if ca.backgroundReviewer != nil {
		ca.backgroundReviewer.Wait()
	}
	if ca.shellHooks != nil {
		ca.shellHooks.Stop()
	}
	if ca.commands != nil {
		ca.commands.Close()
	}
	if ca.core != nil {
		ca.core.Close()
	}
	if ca.agentTools != nil {
		ca.agentTools.CloseMCPConnections()
	}
	if ca.lspManager != nil {
		ca.lspManager.Shutdown()
	}
	if ca.sandbox != nil {
		if err := ca.sandbox.Close(); err != nil {
			slog.Warn("close sandbox", "error", err)
		}
	}
	if ca.rolloutRecorder != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := ca.rolloutRecorder.Flush(ctx); err != nil {
			slog.Error("rollout remains unpersisted at agent close", "error", err)
		}
		cancel()
	}
	if ca.rolloutStore != nil {
		if err := ca.rolloutStore.Close(); err != nil {
			slog.Error("close rollout store", "error", err)
		}
	}
	if ca.sessionMgr != nil {
		ca.sessionMgr.Close()
	}
	if ca.gitWorktree != nil {
		if preserved, err := ca.gitWorktree.Cleanup(); preserved != "" {
			fmt.Fprintf(os.Stderr, "\n  Worktree preserved at: %s (has unpushed commits)\n", preserved)
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "\n  Worktree cleanup: %v\n", err)
		}
	}
}

func (ca *CovoAgent) startDreamingLoop(ctx context.Context) {
	logger := ca.baseCfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("dreaming engine started",
		"interval", ca.dreamingEngine.Config().Interval)
	ticker := time.NewTicker(ca.dreamingEngine.Config().Interval)
	defer ticker.Stop()

	ca.runDreamingSweep(ctx)

	for {
		select {
		case <-ctx.Done():
			logger.Info("dreaming engine stopped")
			return
		case <-ticker.C:
			ca.runDreamingSweep(ctx)
		}
	}
}

func (ca *CovoAgent) runDreamingSweep(ctx context.Context) {
	if ca.dreamingEngine == nil || ca.baseCfg.Logger == nil || ctx.Err() != nil {
		return
	}
	entry, err := ca.dreamingEngine.Run(ctx)
	if err != nil {
		ca.baseCfg.Logger.Warn("dreaming sweep failed", "error", err)
		return
	}
	ca.baseCfg.Logger.Info("dreaming sweep complete",
		"entries_in", entry.EntriesIn,
		"entries_out", entry.EntriesOut,
		"stale", entry.StaleFound,
		"conflicts", entry.Conflicts,
		"summary", entry.Summary)
}
