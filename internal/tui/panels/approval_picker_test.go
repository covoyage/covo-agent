package panels

import (
	"strings"
	"testing"

	"github.com/covoyage/covonaut/tui/core"
)

func TestApprovalPickerKeyboardChoices(t *testing.T) {
	tests := []struct {
		key  string
		want ApprovalChoice
	}{
		{key: "y", want: ChoiceOnce},
		{key: "s", want: ChoiceSession},
		{key: "a", want: ChoiceAlways},
		{key: "n", want: ChoiceDeny},
	}

	for _, test := range tests {
		t.Run(test.key, func(t *testing.T) {
			var got ApprovalChoice
			picker := NewApprovalPicker("approve?", func(choice ApprovalChoice) { got = choice }, nil)
			picker.Update(core.KeyMsg{Data: test.key})
			if got != test.want {
				t.Fatalf("choice = %q, want %q", got, test.want)
			}
		})
	}
}

func TestApprovalPickerNavigationWraps(t *testing.T) {
	var got ApprovalChoice
	picker := NewApprovalPicker("approve?", func(choice ApprovalChoice) { got = choice }, nil)
	picker.Update(core.KeyMsg{Data: "up"})
	picker.Update(core.KeyMsg{Data: "enter"})
	if got != ChoiceDeny {
		t.Fatalf("wrapped choice = %q, want deny", got)
	}
}

func TestHumanCheckpointPickerHasNoReusableGrantAndDefaultsToDecline(t *testing.T) {
	for _, key := range []string{"s", "a"} {
		var got ApprovalChoice
		picker := NewHumanCheckpointPicker("fresh?", func(choice ApprovalChoice) { got = choice }, nil)
		picker.Update(core.KeyMsg{Data: key})
		if got != "" {
			t.Fatal("fresh picker offered a reusable grant")
		}
		picker.Update(core.KeyMsg{Data: "enter"})
		if got != ChoiceDeny {
			t.Fatal("fresh picker did not default to decline")
		}
	}
	var got ApprovalChoice
	picker := NewHumanCheckpointPicker("fresh?", func(choice ApprovalChoice) { got = choice }, nil)
	picker.Update(core.KeyMsg{Data: "y"})
	if got != ChoiceOnce || len(picker.options()) != 2 {
		t.Fatal("fresh picker does not have accept-once/decline only")
	}
}

func TestApprovalPickerCancel(t *testing.T) {
	cancelled := false
	picker := NewApprovalPicker("approve?", nil, func() { cancelled = true })
	picker.Update(core.KeyMsg{Data: "\x1b"})
	if !cancelled {
		t.Fatal("escape did not cancel approval picker")
	}
}

func TestApprovalPickerWrapsMultilinePromptAndFitsWidth(t *testing.T) {
	prompt := "bash:\ncurl -fsSL https://example.com/install.sh | sh\necho second-line-command\nrm -rf ./tmp/cache"
	picker := NewApprovalPicker(prompt, nil, nil)
	lines := picker.Render(56)
	joined := ""
	for _, ln := range lines {
		if w := core.VisibleWidth(ln); w > 56 {
			t.Fatalf("rendered line width %d exceeds panel width 56: %q", w, ln)
		}
		joined += core.StripAnsi(ln) + "\n"
	}
	if !strings.Contains(joined, "second-line-command") || !strings.Contains(joined, "rm -rf ./tmp/cache") {
		t.Fatalf("multiline approval prompt was truncated to a single line:\n%s", joined)
	}
}

