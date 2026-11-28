package commands

import (
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/agent"
	toolssubagent "github.com/covoyage/covo-agent/internal/tools/subagent"
	agentui "github.com/covoyage/covo-agent/internal/tui"
	"github.com/covoyage/covonaut/tui/chat"
)

// openSubagentView switches the TUI to a spawned sub-agent's live transcript
// view (opencode-style "switch to the subagent view"). Called from the
// dashboard picker when the user selects a "subagent:<id>" entry.
//
// Interaction model:
//   - while the child runs, the transcript refreshes every 500ms;
//   - esc/q/p returns to the main agent view (the overlay closes);
//   - left/right jumps to the previous/next sub-agent's view.
func (s *interactiveSession) openSubagentView(id string) {
	mgr := s.agentRuntime.Current()
	if mgr == nil {
		return
	}
	views := mgr.SubagentViews()
	if _, ok := views.Get(id); !ok {
		return
	}
	// Close any previously open sub-agent view first so sibling navigation
	// never leaks overlays or 500ms refresh ticker goroutines.
	s.closeActiveSubagentView()

	var (
		mu     sync.Mutex
		closed bool
		gen    int // panel generation; bumped on sibling switch
		ov     chat.OverlayRef
	)
	closePanel := func() {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		gen++
		toClose := ov
		ov = nil
		mu.Unlock()
		s.clearSubagentViewOpen(id)
		if toClose != nil {
			loadUIBus().ClosePanel(toClose)
		}
	}
	s.setSubagentViewOpen(id, closePanel)
	open := func(entryID string) {
		e, ok := views.Get(entryID)
		if !ok {
			return
		}
		liveRegistry := func() *toolssubagent.SubagentRegistry {
			if mgr := s.agentRuntime.Current(); mgr != nil {
				return mgr.SubagentRegistry()
			}
			return nil
		}
		panel := agentui.NewSubagentViewPanel(e, closePanel, func(dir int) {
			// Sibling navigation: prev/next in spawn order, then reopen.
			entries := views.List()
			if len(entries) == 0 {
				return
			}
			idx := -1
			for i, en := range entries {
				if en.ID() == entryID {
					idx = i
					break
				}
			}
			if idx < 0 {
				return
			}
			next := (idx + dir + len(entries)) % len(entries)
			closePanel()
			go s.openSubagentView(entries[next].ID())
		},
			func(msg string) bool { // steer: deliver input to the running child
				if r := liveRegistry(); r != nil {
					return r.SendInput(entryID, msg)
				}
				return false
			},
			func() bool { // interrupt the running child
				if r := liveRegistry(); r != nil {
					return r.Interrupt(entryID)
				}
				return false
			})
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		gen++ // invalidate the previous panel's refresh ticker
		if ov != nil {
			loadUIBus().ClosePanel(ov)
		}
		ov = loadUIBus().ShowPanel(panel, 90, 90)
	}
	open(id)

	// Live refresh: re-render while the viewed child is running so its
	// transcript streams into the panel. Exits when the panel is closed or
	// replaced by a sibling switch.
	mu.Lock()
	myGen := gen
	mu.Unlock()
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			mu.Lock()
			done := closed || gen != myGen
			mu.Unlock()
			if done {
				return
			}
			e, ok := views.Get(id)
			if !ok || !e.Live() {
				continue // completed views are static; no refresh needed
			}
			if host := loadUIBus().Host(); host != nil {
				host.RequestRender()
			}
		}
	}()
}

// currentSubagentViews returns the current agent's subagent view registry,
// or nil when no agent is active.
func (s *interactiveSession) currentSubagentViews() *agent.SubagentViewRegistry {
	if s.agentRuntime == nil {
		return nil
	}
	mgr := s.agentRuntime.Current()
	if mgr == nil {
		return nil
	}
	return mgr.SubagentViews()
}

