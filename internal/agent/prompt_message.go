package agent

import (
	"context"
	"fmt"

	"github.com/covoyage/covonaut/agentcore"
)

type promptMessageKey struct{}

func (ca *CovoAgent) RunWithMessage(ctx context.Context, message agentcore.Message) (string, error) {
	if message.Role != agentcore.RoleUser || message.Name != "" || len(message.ToolCalls) != 0 || message.ToolCallID != "" {
		return "", fmt.Errorf("rich prompt must be an ordinary user message")
	}
	input, supported := any(message).(interface{ UserInputText() string })
	if !supported {
		return "", fmt.Errorf("rich prompt audience semantics require the coordinated covonaut ACP SDK")
	}
	return ca.Run(context.WithValue(ctx, promptMessageKey{}, message.Clone()), input.UserInputText())
}
