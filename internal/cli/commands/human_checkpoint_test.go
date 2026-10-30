package commands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/agent/approval"
	runtimeapp "github.com/covoyage/covo-agent/internal/app"
	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covonaut/agentcore"
)

func TestHumanCheckpointGateIgnoresTextAndSavedApprovalChoices(t *testing.T) {
	gate := NewPermissionGate(nil)
	gate.YoloMode = true
	gate.autoApprovedCategories[CatBash] = true
	callbacks := make(chan func(approval.HumanCheckpointChoice), 1)
	var dismissed atomic.Int64
	gate.showHumanCheckpointOverlay = func(_ string, choose func(approval.HumanCheckpointChoice), _ func()) func() {
		callbacks <- choose
		return func() { dismissed.Add(1) }
	}
	result := make(chan approval.HumanCheckpointResponse, 1)
	go func() {
		response, err := gate.HumanCheckpoint(context.Background(), approval.HumanCheckpointRequest{ID: "first", ToolName: "bash"})
		if err != nil {
			t.Error(err)
		}
		result <- response
	}()
	choose := <-callbacks
	if !gate.HasPending() {
		t.Fatal("human request was not pending")
	}
	for _, choice := range []ApprovalChoice{ChoiceOnce, ChoiceSession, ChoiceAlways} {
		gate.Respond(choice)
	}
	gate.mu.Lock()
	queued := len(gate.humanPending.ch)
	gate.mu.Unlock()
	if queued != 0 {
		t.Fatal("generic approval/text route reached human checkpoint")
	}
	choose(approval.HumanAccept)
	choose(approval.HumanAccept)
	if response := <-result; response.RequestID != "first" || response.Choice != approval.HumanAccept {
		t.Fatal("native human response was not bound")
	}
	if dismissed.Load() != 1 || gate.HasPending() {
		t.Fatal("human overlay or pending slot leaked")
	}
}

func TestCancelledHumanCheckpointCallbackCannotAcceptNextRequest(t *testing.T) {
	gate := NewPermissionGate(nil)
	callbacks := make(chan func(approval.HumanCheckpointChoice), 2)
	gate.showHumanCheckpointOverlay = func(_ string, choose func(approval.HumanCheckpointChoice), _ func()) func() {
		callbacks <- choose
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := gate.HumanCheckpoint(ctx, approval.HumanCheckpointRequest{ID: "old"}); first <- err }()
	old := <-callbacks
	cancel()
	if err := <-first; err == nil {
		t.Fatal("cancelled request had no cancellation error")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	second := make(chan approval.HumanCheckpointResponse, 1)
	go func() {
		response, err := gate.HumanCheckpoint(ctx2, approval.HumanCheckpointRequest{ID: "new"})
		if err != nil {
			t.Error(err)
		}
		second <- response
	}()
	current := <-callbacks
	old(approval.HumanAccept)
	gate.mu.Lock()
	queued := len(gate.humanPending.ch)
	gate.mu.Unlock()
	if queued != 0 {
		t.Fatal("old overlay callback accepted a different request")
	}
	current(approval.HumanDecline)
	if response := <-second; response.RequestID != "new" || response.Choice != approval.HumanDecline {
		t.Fatal("current decline was not respected")
	}
}

func TestHumanCheckpointAgentReplacementInvalidatesPendingConfirmation(t *testing.T) {
	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	s, ca, _ := wakeSessionFixture(t)
	t.Cleanup(ca.Close)
	policyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(policyDir, "policy.yaml"), []byte("prompt_user: ['echo checkpoint']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ca.ApprovalSystem().LoadPolicyFromDirs(policyDir); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	ca.Core().RegisterTools(&agentcore.Tool{Name: "bash", Parameters: map[string]any{"type": "object"}, Func: func(context.Context, json.RawMessage) (any, error) { calls.Add(1); return "executed", nil }})
	s.permissionGate = NewPermissionGate(nil)
	callbacks := make(chan func(approval.HumanCheckpointChoice), 1)
	s.permissionGate.showHumanCheckpointOverlay = func(_ string, choose func(approval.HumanCheckpointChoice), _ func()) func() {
		callbacks <- choose
		return func() {}
	}
	s.bindHumanCheckpoint(ca)
	done := make(chan error, 1)
	go func() {
		_, err := ca.Core().InvokeTool(context.Background(), "bash", json.RawMessage(`{"command":"echo checkpoint"}`))
		done <- err
	}()
	choose := <-callbacks
	s.agentRuntime = runtimeapp.NewAgentRuntime(nil, nil)
	choose(approval.HumanAccept)
	if err := <-done; err == nil || calls.Load() != 0 {
		t.Fatal("replaced agent accepted the old UI confirmation")
	}
}

func TestQueuedHumanCheckpointCancellationDoesNotShowAnotherOverlay(t *testing.T) {
	gate := NewPermissionGate(nil)
	callbacks := make(chan func(approval.HumanCheckpointChoice), 2)
	gate.showHumanCheckpointOverlay = func(_ string, choose func(approval.HumanCheckpointChoice), _ func()) func() {
		callbacks <- choose
		return func() {}
	}
	first := make(chan approval.HumanCheckpointResponse, 1)
	go func() {
		response, err := gate.HumanCheckpoint(context.Background(), approval.HumanCheckpointRequest{ID: "first"})
		if err != nil {
			t.Error(err)
		}
		first <- response
	}()
	choose := <-callbacks
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := gate.HumanCheckpoint(ctx, approval.HumanCheckpointRequest{ID: "queued"}); err == nil {
		t.Fatal("queued request ignored cancellation")
	}
	if len(callbacks) != 0 {
		t.Fatal("cancelled queued request showed an overlay")
	}
	choose(approval.HumanCancel)
	if response := <-first; response.Choice != approval.HumanCancel {
		t.Fatal("active request was changed by another cancellation")
	}
}

func TestHumanCheckpointHasNoOrdinaryOrHeadlessFallback(t *testing.T) {
	gate := NewPermissionGate(nil)
	gate.YoloMode = true
	response, err := gate.HumanCheckpoint(context.Background(), approval.HumanCheckpointRequest{ID: "headless"})
	if err == nil || response.Choice != approval.HumanCancel || gate.HasPending() {
		t.Fatal("missing native UI silently approved or leaked request")
	}
}