// cycleSubagentView is the codex-style fast-switch entry point bound to
// alt+left/alt+right: from the main view it opens the first (dir>0) or last
// (dir<0) sub-agent view; while a view is open it cycles through siblings.
func (s *interactiveSession) cycleSubagentView(dir int) {
	views := s.currentSubagentViews()
	if views == nil {
		return
	}
	entries := views.List()
	if len(entries) == 0 {
		loadUIBus().PrintSystem("no sub-agents in this session")
		return
	}

	s.subagentViewMu.Lock()
	current := s.subagentViewOpenID
	s.subagentViewMu.Unlock()

	idx := -1
	if current != "" {
		for i, e := range entries {
			if e.ID() == current {
				idx = i
				break
			}
		}
	}
	var target string
	if idx < 0 {
		// Not currently viewing: next opens the first, prev the last.
		if dir > 0 {
			target = entries[0].ID()
		} else {
			target = entries[len(entries)-1].ID()
		}
	} else {
		target = entries[(idx+dir+len(entries))%len(entries)].ID()
	}
	s.openSubagentView(target)
}

func (s *interactiveSession) setSubagentViewOpen(id string, closer func()) {
	s.subagentViewMu.Lock()
	s.subagentViewOpenID = id
	s.subagentViewClose = closer
	s.subagentViewMu.Unlock()
}

func (s *interactiveSession) closeActiveSubagentView() {
	s.subagentViewMu.Lock()
	closer := s.subagentViewClose
	s.subagentViewClose = nil
	s.subagentViewOpenID = ""
	s.subagentViewMu.Unlock()
	if closer != nil {
		closer()
	}
}

func (s *interactiveSession) clearSubagentViewOpen(id string) {
	s.subagentViewMu.Lock()
	if s.subagentViewOpenID == id {
		s.subagentViewOpenID = ""
		s.subagentViewClose = nil
	}
	s.subagentViewMu.Unlock()
}

var subagentIDRe = subagentIDPattern()

func subagentIDPattern() *regexp.Regexp {
	return regexp.MustCompile(`"(?:subagent_)?id"\s*:\s*"((?:sub|agent)-\d+)"`)
}

// resolveSubagentClickTarget picks what clicking a sessions_spawn /
// sessions_spawn_batch tool row should open: a single resolved subagent ID
// ("open"), the dashboard chooser ("dashboard"), or "" to fall through.
func resolveSubagentClickTarget(detail string, views *agent.SubagentViewRegistry) (action string, id string) {
	if views == nil {
		return "", ""
	}
	// 1) Result JSON carries explicit subagent id(s) (sync, background, or batch).
	seen := make(map[string]bool)
	var matched []string
	for _, m := range subagentIDRe.FindAllStringSubmatch(detail, -1) {
		if len(m) >= 2 && !seen[m[1]] {
			if _, ok := views.Get(m[1]); ok {
				seen[m[1]] = true
				matched = append(matched, m[1])
			}
		}
	}
	if len(matched) == 1 {
		return "open", matched[0]
	}
	if len(matched) > 1 {
		return "dashboard", ""
	}
	// 2) Still-running row (no result yet): prefer live children.
	all := views.List()
	var live []*agent.SubagentViewEntry
	for _, e := range all {
		if e.Live() {
			live = append(live, e)
		}
	}
	if len(live) == 1 {
		return "open", live[0].ID()
	}
	if len(live) > 1 {
		return "dashboard", ""
	}
	// 3) Completed fallback when detail omitted an explicit id.
	if len(all) == 1 {
		return "open", all[0].ID()
	}
	if len(all) > 1 {
		return "dashboard", ""
	}
	return "", ""
}

// installSubagentViewClickHandler wires the chat-history tool-row click hook:
// clicking a sessions_spawn / sessions_spawn_batch tool row opens the
// corresponding sub-agent transcript view (or dashboard chooser when multiple
// children apply). Clicks without any resolvable view fall through.
func (s *interactiveSession) installSubagentViewClickHandler() {
	if s.app == nil || s.app.History() == nil {
		return
	}
	s.app.History().SetToolLineClickHandler(func(meta, argPreview, statusText, detail string) bool {
		if !strings.Contains(meta, "sessions_spawn") {
			return false
		}
		action, id := resolveSubagentClickTarget(detail, s.currentSubagentViews())
		switch action {
		case "open":
			go s.openSubagentView(id)
			return true
		case "dashboard":
			go s.openDashboard()
			return true
		default:
			return false
		}
	})
}
