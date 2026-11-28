package compression

import (
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestCompactionFocusUsesVisibleHumanText(t *testing.T) {
	message := agentcore.Message{Role: agentcore.RoleUser, Blocks: []agentcore.ContentBlock{
		{Kind: agentcore.BlockKindText, Text: "actual task"},
		{Kind: agentcore.BlockKindText, Text: "synthetic context", Audience: []agentcore.Role{agentcore.RoleAssistant}},
		{Kind: agentcore.BlockKindText, Text: "UI-only data", Audience: []agentcore.Role{agentcore.RoleUser}},
	}}
	if got := extractLastUserInstruction([]agentcore.Message{message}); got != "actual task" {
		t.Fatalf("annotated context became compaction task: %q", got)
	}
}
