package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/tools/fileops"
	"github.com/covoyage/covonaut/agentcore"
)

type transitionTestProvider struct {
	calls    atomic.Int64
	complete func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error)
}

func (p *transitionTestProvider) Complete(ctx context.Context, request *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	p.calls.Add(1)
	if p.complete != nil {
		return p.complete(ctx, request)
	}
	return &agentcore.ProviderResponse{Content: `{"active_task":"continue original human task","completed_actions":"work preserved"}`}, nil
}
func (*transitionTestProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	out := make(chan agentcore.StreamDelta, 1)
	out <- agentcore.StreamDelta{Done: true, Content: "done"}
	close(out)
	return out, nil
}

func transitionRuntime(t *testing.T, overrides ...func(*agent.CovoAgentConfig)) (*AgentRuntime, *agent.CovoAgent, *transitionTestProvider, AgentRequest) {
	t.Helper()
	provider := &transitionTestProvider{}
	home, work := t.TempDir(), t.TempDir()
	config := agent.CovoAgentConfig{HomeDir: home, WorkingDir: work, ToolProfile: "minimal", Logger: slog.New(slog.DiscardHandler)}
	for _, override := range overrides {
		override(&config)
	}
	factory := NewAgentFactory(config, nil)
	request := AgentRequest{Mode: agent.ModeGeneral, Provider: provider, ProviderName: "mock", Model: "old", ContextLength: 128000}
	initial, err := factory.New(request)
	if err != nil {
		t.Fatal(err)
	}
	initial.SessionManager().EnsureCurrentSession(context.Background(), work)
	initial.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleSystem, Content: "small original system"})
	for i := range 24 {
		content := "old short turn"
		if i >= 6 && i < 20 {
			content = strings.Repeat("earlier work ", 1800)
		}
		role := agentcore.RoleUser
		if i%2 == 1 {
			role = agentcore.RoleAssistant
		}
		initial.Core().State().AddMessage(agentcore.Message{Role: role, Content: content})
	}
	if err := initial.Core().SaveState(context.Background(), initial.SessionManager().CurrentID()); err != nil {
		t.Fatal(err)
	}
	runtime := NewAgentRuntime(factory, initial)
	t.Cleanup(runtime.Close)
	request.Model = "target"
	request.ContextLength = 16000
	request.Provider = &transitionTestProvider{}
	return runtime, initial, provider, request
}

func hasTransitionSDK(core *agentcore.Agent) bool {
	_, ok := any(core).(interface {
		PreviewModelRequest(context.Context, []agentcore.Message) (*agentcore.ProviderRequest, error)
	})
	return ok
}

