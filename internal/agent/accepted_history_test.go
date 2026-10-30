package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type historyMutationHook struct {
	agentcore.BaseLifecycleHook
	suppress        bool
	rejectAssistant bool
	rejectUser      bool
	rewriteUser     bool
	requestOnly     bool
}

func (h *historyMutationHook) BeforeModelCall(_ context.Context, _ *agentcore.AgentRunContext, call *agentcore.ModelCallContext) error {
	if h.requestOnly {
		call.Request.Messages = append(call.Request.Messages, agentcore.Message{Role: agentcore.RoleSystem, Content: "request-only final hook context"})
	}
	return nil
}

func (h *historyMutationHook) AfterModelCall(_ context.Context, _ *agentcore.AgentRunContext, call *agentcore.ModelCallContext) {
	call.Response.Content = "accepted rewritten output"
	call.Response.SuppressPersist = h.suppress
}
func (h *historyMutationHook) BeforeMessagePersist(_ context.Context, _ *agentcore.AgentRunContext, message *agentcore.Message) error {
	if (h.rejectAssistant && message.Role == agentcore.RoleAssistant) || (h.rejectUser && message.Role == agentcore.RoleUser) {
		return errors.New("message rejected")
	}
	if h.rewriteUser && message.Role == agentcore.RoleUser {
		message.Content = "accepted: " + message.Content
	}
	return nil
}

func historyAgentFixture(t *testing.T, hooks ...agentcore.LifecycleHook) *CovoAgent {
	t.Helper()
	t.Setenv("COVO_ROLLOUT", "true")
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: &streamMockProvider{}, ProviderName: "mock", Model: "mock",
		WorkingDir: t.TempDir(), HomeDir: t.TempDir(), ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler), LifecycleHooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ca.Close)
	return ca
}

func TestObservedHistorySeparatesRewrittenSuppressedAndRejectedGeneration(t *testing.T) {
	for _, mode := range []string{"rewrite", "suppress", "reject"} {
		t.Run(mode, func(t *testing.T) {
			ca := historyAgentFixture(t, &historyMutationHook{suppress: mode == "suppress", rejectAssistant: mode == "reject"})
			_, runErr := ca.RunDirect(context.Background(), "request")
			if (runErr != nil) != (mode == "reject") {
				t.Fatalf("execution behavior changed: %v", runErr)
			}
			snapshot, err := ca.RolloutRecorder().Rollout()
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Turns[0].MainInteraction().Response.Content != "direct-response" {
				t.Fatal("post-model hook overwrote the generated response")
			}
			history, known, err := snapshot.ObservedHistory()
			observedJSON, encodeErr := json.Marshal(history)
			stateJSON, stateErr := json.Marshal(ca.Core().State().Messages())
			if err != nil || encodeErr != nil || stateErr != nil || !known || string(observedJSON) != string(stateJSON) {
				t.Fatalf("trace is not the observed state: %v %v", known, err)
			}
			assistantCount := 0
			for _, message := range history {
				if message.Role == agentcore.RoleAssistant {
					assistantCount++
					if message.Content != "accepted rewritten output" {
						t.Fatal("generated instead of accepted content entered history")
					}
				}
			}
			if (assistantCount == 1) != (mode == "rewrite") {
				t.Fatalf("unaccepted output entered history: %d", assistantCount)
			}
		})
	}
}

func TestAcceptedPromptCapturesFinalUserTextExactlyOnceAcrossSurfaces(t *testing.T) {
	ca := historyAgentFixture(t, &historyMutationHook{rewriteUser: true})
	ca.Core().Steer(agentcore.Message{Role: agentcore.RoleUser, Content: "steered input"})
	if _, err := ca.RunDirect(context.Background(), "direct input"); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Run(context.Background(), "ordinary input"); err != nil {
		t.Fatal(err)
	}
	var expected []string
	for _, message := range ca.Core().State().Messages() {
		if message.Role == agentcore.RoleUser {
			expected = append(expected, message.Content)
		}
	}
	var recorded []string
	for _, entry := range ca.Trajectory().Snapshot() {
		if entry.Role == "user" {
			recorded = append(recorded, entry.Content)
		}
	}
	if len(recorded) != 3 || !reflect.DeepEqual(recorded, expected) {
		t.Fatalf("prompt was duplicated or captured before acceptance: recorded=%q expected=%q", recorded, expected)
	}
	for _, prompt := range recorded {
		if !strings.HasPrefix(prompt, "accepted: ") {
			t.Fatal("pre-hook prompt was recorded")
		}
	}
}

func TestRejectedMessagePromptIsAbsentFromTrajectoryAndRollout(t *testing.T) {
	ca := historyAgentFixture(t, &historyMutationHook{rejectUser: true})
	if _, err := ca.Run(context.Background(), "unique rejected user text"); err == nil {
		t.Fatal("prompt rejection disappeared")
	}
	for _, entry := range ca.Trajectory().Snapshot() {
		if entry.Role == "user" {
			t.Fatal("rejected prompt entered trajectory")
		}
	}
	snapshot, err := ca.RolloutRecorder().Rollout()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "unique rejected user text") {
		t.Fatal("rejected user text entered rollout")
	}
}

func TestSupersededAgentCannotPublishCurrentHistory(t *testing.T) {
	ca := historyAgentFixture(t)
	if err := ca.CaptureObservedHistory("current"); err != nil {
		t.Fatal(err)
	}
	old := agentcore.New(agentcore.Config{})
	defer old.Close()
	ca.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleSystem, Content: "not observed by old agent"})
	hook := &acceptedHistoryHook{ca: ca}
	hook.AfterAgentRun(context.Background(), &agentcore.AgentRunContext{Agent: old}, "", nil)
	snapshot, err := ca.RolloutRecorder().Rollout()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.History) != 1 {
		t.Fatal("late old-agent callback published a new current-state revision")
	}
}

func TestFinalRequestHookContextDoesNotBecomeObservedHistory(t *testing.T) {
	ca := historyAgentFixture(t, &historyMutationHook{requestOnly: true})
	if _, err := ca.RunDirect(context.Background(), "input"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ca.RolloutRecorder().Rollout()
	if err != nil {
		t.Fatal(err)
	}
	request := snapshot.Turns[0].MainInteraction().Request
	if request.Messages[len(request.Messages)-1].Content != "request-only final hook context" {
		t.Fatal("rollout recorded a pre-hook request")
	}
	history, known, err := snapshot.ObservedHistory()
	if err != nil || !known {
		t.Fatal(err)
	}
	for _, message := range history {
		if message.Content == "request-only final hook context" {
			t.Fatal("request-only context became accepted state")
		}
	}
}
