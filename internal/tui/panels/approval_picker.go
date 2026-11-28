package panels

import (
	"fmt"
	"strings"
	"sync"

	"github.com/covoyage/covonaut/tui/core"
	"github.com/covoyage/covonaut/tui/terminal"
	"github.com/covoyage/covonaut/tui/theme"

	"github.com/covoyage/covo-agent/internal/i18n"
)

// ApprovalChoice is the presentation-layer result of an approval prompt.
type ApprovalChoice string

const (
	ChoiceOnce    ApprovalChoice = "once"
	ChoiceSession ApprovalChoice = "session"
	ChoiceAlways  ApprovalChoice = "always"
	ChoiceDeny    ApprovalChoice = "deny"
)

// ApprovalPicker is an inline selector for tool approval.
type ApprovalPicker struct {
	mu        sync.RWMutex
	prompt    string
	selected  int
	onChoose  func(ApprovalChoice)
	onCancel  func()
	humanOnly bool
}

type approvalOption struct {
	label string
	desc  string
}

func approvalOptions() []approvalOption {
	return []approvalOption{
		{label: i18n.T("approval.choose_short"), desc: i18n.T("approval.choose_short_desc")},
		{label: i18n.T("approval.choose_session"), desc: i18n.T("approval.choose_session_desc")},
		{label: i18n.T("approval.choose_always"), desc: i18n.T("approval.choose_always_desc")},
		{label: i18n.T("approval.deny"), desc: i18n.T("approval.deny_desc")},
	}
}

func NewApprovalPicker(prompt string, onChoose func(ApprovalChoice), onCancel func()) *ApprovalPicker {
	return &ApprovalPicker{prompt: prompt, onChoose: onChoose, onCancel: onCancel}
}

func NewHumanCheckpointPicker(prompt string, onChoose func(ApprovalChoice), onCancel func()) *ApprovalPicker {
	return &ApprovalPicker{prompt: prompt, onChoose: onChoose, onCancel: onCancel, humanOnly: true, selected: 1}
}

func (picker *ApprovalPicker) options() []approvalOption {
	if picker.humanOnly {
		return []approvalOption{{label: i18n.T("approval.human_accept"), desc: i18n.T("approval.human_accept_desc")}, {label: i18n.T("approval.deny"), desc: i18n.T("approval.deny_desc")}}
	}
	return approvalOptions()
}

const maxApprovalPromptLines = 10

func panelSurfaceStyle(palette *theme.Palette) (bg, reset string) {
	if palette != nil && palette.Semantic != nil {
		if params := theme.BgParams(palette.Semantic.UserMessageBg, palette.Mode); params != "" {
			return "\x1b[" + params + "m", "\x1b[49m"
		}
	}
	return "", ""
}

