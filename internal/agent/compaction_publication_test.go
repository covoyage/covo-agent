package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sessionsqlite "github.com/covoyage/covo-agent/internal/session/sqlite"
	"github.com/covoyage/covonaut/agentcore"
)

type ordinarySummaryProvider struct {
	content     string
	err         error
	nilResponse bool
	before      func()
}

func (p *ordinarySummaryProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	if p.before != nil {
		p.before()
	}
	if p.err != nil {
		return nil, p.err
	}
	if p.nilResponse {
		return nil, nil
	}
	return &agentcore.ProviderResponse{Content: p.content}, nil
}

func (p *ordinarySummaryProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return nil, errors.New("unexpected stream")
}

func ordinaryCompactionAgent(t *testing.T, provider *ordinarySummaryProvider) *CovoAgent {
	t.Helper()
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "minimal", ModelContextLength: 1000000,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ca.Close)
	ca.SessionManager().EnsureCurrentSession(context.Background(), "")
	for i := 0; i < 24; i++ {
		ca.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: strings.Repeat("preserve earlier work ", 1000)})
	}
	if err := ca.SessionManager().DB().ReplaceTransitionSnapshot(context.Background(), ca.SessionManager().CurrentID(), ca.State().Snapshot()); err != nil {
		t.Fatal(err)
	}
	return ca
}

func TestOrdinaryCompactionFailureRetainsMemoryAndDurableHistory(t *testing.T) {
	for _, test := range []struct {
		name     string
		provider ordinarySummaryProvider
	}{
		{"provider-error", ordinarySummaryProvider{err: errors.New("summary unavailable")}},
		{"empty", ordinarySummaryProvider{}},
		{"nil-response", ordinarySummaryProvider{nilResponse: true}},
		{"invalid-json", ordinarySummaryProvider{content: "not a structured summary"}},
		{"unrecognized-summary", ordinarySummaryProvider{content: `{"unused":"not a summary"}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ca := ordinaryCompactionAgent(t, &test.provider)
			before := ca.State().Messages()
			if err := ca.Core().ForceCompact(context.Background()); err == nil {
				t.Fatal("ordinary compaction silently discarded history")
			}
			disk, err := ca.SessionManager().LoadSession(context.Background(), ca.SessionManager().CurrentID())
			if err != nil || !reflect.DeepEqual(before, ca.State().Messages()) || !reflect.DeepEqual(before, disk.Messages) ||
				ca.Core().ContextEngine().CompressionCount() != 0 {
				t.Fatal("failed compaction changed history or counters", err)
			}
		})
	}
}

func TestOrdinaryCompactionSuccessfulSnapshotSurvivesReopen(t *testing.T) {
	ca := ordinaryCompactionAgent(t, &ordinarySummaryProvider{content: `{"active_task":"continue the current task"}`})
	before := len(ca.State().Messages())
	if err := ca.Core().ForceCompact(context.Background()); err != nil {
		t.Fatal(err)
	}
	memory := ca.State().Messages()
	reopened, err := sessionsqlite.NewStore(filepath.Join(ca.homeDir, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	disk, err := reopened.Load(context.Background(), ca.SessionManager().CurrentID())
	if err != nil {
		t.Fatal(err)
	}
	liveJSON, err := json.Marshal(memory)
	if err != nil {
		t.Fatal(err)
	}
	diskJSON, err := json.Marshal(disk.Messages)
	if err != nil {
		t.Fatal(err)
	}
	var liveValue, diskValue any
	if err := json.Unmarshal(liveJSON, &liveValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(diskJSON, &diskValue); err != nil {
		t.Fatal(err)
	}
	if len(memory) >= before || !reflect.DeepEqual(liveValue, diskValue) {
		t.Fatalf("compaction snapshot differs: before=%d live=%d disk=%d", before, len(memory), len(disk.Messages))
	}
}

func TestOrdinaryCompactionStorageFailureRollsBackCandidate(t *testing.T) {
	ca := ordinaryCompactionAgent(t, &ordinarySummaryProvider{content: `{"active_task":"continue the task"}`})
	before := ca.State().Messages()
	if _, err := ca.SessionManager().DB().DB().Exec(`CREATE TRIGGER reject_compaction BEFORE INSERT ON messages
		WHEN new.payload_json IS NOT NULL BEGIN SELECT RAISE(ABORT,'compaction storage unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if err := ca.Core().ForceCompact(context.Background()); err == nil || !strings.Contains(err.Error(), "compaction storage unavailable") {
		t.Fatal("snapshot failure did not reach the caller", err)
	}
	disk, err := ca.SessionManager().LoadSession(context.Background(), ca.SessionManager().CurrentID())
	if err != nil || !reflect.DeepEqual(before, ca.State().Messages()) || !reflect.DeepEqual(before, disk.Messages) ||
		ca.Core().ContextEngine().CompressionCount() != 0 {
		t.Fatal("snapshot failure changed old history or engine state", err)
	}
}

func TestOrdinaryCompactionRejectsConcurrentHistoryOrSessionChange(t *testing.T) {
	for _, change := range []string{"history", "session", "cancel"} {
		t.Run(change, func(t *testing.T) {
			provider := &ordinarySummaryProvider{content: `{"active_task":"continue the task"}`}
			ca := ordinaryCompactionAgent(t, provider)
			oldID := ca.SessionManager().CurrentID()
			before := ca.State().Messages()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			provider.before = func() {
				switch change {
				case "history":
					ca.State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "newly accepted work"})
				case "session":
					ca.SessionManager().SetCurrentSessionID("another-session")
				case "cancel":
					cancel()
				}
			}
			if err := ca.Core().ForceCompact(ctx); err == nil {
				t.Fatal("outdated or cancelled compaction was published")
			}
			expected := before
			if change == "history" {
				expected = append(expected, agentcore.Message{Role: agentcore.RoleUser, Content: "newly accepted work"})
			}
			disk, err := ca.SessionManager().LoadSession(context.Background(), oldID)
			if err != nil || !reflect.DeepEqual(expected, ca.State().Messages()) || !reflect.DeepEqual(before, disk.Messages) ||
				ca.Core().ContextEngine().CompressionCount() != 0 {
				t.Fatal("new work was lost or the wrong session was overwritten", err)
			}
			ca.SessionManager().SetCurrentSessionID(oldID)
		})
	}
}
