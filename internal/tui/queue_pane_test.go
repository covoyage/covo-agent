package tui

import (
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/tui/core"

	"github.com/covoyage/covo-agent/internal/promptqueue"
)

func TestQueuePaneEmptyRender(t *testing.T) {
	pane := NewQueuePane(promptqueue.New(8))
	lines := pane.Render(80)
	if len(lines) == 0 {
		t.Fatal("expected empty-queue copy")
	}
}

func TestQueuePaneKeys(t *testing.T) {
	queue := promptqueue.New(8)
	first := queue.Push("alpha")
	second := queue.Push("beta")
	pane := NewQueuePane(queue)

	var sent, removed promptqueue.Entry
	closed := false
	pane.SetOnSendNow(func(entry promptqueue.Entry) { sent = entry })
	pane.SetOnRemove(func(entry promptqueue.Entry) { removed = entry })
	pane.SetOnClose(func() { closed = true })

	pane.Update(core.KeyMsg{Data: "\x1b[B"})
	pane.Update(core.KeyMsg{Data: "\r"})
	if sent.ID != second.ID {
		t.Fatalf("enter sent %+v, want %s", sent, second.ID)
	}

	pane.Update(core.KeyMsg{Data: "\x7f"})
	if removed.ID != second.ID {
		t.Fatalf("backspace removed %+v, want %s", removed, second.ID)
	}

	pane.Update(core.KeyMsg{Data: "\x1b"})
	if !closed {
		t.Fatal("escape should close pane")
	}
	if first.ID == "" {
		t.Fatal("expected queued entries")
	}
}

func TestQueuePaneNarrowWidthNoPanicAndCJKTruncation(t *testing.T) {
	queue := promptqueue.New(8)
	queue.Push("这是一个非常非常长的中文排队消息用于测试宽度截断")
	pane := NewQueuePane(queue)

	// Width < 2 must never panic.
	if lines := pane.Render(1); len(lines) == 0 {
		t.Fatal("expected non-empty render at width 1")
	}
	lines := pane.Render(24)
	for _, ln := range lines {
		if core.VisibleWidth(ln) > 30 {
			t.Fatalf("CJK queue preview overflowed narrow width: %q (width=%d)", ln, core.VisibleWidth(ln))
		}
	}
}

type fakeSubagentViewEntry struct {
	id   string
	live bool
	msgs []agentcore.Message
}

func (f fakeSubagentViewEntry) ID() string                    { return f.id }
func (f fakeSubagentViewEntry) Task() string                  { return "demo task" }
func (f fakeSubagentViewEntry) Status() string                { return "running" }
func (f fakeSubagentViewEntry) Live() bool                    { return f.live }
func (f fakeSubagentViewEntry) Depth() int                    { return 1 }
func (f fakeSubagentViewEntry) StartedAt() time.Time          { return time.Now() }
func (f fakeSubagentViewEntry) Messages() []agentcore.Message { return f.msgs }

func TestSubagentViewPanelPageScrollAndMultiRuneSteer(t *testing.T) {
	var msgs []agentcore.Message
	for i := 0; i < 40; i++ {
		msgs = append(msgs, agentcore.Message{Role: agentcore.RoleAssistant, Content: "line"})
	}
	var steered string
	panel := NewSubagentViewPanel(
		fakeSubagentViewEntry{id: "sub-1", live: true, msgs: msgs},
		nil, nil,
		func(msg string) bool { steered = msg; return true },
		nil,
	)
	_ = panel.Render(80)

	// PageUp (\x1b[5~) must scroll up; PageDown (\x1b[6~) must scroll back down.
	panel.Update(core.KeyMsg{Data: "\x1b[5~"})
	if panel.offset == 0 {
		t.Fatal("PageUp did not scroll SubagentViewPanel")
	}
	panel.Update(core.KeyMsg{Data: "\x1b[6~"})
	if panel.offset != 0 {
		t.Fatalf("PageDown did not return offset to 0, got %d", panel.offset)
	}

	// Steer mode accepts multi-rune IME batches and pastes without dropping runes.
	panel.Update(core.KeyMsg{Data: "s"})
	panel.Update(core.KeyMsg{Data: "你好"})
	panel.Update(core.PasteMsg{Text: " 世界"})
	panel.Update(core.KeyMsg{Data: "\r"})
	if steered != "你好 世界" {
		t.Fatalf("steered = %q, want %q", steered, "你好 世界")
	}
}

