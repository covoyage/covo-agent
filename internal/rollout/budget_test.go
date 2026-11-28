package rollout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type fixedRolloutProvider struct {
	resp *agentcore.ProviderResponse
}

func (p *fixedRolloutProvider) Complete(_ context.Context, _ *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return p.resp, nil
}

func (p *fixedRolloutProvider) Stream(_ context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	ch := make(chan agentcore.StreamDelta, 1)
	ch <- agentcore.StreamDelta{Content: p.resp.Content, Done: true}
	close(ch)
	return ch, nil
}

func TestRolloutPerPayloadAndSharedBundleBudgets(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Shared budget across parent and child: 512B per payload, 8 KiB total bundle.
	shared := NewBundleBudget(512, 8*1024)
	largeMsg := strings.Repeat("A", 2048)
	expectedHash := sha256.Sum256([]byte(largeMsg))
	expectedHex := hex.EncodeToString(expectedHash[:])

	parent := NewRecorder(RecorderConfig{
		Provider:  "mock",
		Model:     "gpt-test",
		SessionID: "sess-root",
		Store:     store,
		Budget:    shared,
	})
	parent.SetInner(&fixedRolloutProvider{resp: &agentcore.ProviderResponse{
		Content:   "short reply",
		ToolCalls: []agentcore.ToolCall{{ID: "tc-1", Name: "read", Arguments: `{"path":"a.txt"}`}},
	}})

	parent.BeginTurn()
	req := &agentcore.ProviderRequest{
		Model: "gpt-test",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: largeMsg},
		},
	}
	mainCtx := WithInteractionKind(context.Background(), "main")
	if _, err := parent.Complete(mainCtx, req); err != nil {
		t.Fatal(err)
	}
	if err := parent.RecordToolResult("tc-1", largeMsg, nil, 15*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	// Child recorder shares the exact same BundleBudget and pushes it past exhaustion.
	child := NewRecorder(RecorderConfig{
		Provider:  "mock",
		Model:     "gpt-child",
		SessionID: "sess-child",
		ParentID:  parent.ID(),
		Store:     store,
		Budget:    shared,
	})
	child.SetInner(&fixedRolloutProvider{resp: &agentcore.ProviderResponse{Content: strings.Repeat("B", 400)}})
	if err := parent.RecordSubagentEvent(SubagentEdgeSpawn, child.ID(), "sess-child", "delegate task"); err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 25; turn++ {
		child.BeginTurn()
		if _, err := child.Complete(context.Background(), &agentcore.ProviderRequest{
			Model:    "gpt-child",
			Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: strings.Repeat("C", 400)}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := child.RecordHistory("sess-child", "turn_end", []agentcore.Message{{Role: agentcore.RoleUser, Content: fmt.Sprintf("%d-%s", turn, strings.Repeat("H", 400))}}); err != nil {
			t.Fatal(err)
		}
		if err := child.CompleteTurn(); err != nil {
			t.Fatal(err)
		}
	}
	if err := child.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if err := parent.CompleteTurn(); err != nil {
		t.Fatal(err)
	}
	if err := parent.MarkComplete(); err != nil {
		t.Fatal(err)
	}

	if shared.UsedBytes() > shared.MaxBundleBytes() {
		t.Fatalf("shared bundle budget exceeded: used=%d max=%d", shared.UsedBytes(), shared.MaxBundleBytes())
	}

	parentSnap, err := store.Get(context.Background(), parent.ID())
	if err != nil {
		t.Fatal(err)
	}
	childSnap, err := store.Get(context.Background(), child.ID())
	if err != nil {
		t.Fatal(err)
	}

	// Oversized message and tool result in parent retain SHA-256 and byte count without raw 2048B payload.
	gotMsg := parentSnap.Turns[0].Interactions[0].Request.Messages[0].Content
	if !strings.Contains(gotMsg, "exceeds_max_payload_bytes") || !strings.Contains(gotMsg, expectedHex) || strings.Contains(gotMsg, largeMsg) {
		t.Fatalf("expected omitted marker with hash on oversized request message, got %q", gotMsg)
	}
	gotRes := parentSnap.Turns[0].ToolCalls[0].Result
	if !strings.Contains(gotRes, "exceeds_max_payload_bytes") || !strings.Contains(gotRes, expectedHex) {
		t.Fatalf("expected omitted marker with hash on oversized tool result, got %q", gotRes)
	}
	if parentSnap.Metadata["completion_status"] != "closed_with_partial_payloads" || childSnap.Metadata["completion_status"] != "closed_with_partial_payloads" {
		t.Fatalf("expected closed_with_partial_payloads metadata: parent=%v child=%v", parentSnap.Metadata, childSnap.Metadata)
	}

	// Omitted history revision must fail ObservedHistory() explicitly rather than pretending to be complete.
	if _, known, histErr := childSnap.ObservedHistory(); histErr == nil || known {
		t.Fatalf("expected omitted history revision to report incomplete ObservedHistory, got known=%v err=%v", known, histErr)
	}

	// ReduceTrace preserves parent-child graph and surfaces PartialPayloads + CompletionStatus.
	graph := ReduceTrace([]*Rollout{parentSnap, childSnap})
	if len(graph.Rollouts) != 2 || !graph.Rollouts[0].PartialPayloads || graph.Rollouts[0].CompletionStatus != "closed_with_partial_payloads" {
		t.Fatalf("ReduceTrace lost partial payload status: %+v", graph.Rollouts)
	}
}

func TestParseBundleBudgetFromEnvValidation(t *testing.T) {
	t.Setenv("COVO_ROLLOUT_MAX_PAYLOAD_BYTES", "4096")
	t.Setenv("COVO_ROLLOUT_MAX_BYTES", "65536")
	b, err := ParseBundleBudgetFromEnv()
	if err != nil || b.MaxPayloadBytes() != 4096 || b.MaxBundleBytes() != 65536 {
		t.Fatalf("unexpected parsed budget: maxPayload=%d maxBundle=%d err=%v", b.MaxPayloadBytes(), b.MaxBundleBytes(), err)
	}

	for _, bad := range []string{"0", "-10", "not-a-number"} {
		t.Setenv("COVO_ROLLOUT_MAX_BYTES", bad)
		if _, err := ParseBundleBudgetFromEnv(); err == nil {
			t.Fatalf("expected error for invalid COVO_ROLLOUT_MAX_BYTES=%q", bad)
		}
	}
}
