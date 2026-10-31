package contextdata

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/covoyage/covonaut/agentcore"
)

const (
	InboxName    = "covo_inbox"
	SubagentName = "covo_subagent_result"
	ProjectName  = "covo_project_context"
	Prefix       = "<untrusted_external_context>\n"
	Suffix       = "\n</untrusted_external_context>"
)

func IsSource(name string) bool {
	return name == InboxName || name == SubagentName || name == ProjectName
}

func IsMessage(message agentcore.Message) bool {
	return message.Role == agentcore.RoleUser && IsSource(message.Name) &&
		strings.HasPrefix(message.Content, Prefix) && strings.HasSuffix(message.Content, Suffix)
}

func NewMessage(name string, data any) (agentcore.Message, error) {
	if !IsSource(name) {
		return agentcore.Message{}, fmt.Errorf("unsupported external context source %q", name)
	}
	payload, err := json.Marshal(struct {
		Source string `json:"source"`
		Data   any    `json:"data"`
	}{Source: name, Data: data})
	if err != nil {
		return agentcore.Message{}, fmt.Errorf("encode external context %q: %w", name, err)
	}
	return agentcore.Message{
		Role: agentcore.RoleUser, Name: name, Content: Prefix + string(payload) + Suffix,
		Metadata: map[string]any{"covo_context_trust": "untrusted", "covo_context_source": name},
	}, nil
}
