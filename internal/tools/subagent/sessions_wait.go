package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

// waitSeen persists across tool calls within one agent instance so each
// terminal transition is reported exactly once (mailbox semantics, in the
// spirit of codex's wait_agent): a completed child is announced on the first
// wait that observes it and never re-reported afterwards.
type waitSeen struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (w *waitSeen) mark(ids []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range ids {
		w.seen[id] = true
	}
}

func (w *waitSeen) isNew(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.seen[id]
}

// isTerminalStatus reports whether a registry status ends a child's run.
func isTerminalStatus(status string) bool {
	switch status {
	case "completed", "failed", "interrupted", "orphaned":
		return true
	}
	return false
}

// BuildSessionsWaitTool builds the wait tool. It returns a STATUS SUMMARY
// (ids, tasks, states) — never full outputs: each child's result is delivered
// to the parent inbox on completion (auto-drained on the next run, or steered
// into the current run by the completion notification).
// steeringPending observes the owning agent's queue; nil disables steering wakeups.
func BuildSessionsWaitTool(registry *SubagentRegistry, steeringPending func() int64) *agentcore.Tool {
	seen := &waitSeen{seen: make(map[string]bool)}
	return &agentcore.Tool{
		Name: "sessions_wait",
		Description: strings.Join([]string{
			"Wait for sub-agent activity. Returns a STATUS SUMMARY (ids, tasks, states) —",
			"full outputs are delivered to your inbox when each agent completes.",
			"",
			"- Omit agent_ids: return as soon as any agent not yet reported to you reaches a",
			"  terminal state (completed/failed/interrupted), or on timeout with the still-running",
			"  list. Each completion is reported to you exactly once.",
			"- With agent_ids: block until ALL listed agents reach a terminal state.",
			"- Call again (without agent_ids) to keep collecting completions while other agents",
			"  keep running.",
			"- Pending steering interrupts either wait mode without cancelling the run or children.",
			"  Returns interrupted=true and reason=steering; handle the injected message before waiting again.",
		}, "\n"),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent_ids": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Agent IDs to wait for. Empty = wait for any not-yet-reported agent to finish.",
				},
				"timeout_seconds": map[string]any{
					"type":        "integer",
					"description": "Max wait time in seconds (default: 300).",
				},
			},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			var params struct {
				AgentIDs       []string `json:"agent_ids"`
				TimeoutSeconds int      `json:"timeout_seconds"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return nil, fmt.Errorf("invalid sessions_wait arguments: %w", err)
			}
			if params.TimeoutSeconds <= 0 {
				params.TimeoutSeconds = 300
			}

			deadline := time.NewTimer(time.Duration(params.TimeoutSeconds) * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(200 * time.Millisecond)
			defer tick.Stop()

			for _, id := range params.AgentIDs {
				if _, ok := registry.Get(id); !ok {
					return nil, fmt.Errorf("agent %q not found", id)
				}
			}

			for {
				if err := ctx.Err(); err != nil {
					return nil, fmt.Errorf("sessions_wait: %w", err)
				}
				// Observe, but do not drain: the agent loop owns message delivery.
				if steeringPending != nil && steeringPending() > 0 {
					result := map[string]any{
						"interrupted": true,
						"reason":      "steering",
						"running":     summarizeRuns(registry, registry.ActiveIDs()),
						"guidance":    "Handle the pending steering message before waiting again. The run and child tasks were not cancelled. " + waitGuidance,
					}
					if len(params.AgentIDs) > 0 {
						result["agents"] = summarizeRuns(registry, params.AgentIDs)
					}
					return result, nil
				}

				if len(params.AgentIDs) > 0 {
					allDone, allSucceeded := true, true
					agents := make([]map[string]any, 0, len(params.AgentIDs))
					for _, id := range params.AgentIDs {
						run, ok := registry.Get(id)
						if !ok {
							allDone = false
							continue
						}
						agents = append(agents, runSummary(run))
						allDone = allDone && isTerminalStatus(run.Status)
						allSucceeded = allSucceeded && run.Status == "completed"
					}
					if allDone {
						seen.mark(params.AgentIDs)
						return map[string]any{
							"all_finished":  true,
							"all_completed": allSucceeded,
							"all_succeeded": allSucceeded,
							"agents":        agents,
							"guidance":      waitGuidance,
						}, nil
					}
				} else {
					updated, running := splitUnseen(registry, seen)
					if len(updated) > 0 {
						ids := make([]string, len(updated))
						for i, u := range updated {
							ids[i] = u["id"].(string)
						}
						seen.mark(ids)
						return map[string]any{
							"updated":  updated,
							"running":  running,
							"guidance": waitGuidance,
						}, nil
					}
				}
				select {
				case <-deadline.C:
					result := map[string]any{
						"timed_out": true,
						"running":   summarizeRuns(registry, registry.ActiveIDs()),
						"guidance":  waitGuidance,
					}
					if len(params.AgentIDs) > 0 {
						result["agents"] = summarizeRuns(registry, params.AgentIDs)
					}
					return result, nil
				case <-tick.C:
				case <-ctx.Done():
					return nil, fmt.Errorf("sessions_wait: %w", ctx.Err())
				}
			}
		},
	}
}

const waitGuidance = "A successful wait only means the wait completed, not that child tasks succeeded. Inspect each child's status and error; all_finished includes failures and interruptions, while all_succeeded/all_completed require every child to have succeeded. Full results are delivered to your inbox; use subagents for details. Do not bypass role, scope, or approval restrictions after a child fails."

// splitUnseen partitions the registry into terminal runs not yet reported
// (updated) and still-running runs.
func splitUnseen(registry *SubagentRegistry, seen *waitSeen) (updated, running []map[string]any) {
	for _, r := range registry.List(false) {
		switch {
		case isTerminalStatus(r.Status):
			if seen.isNew(r.ID) {
				updated = append(updated, runSummary(r))
			}
		case r.Status == "running":
			running = append(running, runSummary(r))
		}
	}
	return updated, running
}

// summarizeRuns builds per-agent summaries for the given ids; missing ids
// are skipped (they may have been reaped).
func summarizeRuns(registry *SubagentRegistry, ids []string) []map[string]any {
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if r, ok := registry.Get(id); ok {
			out = append(out, runSummary(r))
		}
	}
	return out
}

func runSummary(r *SubagentRun) map[string]any {
	entry := map[string]any{
		"id":     r.ID,
		"task":   truncateRunTask(r.Task, 120),
		"status": r.Status,
		"depth":  r.Depth,
	}
	if r.EndedAt != nil {
		entry["ended_at"] = r.EndedAt.Format(time.RFC3339)
	}
	if isTerminalStatus(r.Status) {
		entry["succeeded"] = r.Status == "completed"
	}
	if r.Error != "" {
		entry["error"] = r.Error
	}
	return entry
}

// truncateRunTask caps a task description in wait summaries.
func truncateRunTask(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
