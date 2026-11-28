package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	agenttools "github.com/covoyage/covo-agent/internal/tools"
)

var credentialChoicePattern = regexp.MustCompile(`(?i)password|passphrase|secret|token|api[_ -]?key|credential|private[_ -]?key|recovery[_ -]?code|payment|credit[_ -]?card|\x{5bc6}\x{7801}|\x{53e3}\x{4ee4}|\x{5bc6}\x{94a5}|\x{4ee4}\x{724c}|\x{51ed}\x{8bc1}|\x{9a8c}\x{8bc1}\x{7801}|\x{652f}\x{4ed8}`)

func questionMentionsCredential(question agenttools.Question) bool {
	if credentialChoicePattern.MatchString(question.Header + " " + question.Text) {
		return true
	}
	for _, option := range question.Options {
		if credentialChoicePattern.MatchString(option.Label + " " + option.Description) {
			return true
		}
	}
	return false
}

func (a *covoAgentInstance) SetURLElicitationRequester(
	request func(context.Context, string, string) (json.RawMessage, error),
	complete func(context.Context, string) error,
	abandon func(string),
) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.urlRequester, a.urlCompleter, a.urlAbandoner = request, complete, abandon
	a.runtime.Current().SetMCPURLElicitationRequester(request, complete, abandon)
}

func (a *covoAgentInstance) SetFormElicitationRequester(requester func(context.Context, string, json.RawMessage) (json.RawMessage, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.formRequester = requester
	current := a.runtime.Current()
	if requester == nil {
		current.SetQuestionCallback(nil)
	} else {
		current.SetQuestionCallback(a.askForm)
	}
	current.SetMCPFormElicitationRequester(requester)
}

func (a *covoAgentInstance) askForm(ctx context.Context, question agenttools.Question) (agenttools.QuestionAnswer, error) {
	a.mu.Lock()
	requester := a.formRequester
	a.mu.Unlock()
	if requester == nil {
		return agenttools.QuestionAnswer{}, nil
	}
	properties := map[string]any{}
	title := question.Header
	if title == "" {
		title = "Answer"
	}
	var choices []string
	var options []map[string]string
	for _, option := range question.Options {
		label := strings.TrimSpace(option.Label)
		if label == "" || slices.Contains(choices, label) {
			return agenttools.QuestionAnswer{}, fmt.Errorf("ACP question options must have unique nonempty labels")
		}
		choices = append(choices, label)
		options = append(options, map[string]string{"const": label, "title": label, "description": option.Description})
	}
	response := map[string]any{"type": "string", "title": title}
	if len(options) == 0 {
		if question.Default != "" {
			response["default"] = question.Default
		}
	} else {
		if question.MultiSelect {
			response["type"] = "array"
			response["items"] = map[string]any{"anyOf": options}
		} else {
			response["oneOf"] = options
		}
		custom := map[string]any{"type": "string", "title": title + " (other)", "description": "Type your own answer"}
		allowCustom := !questionMentionsCredential(question)
		if question.Default != "" {
			if slices.Contains(choices, question.Default) {
				if question.MultiSelect {
					response["default"] = []string{question.Default}
				} else {
					response["default"] = question.Default
				}
			} else if allowCustom {
				custom["default"] = question.Default
			}
		}
		if allowCustom {
			properties["response_custom"] = custom
		}
	}
	properties["response"] = response
	schema, err := json.Marshal(map[string]any{"type": "object", "properties": properties})
	if err != nil {
		return agenttools.QuestionAnswer{}, fmt.Errorf("encode ACP question: %w", err)
	}
	message := question.Text
	if question.Header != "" {
		message = "[" + question.Header + "] " + message
	}
	raw, err := requester(ctx, message, schema)
	if err != nil {
		var unavailable interface{ ElicitationUnavailable() bool }
		if errors.As(err, &unavailable) && unavailable.ElicitationUnavailable() {
			return agenttools.QuestionAnswer{}, nil
		}
		return agenttools.QuestionAnswer{}, fmt.Errorf("ACP question: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return agenttools.QuestionAnswer{}, err
	}
	var result struct {
		Action  string          `json:"action"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return agenttools.QuestionAnswer{}, fmt.Errorf("decode ACP question response: %w", err)
	}
	switch result.Action {
	case "decline", "cancel":
		return agenttools.QuestionAnswer{}, nil
	case "accept":
	default:
		return agenttools.QuestionAnswer{}, fmt.Errorf("invalid ACP question action %q", result.Action)
	}
	var content map[string]json.RawMessage
	if len(result.Content) > 0 {
		if err := json.Unmarshal(result.Content, &content); err != nil {
			return agenttools.QuestionAnswer{}, fmt.Errorf("decode ACP answer content: %w", err)
		}
	}
	for key := range content {
		if _, ok := properties[key]; !ok {
			return agenttools.QuestionAnswer{}, fmt.Errorf("undeclared ACP question answer %q", key)
		}
	}
	answer := agenttools.QuestionAnswer{}
	if value, ok := content["response"]; ok {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return answer, fmt.Errorf("ACP question answer must not be null")
		}
		if question.MultiSelect && len(choices) > 0 {
			if err := json.Unmarshal(value, &answer.Selections); err != nil {
				return answer, fmt.Errorf("invalid ACP multi-select answer: %w", err)
			}
			seen := map[string]bool{}
			for _, selection := range answer.Selections {
				if !slices.Contains(choices, selection) || seen[selection] {
					return answer, fmt.Errorf("invalid or duplicate ACP question selection")
				}
				seen[selection] = true
			}
		} else {
			if err := json.Unmarshal(value, &answer.Text); err != nil {
				return answer, fmt.Errorf("invalid ACP text answer: %w", err)
			}
			if len(choices) > 0 && !slices.Contains(choices, answer.Text) {
				return answer, fmt.Errorf("ACP question selection was not offered")
			}
		}
	}
	if value, ok := content["response_custom"]; ok {
		var text *string
		if err := json.Unmarshal(value, &text); err != nil || text == nil {
			return answer, fmt.Errorf("invalid ACP custom answer")
		}
		if custom := strings.TrimSpace(*text); custom != "" {
			if question.MultiSelect && len(choices) > 0 {
				if !slices.Contains(answer.Selections, custom) {
					answer.Selections = append(answer.Selections, custom)
				}
			} else {
				answer.Text = custom
			}
		}
	}
	if len(answer.Selections) > 0 {
		answer.Text = strings.Join(answer.Selections, ", ")
	}
	return answer, nil
}