func wrapPanelText(text string, maxWidth int64, maxLines int) []string {
	if maxWidth < 8 {
		maxWidth = 8
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	rawLines := strings.Split(text, "\n")
	var wrapped []string
	for _, raw := range rawLines {
		if raw == "" {
			wrapped = append(wrapped, "")
			continue
		}
		rest := raw
		for core.VisibleWidth(rest) > maxWidth {
			chunk := core.TruncateToWidth(rest, maxWidth, "")
			if chunk == "" {
				break
			}
			wrapped = append(wrapped, chunk)
			rest = strings.TrimPrefix(rest, chunk)
		}
		if rest != "" {
			wrapped = append(wrapped, rest)
		}
	}
	if len(wrapped) == 0 {
		return []string{""}
	}
	if maxLines > 0 && len(wrapped) > maxLines {
		omitted := len(wrapped) - (maxLines - 1)
		out := append([]string(nil), wrapped[:maxLines-1]...)
		out = append(out, fmt.Sprintf("… (+%d more lines)", omitted))
		return out
	}
	return wrapped
}

func (picker *ApprovalPicker) Render(width int64) []string {
	picker.mu.RLock()
	defer picker.mu.RUnlock()

	palette := theme.CurrentPalette()
	panelWidth := int(width)
	if panelWidth < 40 {
		panelWidth = 40
	}
	innerWidth := int64(panelWidth - 4)

	panelBackground, backgroundReset := panelSurfaceStyle(palette)
	borderTop := panelBackground + palette.BorderAccent.Render("╔"+strings.Repeat("═", panelWidth-2)+"╗") + backgroundReset
	borderBottom := panelBackground + palette.BorderAccent.Render("╚"+strings.Repeat("═", panelWidth-2)+"╝") + backgroundReset
	borderLine := func(text string) string {
		if core.VisibleWidth(text) > innerWidth {
			text = core.TruncateToWidth(text, innerWidth, "…")
		}
		padding := int(innerWidth - core.VisibleWidth(text))
		if padding < 0 {
			padding = 0
		}
		return panelBackground + palette.BorderAccent.Render("║") + " " + text + strings.Repeat(" ", padding) + palette.BorderAccent.Render(" ║") + backgroundReset
	}

	title := i18n.T("approval.required")
	if picker.humanOnly {
		title = i18n.T("approval.human_required")
	}
	body := []string{
		borderTop,
		borderLine(palette.Accent.Render(title)),
	}
	for _, promptLine := range wrapPanelText(picker.prompt, innerWidth, maxApprovalPromptLines) {
		body = append(body, borderLine(palette.Dim.Render(promptLine)))
	}
	body = append(body, borderLine(""))
	for index, option := range picker.options() {
		radio := palette.Dim.Render("(○)")
		label := palette.Dim.Render(option.label)
		if index == picker.selected {
			radio = palette.Accent.Render("(●)")
			label = palette.Accent.Render(option.label)
		}
		body = append(body, borderLine("  "+radio+" "+label+"  "+palette.Dim.Render(option.desc)))
	}
	navigation := i18n.T("approval.navigation")
	if picker.humanOnly {
		navigation = i18n.T("approval.human_navigation")
	}
	body = append(body,
		borderLine(""),
		borderLine(palette.Dim.Render(navigation)),
		borderBottom,
	)
	return body
}

func (*ApprovalPicker) Invalidate() {}

func (picker *ApprovalPicker) Update(message core.Msg) core.Cmd {
	keyMessage, ok := message.(core.KeyMsg)
	if !ok {
		return nil
	}
	for _, key := range terminal.ParseKeys(keyMessage.Data) {
		switch key.Name {
		case "up":
			picker.move(-1)
		case "down":
			picker.move(1)
		case "enter":
			picker.confirm()
		case "escape":
			if picker.onCancel != nil {
				picker.onCancel()
			}
		case "y", "Y":
			picker.selectAndConfirm(0)
		case "s", "S":
			if !picker.humanOnly {
				picker.selectAndConfirm(1)
			}
		case "a", "A":
			if !picker.humanOnly {
				picker.selectAndConfirm(2)
			}
		case "n", "N", "d", "D":
			if picker.humanOnly {
				picker.selectAndConfirm(1)
			} else {
				picker.selectAndConfirm(3)
			}
		}
	}
	return nil
}

func (picker *ApprovalPicker) move(delta int) {
	picker.mu.Lock()
	defer picker.mu.Unlock()
	picker.selected += delta
	if picker.selected < 0 {
		picker.selected = len(picker.options()) - 1
	}
	if picker.selected >= len(picker.options()) {
		picker.selected = 0
	}
}

func (picker *ApprovalPicker) selectAndConfirm(index int) {
	picker.mu.Lock()
	picker.selected = index
	picker.mu.Unlock()
	picker.confirm()
}

func (picker *ApprovalPicker) confirm() {
	picker.mu.RLock()
	selected := picker.selected
	onChoose := picker.onChoose
	picker.mu.RUnlock()

	choices := []ApprovalChoice{ChoiceOnce, ChoiceSession, ChoiceAlways, ChoiceDeny}
	if picker.humanOnly {
		choices = []ApprovalChoice{ChoiceOnce, ChoiceDeny}
	}
	if onChoose != nil && selected >= 0 && selected < len(choices) {
		onChoose(choices[selected])
	}
}

var _ core.Component = (*ApprovalPicker)(nil)
var _ core.Updatable = (*ApprovalPicker)(nil)