func TestModelTransitionUsesOldProviderAndFitsBeforePublication(t *testing.T) {
	runtime, old, source, request := transitionRuntime(t)
	supported := hasTransitionSDK(old.Core())
	session := old.SessionManager().CurrentID()
	baseline := old.Core().State().Snapshot()
	replacement, err := runtime.Replace(request, true)
	if !supported {
		if !errors.Is(err, agent.ErrModelTransitionSDK) || runtime.Current() != old {
			t.Fatal("old published SDK did not reject unsupported transition")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if source.calls.Load() == 0 || request.Provider.(*transitionTestProvider).calls.Load() != 0 {
		t.Fatal("transition used target provider instead of the old compressor")
	}
	if !replacement.Agent.UsesTransitionBudget() || replacement.Agent.SessionManager().CurrentID() != session {
		t.Fatal("transition lost budget guard or session identity")
	}
	if agentcore.EstimateMessagesTokens(replacement.Core.State().Messages()) >= agentcore.EstimateMessagesTokens(baseline.Messages) {
		t.Fatal("history did not shrink")
	}
	persisted, err := replacement.Agent.SessionManager().LoadSession(context.Background(), session)
	expectedJSON, _ := json.Marshal(replacement.Core.State().Messages())
	persistedJSON, _ := json.Marshal(persisted.Messages)
	var expectedValue, persistedValue any
	if err := json.Unmarshal(expectedJSON, &expectedValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(persistedJSON, &persistedValue); err != nil {
		t.Fatal(err)
	}
	if err != nil || !reflect.DeepEqual(persistedValue, expectedValue) {
		t.Fatal("published transition did not durably replace its history")
	}
	if _, err := replacement.Core.Run(context.Background(), "continue human task"); err != nil {
		t.Fatal(err)
	}
}

func TestFailedModelTransitionPreservesOldHistoryHooksAndProvider(t *testing.T) {
	for _, failure := range []string{"provider-error", "summary-overflow", "invalid-summary", "larger-summary", "cancel", "phase-roundtrip", "session-roundtrip", "history-change"} {
		t.Run(failure, func(t *testing.T) {
			runtime, old, source, request := transitionRuntime(t)
			baseline := old.Core().State().Snapshot()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cause := errors.New("summary unavailable")
			source.complete = func(_ context.Context, _ *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
				switch failure {
				case "provider-error":
					return nil, cause
				case "summary-overflow":
					return nil, errors.New("maximum context length exceeded")
				case "invalid-summary":
					return &agentcore.ProviderResponse{Content: "not json"}, nil
				case "larger-summary":
					data, _ := json.Marshal(map[string]string{"active_task": strings.Repeat("oversized summary ", 60000)})
					return &agentcore.ProviderResponse{Content: string(data)}, nil
				case "cancel":
					cancel()
				case "phase-roundtrip":
					old.SetExecutionPhase(agent.PhasePlan)
					old.SetExecutionPhase(agent.PhaseAct)
				case "session-roundtrip":
					id := old.SessionManager().CurrentID()
					old.SessionManager().SetCurrentSessionID("other")
					old.SessionManager().SetCurrentSessionID(id)
				case "history-change":
					old.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "new concurrent input"})
				}
				return &agentcore.ProviderResponse{Content: `{"active_task":"original"}`}, nil
			}
			if _, err := runtime.ReplaceContext(ctx, request, true); err == nil {
				t.Fatal("failed/stale transition was published")
			}
			if runtime.Current() != old || runtime.Core() != old.Core() || old.Config().Model != "old" {
				t.Fatal("failure discarded old instance")
			}
			if failure != "history-change" && !reflect.DeepEqual(old.State().Snapshot(), baseline) {
				t.Fatal("failed preparation rewrote old history")
			}
			marker := filepath.Join(old.WorkDir(), "after-failure")
			old.Core().RegisterTools(fileops.BuildAppendFileTool())
			old.SetPermissionChecker(func(context.Context, string, []byte) bool { return true })
			arguments, err := json.Marshal(map[string]string{"file_path": marker, "content": "new content"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := old.Core().InvokeTool(context.Background(), "append_file", arguments); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatal("old tools no longer work after discarded candidate")
			}
			if len(old.HunkTracker().GetFileHistory(marker)) == 0 {
				t.Fatal("failed candidate stole the old file-write observer")
			}
		})
	}
}

func TestModelTransitionUsesConfiguredAuxiliaryCompressor(t *testing.T) {
	aux := &transitionTestProvider{}
	runtime, old, source, request := transitionRuntime(t, func(config *agent.CovoAgentConfig) {
		config.Auxiliary = &agent.AuxiliaryConfig{Compression: &agent.AuxiliaryModelConfig{Provider: "aux-provider", Model: "aux-model"}}
		config.AuxiliaryProviderBuilder = func(string, string, string) (agentcore.Provider, error) { return aux, nil }
	})
	replacement, err := runtime.Replace(request, true)
	if !hasTransitionSDK(old.Core()) {
		if !errors.Is(err, agent.ErrModelTransitionSDK) {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if aux.calls.Load() == 0 || source.calls.Load() != 0 || replacement.Agent == old {
		t.Fatal("configured auxiliary compression was not used exclusively")
	}
}

func TestModeTransitionRebasesOnlyKnownOwnedSystemPrompt(t *testing.T) {
	runtime, old, _, request := transitionRuntime(t)
	const retainedNote = "\n\n[Note: retained compaction context]"
	old.State().ReplaceMessages([]agentcore.Message{{Role: agentcore.RoleSystem, Content: old.Config().SystemPrompt + retainedNote}, {Role: agentcore.RoleUser, Content: "keep user task"}})
	request.Model = old.Config().Model
	request.Mode = agent.ModeCode
	request.ContextLength = 128000
	replacement, err := runtime.Replace(request, true)
	if !hasTransitionSDK(old.Core()) {
		if !errors.Is(err, agent.ErrModelTransitionSDK) {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	messages := replacement.Core.State().Messages()
	if messages[0].Content != replacement.Agent.Config().SystemPrompt+retainedNote || messages[1].Content != "keep user task" {
		t.Fatal("new mode lost its own prompt or discarded user history")
	}
}

func TestModelTransitionPersistenceFailureDoesNotPublishOrLoseOldDiskHistory(t *testing.T) {
	runtime, old, _, request := transitionRuntime(t)
	session := old.SessionManager().CurrentID()
	baseline, err := old.SessionManager().LoadSession(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.SessionManager().DB().DB().Exec(`CREATE TRIGGER reject_transition BEFORE INSERT ON messages WHEN new.payload_json IS NOT NULL BEGIN SELECT RAISE(ABORT,'storage offline'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Replace(request, true); err == nil {
		t.Fatal("failed persistence published a candidate")
	}
	if runtime.Current() != old {
		t.Fatal("storage failure closed the old instance")
	}
	persisted, err := old.SessionManager().LoadSession(context.Background(), session)
	if err != nil || !reflect.DeepEqual(persisted.Messages, baseline.Messages) {
		t.Fatal("failed snapshot replacement changed persisted old history")
	}
}

func TestModelTransitionAccountsForPreparedSchemasBeforePayingForSummary(t *testing.T) {
	runtime, old, source, request := transitionRuntime(t)
	runtime.SetPrepare(func(candidate *agent.CovoAgent) {
		candidate.Core().RegisterTools(&agentcore.Tool{Name: "read", Description: strings.Repeat("large schema description ", 5000), Parameters: map[string]any{"type": "object"}})
	})
	if _, err := runtime.Replace(request, true); err == nil {
		t.Fatal("oversized prepared target schemas were not measured")
	}
	if runtime.Current() != old || source.calls.Load() != 0 {
		t.Fatal("impossible schema budget published or caused unnecessary paid compaction")
	}
}

func TestModelTransitionPanicReleasesLeaseAndRuntimeLock(t *testing.T) {
	runtime, old, source, request := transitionRuntime(t)
	if !hasTransitionSDK(old.Core()) {
		if _, err := runtime.Replace(request, true); !errors.Is(err, agent.ErrModelTransitionSDK) {
			t.Fatal(err)
		}
		return
	}
	cause := errors.New("summary panic")
	source.complete = func(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) { panic(cause) }
	var recovered any
	func() { defer func() { recovered = recover() }(); runtime.Replace(request, true) }()
	if recovered != cause || runtime.Current() != old {
		t.Fatal("panic was masked or published a candidate")
	}
	source.complete = nil
	if _, err := runtime.Replace(request, true); err != nil {
		t.Fatalf("panic leaked a lease/runtime lock: %v", err)
	}
}

func TestModelTransitionRejectsBusyAndPreservesFallbackCapacity(t *testing.T) {
	runtime, old, _, request := transitionRuntime(t)
	old.Core().State().SetStatus(agentcore.StatusRunning)
	if _, err := runtime.Replace(request, true); err == nil || runtime.Current() != old {
		t.Fatal("busy transition was not rejected")
	}
	old.Core().State().SetStatus(agentcore.StatusIdle)
	old.Core().State().ReplaceMessages([]agentcore.Message{{Role: agentcore.RoleUser, Content: "short context"}})
	request.ContextLength = 0
	replacement, err := runtime.Replace(request, true)
	if !hasTransitionSDK(old.Core()) {
		if !errors.Is(err, agent.ErrModelTransitionSDK) {
			t.Fatal("missing SDK was not explicit")
		}
		return
	}
	if err != nil || replacement.Agent.Config().ContextWindow != 128000 {
		t.Fatalf("unknown-capacity fallback changed: %v", err)
	}
}
