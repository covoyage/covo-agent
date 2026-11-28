package acp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	agenttools "github.com/covoyage/covo-agent/internal/tools"
	"github.com/covoyage/covo-agent/internal/tools/planning"
)

func TestACPFormAnswersAndDefaultsSurviveRuntimeReplacement(t *testing.T) {
	factory := parityACPFactory(t)
	created, err := factory.CreateAgentWithOptions(t.Context(), "forms", t.TempDir(), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	instance := created.(*covoAgentInstance)
	defer instance.Close()
	calls := 0
	instance.SetFormElicitationRequester(func(_ context.Context, message string, raw json.RawMessage) (json.RawMessage, error) {
		calls++
		var schema struct {
			Properties map[string]struct {
				Items struct {
					AnyOf []struct {
						Description string `json:"description"`
					} `json:"anyOf"`
				} `json:"items"`
				Default json.RawMessage `json:"default"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(message, "[Scope] ") || len(schema.Properties["response"].Items.AnyOf) != 2 ||
			schema.Properties["response"].Items.AnyOf[0].Description != "First choice" || string(schema.Properties["response"].Default) != `["A"]` {
			t.Fatalf("rich form information lost: %s", raw)
		}
		return json.RawMessage(`{"action":"accept","content":{"response":["A","B"],"response_custom":"C"}}`), nil
	})
	for i := 0; i < 2; i++ {
		tool, ok := instance.Core().GetTool("clarify")
		if !ok {
			t.Fatal("clarify was not registered")
		}
		out, err := tool.Func(t.Context(), json.RawMessage(`{"question":"Choose scope","header":"Scope","options":[{"label":"A","description":"First choice"},{"label":"B"}],"multi_select":true,"default_choice":"A"}`))
		if err != nil || out.(map[string]any)["response"] != "A, B, C" || len(out.(map[string]any)["responses"].([]string)) != 3 {
			t.Fatalf("multi-select result: %#v %v", out, err)
		}
		if i == 0 {
			if err := instance.SetEffortContext(t.Context(), "high"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls != 2 {
		t.Fatal("replacement lost form callback")
	}
	for _, action := range []string{"decline", "cancel", "accept"} {
		instance.SetFormElicitationRequester(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"action":"` + action + `"}`), nil
		})
		tool, _ := instance.Core().GetTool("ask_user")
		out, err := tool.Func(t.Context(), json.RawMessage(`{"question":"Choose scope","default":"safe"}`))
		if err != nil || out.(map[string]any)["response"] != "safe" || out.(map[string]any)["used_default"] != true {
			t.Fatalf("intentional decline/empty answer lost default: %#v %v", out, err)
		}
	}
	instance.SetFormElicitationRequester(nil)
	tool, _ := instance.Core().GetTool("ask_user")
	if _, err := tool.Func(t.Context(), json.RawMessage(`{"question":"Choose scope","default":"safe"}`)); err != nil {
		t.Fatal("disabling forms broke headless defaults", err)
	}
}

func TestACPFormFailuresNeverBecomeDefaults(t *testing.T) {
	factory := parityACPFactory(t)
	created, err := factory.CreateAgentWithOptions(t.Context(), "forms-errors", t.TempDir(), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	instance := created.(*covoAgentInstance)
	defer instance.Close()
	for _, result := range []string{`{"action":"unknown"}`, `{"action":"accept","content":{"response":1}}`,
		`{"action":"accept","content":{"response":"unoffered"}}`, `{"action":"accept","content":{"response":null}}`} {
		instance.SetFormElicitationRequester(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(result), nil
		})
		for _, name := range []string{"ask_user", "clarify"} {
			tool, _ := instance.Core().GetTool(name)
			raw := json.RawMessage(`{"question":"Choose scope","options":["A","B"],"default":"A"}`)
			if name == "clarify" {
				raw = json.RawMessage(`{"question":"Choose scope","choices":["A","B"],"default_choice":"A"}`)
			}
			if out, err := tool.Func(t.Context(), raw); err == nil || out != nil {
				t.Fatalf("invalid protocol answer became default: %s %#v", result, out)
			}
		}
	}
	instance.SetFormElicitationRequester(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("transport failed")
	})
	tool, _ := instance.Core().GetTool("ask_user")
	if _, err := tool.Func(t.Context(), json.RawMessage(`{"question":"Choose scope","default":"A"}`)); err == nil {
		t.Fatal("transport failure became default")
	}
}

func TestACPFormCustomAnswerOverridesSingleSelection(t *testing.T) {
	instance := &covoAgentInstance{formRequester: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"action":"accept","content":{"response":"A","response_custom":"custom choice"}}`), nil
	}}
	answer, err := instance.askForm(t.Context(), agenttools.Question{Text: "Choose scope", Options: []planning.ClarifyOption{{Label: "A"}}})
	if err != nil || answer.Text != "custom choice" {
		t.Fatalf("free-form answer was discarded: %+v %v", answer, err)
	}
}

func TestACPFormCredentialWordedSelectOmitsCustomInput(t *testing.T) {
	var seenSchema map[string]any
	instance := &covoAgentInstance{formRequester: func(_ context.Context, _ string, schema json.RawMessage) (json.RawMessage, error) {
		if err := json.Unmarshal(schema, &seenSchema); err != nil {
			t.Fatal(err)
		}
		return json.RawMessage(`{"action":"accept","content":{"response":"JWT Token"}}`), nil
	}}
	answer, err := instance.askForm(t.Context(), agenttools.Question{
		Text:    "Which token format should we use?",
		Options: []planning.ClarifyOption{{Label: "JWT Token"}, {Label: "OAuth"}},
	})
	if err != nil || answer.Text != "JWT Token" {
		t.Fatalf("credential-worded closed select failed: %+v %v", answer, err)
	}
	props, _ := seenSchema["properties"].(map[string]any)
	if _, hasCustom := props["response_custom"]; hasCustom {
		t.Fatalf("credential-worded select must omit free-text response_custom: %#v", props)
	}
}

