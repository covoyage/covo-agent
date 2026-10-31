package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/covoyage/covo-agent/internal/cli"
	"github.com/covoyage/covo-agent/internal/evolution"
	"github.com/covoyage/covonaut/agentcore"
)

func writeInstructionFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestInstructionBudgetExactRenderedUTF8Limits(t *testing.T) {
	for _, body := range []string{"abc", "中文🙂e\u0301", strings.Repeat("<>&\"中文🙂e\u0301", 100), "</project_context>"} {
		for limit := 0; limit <= 256; limit++ {
			source := instructionSource{info: InstructionSourceInspect{Name: "dir/\"<&\n.md", OriginalBytes: len(body)}, body: body}
			parts, reports := renderInstructionSources([]instructionSource{source}, limit, limit, projectInstructionFrame, identityInstructionOuter)
			text := strings.Join(parts, "\n\n")
			if len(text) > limit || !utf8.ValidString(text) {
				t.Fatalf("limit=%d rendered=%d valid=%v", limit, len(text), utf8.ValidString(text))
			}
			if text != "" && (!strings.HasPrefix(text, "<project_context file=") || !strings.HasSuffix(text, "\n</project_context>")) {
				t.Fatal("instruction framing was split")
			}
			if reports[0].RenderedBytes != len(text) {
				t.Fatal("incorrect render accounting")
			}
		}
	}
	body := strings.Repeat("x", 100)
	full := projectInstructionFrame("AGENTS.md", body)
	parts, reports := renderInstructionSources([]instructionSource{{info: InstructionSourceInspect{Name: "AGENTS.md"}, body: body}},
		len(full), len(full), projectInstructionFrame, identityInstructionOuter)
	if len(parts) != 1 || parts[0] != full || reports[0].Status != "included" {
		t.Fatal("an exactly fitting source was truncated")
	}
}

func TestInstructionProjectAggregateAndNearestOmission(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "nested")
	for _, name := range []string{"TOOLS.md", "COVO.md", "AGENTS.md", "CLAUDE.md"} {
		writeInstructionFixture(t, filepath.Join(work, name), strings.Repeat("中文🙂", 2000))
	}
	writeInstructionFixture(t, filepath.Join(dir, "AGENTS.md"), "ancestor must not replace omitted nearest source")
	pb := NewPromptBuilder(nil, work)
	files, reports := pb.loadContextFilesWithReports()
	var parts []string
	for _, file := range files {
		if len(file.Content) > instructionFileBytes || !utf8.ValidString(file.Content) {
			t.Fatal("per-file byte limit violated")
		}
		parts = append(parts, file.Content)
	}
	joined := strings.Join(parts, "\n\n")
	if len(joined) > projectInstructionBytes || strings.Contains(joined, "ancestor must not") {
		t.Fatal("aggregate budget or nearest-source selection violated")
	}
	foundOmission := false
	for _, report := range reports {
		foundOmission = foundOmission || report.Status == "omitted"
	}
	if len(reports) != 4 || !foundOmission {
		t.Fatalf("missing source omission evidence: %+v", reports)
	}
}

func TestInstructionInvalidUTF8AndReadErrorsAreExplicit(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "AGENTS.md"), string([]byte{'a', 0xff, 'b'}))
	if err := os.Mkdir(filepath.Join(dir, "COVO.md"), 0700); err != nil {
		t.Fatal(err)
	}
	files, reports := NewPromptBuilder(nil, dir).loadContextFilesWithReports()
	got := map[string]string{}
	for _, report := range reports {
		got[report.Name] = report.Status
	}
	if got["AGENTS.md"] != "invalid_utf8" || got["COVO.md"] != "read_error" {
		t.Fatalf("source failures not recorded: %+v", reports)
	}
	for _, file := range files {
		if !utf8.ValidString(file.Content) || strings.Contains(file.Content, "a�b") {
			t.Fatal("invalid source was repaired or injected")
		}
	}
}

func TestInstructionIndependentSoulAndExplicitPrompts(t *testing.T) {
	home, work := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	writeInstructionFixture(t, filepath.Join(home, ".covo-agent", "SOUL.md"), strings.Repeat("persona ", 3000))
	writeInstructionFixture(t, filepath.Join(work, "AGENTS.md"), strings.Repeat("project ", 3000))
	pb := NewPromptBuilder(nil, work)
	cp := pb.BuildCached(ModeGeneral)
	if len(cp.InstructionSources) != 2 {
		t.Fatalf("independent sources missing: %+v", cp.InstructionSources)
	}
	for _, report := range cp.InstructionSources {
		if report.RenderedBytes > instructionFileBytes || report.Status != "truncated" {
			t.Fatalf("source budget violated: %+v", report)
		}
	}
	override, appendix := strings.Repeat("explicit override ", 2000), strings.Repeat("explicit appendix ", 2000)
	pb.SetSystemPrompt(override)
	pb.SetAppendSystemPrompt(appendix)
	cp = pb.BuildCached(ModeGeneral)
	if !strings.HasPrefix(cp.Context, override) || !strings.HasSuffix(cp.Context, appendix) {
		t.Fatal("explicit user prompt was truncated or rewritten")
	}
	for _, report := range cp.InstructionSources {
		if report.Source == "soul" {
			t.Fatal("SOUL loaded despite explicit replacement")
		}
	}
}

type instructionMemoryProvider struct {
	*evolution.FileMemoryProvider
	body string
}

func (p instructionMemoryProvider) Snapshot(store evolution.MemoryStore) string {
	if store == evolution.MemoryAgent {
		return p.body
	}
	return ""
}

func TestInstructionMemoryHardOutletPreservesSoftHelper(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	body := strings.Repeat("# Heading\n*index instruction*\n", 1200)
	if len(ReadBudgetedSectionAware(body, 1)) <= 1 {
		t.Fatal("generic helper lost skeleton-first semantics")
	}
	provider := evolution.NewFileMemoryProvider(t.TempDir())
	if err := provider.Init(); err != nil {
		t.Fatal(err)
	}
	memory := evolution.NewMemorySystemWithProvider(instructionMemoryProvider{FileMemoryProvider: provider, body: body})
	t.Cleanup(func() { provider.Close() })
	cp := NewPromptBuilder(memory, dir).BuildCached(ModeGeneral)
	found := false
	for _, report := range cp.InstructionSources {
		if report.Source == "memory" {
			found = true
			if report.RenderedBytes > memoryInstructionBytes || report.Status != "truncated" {
				t.Fatalf("memory hard outlet failed: %+v", report)
			}
		}
	}
	if !found || len(cp.Context) > memoryInstructionBytes || !utf8.ValidString(cp.Context) {
		t.Fatal("unbounded or invalid rendered memory")
	}
}

type instructionLoopProvider struct {
	externalContextProvider
	path string
	err  error
}

func (p *instructionLoopProvider) Stream(_ context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	copy := make([]agentcore.Message, len(req.Messages))
	for i, message := range req.Messages {
		copy[i] = message.Clone()
	}
	p.requests = append(p.requests, copy)
	if p.err != nil {
		return nil, p.err
	}
	out := make(chan agentcore.StreamDelta, 1)
	step := len(p.requests)
	if step <= 2 {
		raw, err := json.Marshal(map[string]string{"path": p.path, "content": "created after review"})
		if err != nil {
			return nil, err
		}
		out <- agentcore.StreamDelta{Done: true, FinishReason: "tool_calls", ToolCalls: []agentcore.ToolCallDelta{
			{Index: 0, ID: fmt.Sprintf("write_%d", step), Name: "write_file", Arguments: string(raw)},
		}}
	} else {
		out <- agentcore.StreamDelta{Done: true, FinishReason: "stop", Content: "done"}
	}
	close(out)
	return out, nil
}

func TestInstructionRuntimeActualModelRetryAndResume(t *testing.T) {
	t.Setenv("COVO_STOP_GATE", "false")
	t.Setenv("COVO_VERIFICATION_GUARD", "false")
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "new.txt")
	writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), "Use local naming conventions.")
	provider := &instructionLoopProvider{path: path}
	ca, err := NewCovoAgent(CovoAgentConfig{Mode: ModeGeneral, Provider: provider, ProviderName: "mock", Model: "mock",
		WorkingDir: dir, HomeDir: t.TempDir(), ToolProfile: "full", ToolsetOverride: []string{"full"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ca.Close)
	approvals := 0
	ca.SetPermissionChecker(func(context.Context, string, []byte) bool {
		approvals++
		return true
	})
	if _, err := ca.RunDirect(context.Background(), "create the new file"); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "created after review" || approvals != 1 {
		t.Fatalf("retry did not execute exactly once after review: content=%q approvals=%d error=%v", content, approvals, err)
	}
	if len(provider.requests) != 3 {
		t.Fatalf("unexpected model loop length: %d", len(provider.requests))
	}
	second := provider.requests[1]
	contextIndex, toolIndex, policyCount := -1, -1, 0
	for i, message := range second {
		switch {
		case message.Name == ProjectContextName:
			contextIndex = i
			if message.Role != agentcore.RoleUser {
				t.Fatal("directory context entered system role")
			}
		case message.Name == externalContextPolicyName:
			policyCount++
		case message.Role == agentcore.RoleTool && message.ToolCallID == "write_1":
			toolIndex = i
			if !strings.Contains(message.Content, "not executed") {
				t.Fatal("first tool call was not explicitly refused")
			}
		}
	}
	if toolIndex < 0 || contextIndex <= toolIndex || policyCount != 1 {
		t.Fatal("directory context split tool adjacency or lacked fixed policy")
	}
	for _, request := range provider.requests[1:] {
		count := 0
		for _, message := range request {
			if message.Name == ProjectContextName {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("directory data was duplicated or lost: %d", count)
		}
	}
	ctx := context.Background()
	id := ca.SessionManager().CurrentID()
	if err := ca.Core().SaveState(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := ca.Core().LoadState(ctx, id); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, message := range ca.Core().State().Messages() {
		if message.Name == ProjectContextName {
			found = true
			if !isExternalContextMessage(message) {
				t.Fatal("resume lost directory context provenance")
			}
		}
	}
	if !found {
		t.Fatal("directory context was not persisted")
	}
}

func TestInstructionRuntimeConcurrentDiscoveryAndSessionReset(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), "directory rules")
	ca := versionedAgent(t, dir)
	ca.SessionManager().EnsureCurrentSession(context.Background(), "")
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hc := &agentcore.HookContext{ToolName: "read", Arguments: json.RawMessage(`{"path":"sub/AGENTS.md"}`)}
			if err := ca.directoryHintsBeforeHook()(context.Background(), hc); err != nil {
				t.Errorf("concurrent read: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := len(ca.directoryHints.pending); got != 1 {
		t.Fatalf("duplicate directory discoveries: %d", got)
	}
	hook := &directoryContextHook{ca: ca}
	arc := &agentcore.AgentRunContext{Agent: ca.Core()}
	call := &agentcore.ModelCallContext{Request: &agentcore.ProviderRequest{}}
	if err := hook.BeforeModelCall(context.Background(), arc, call); err != nil {
		t.Fatal(err)
	}
	ca.SessionManager().SetCurrentSessionID("changed-session")
	call.Response = &agentcore.ProviderResponse{}
	hook.AfterModelCall(context.Background(), arc, call)
	if len(ca.Core().State().Messages()) != 0 {
		t.Fatal("old session delivery entered new history")
	}
	if _, err := fileCall(ca, "write_file", map[string]string{"path": "sub/new", "content": "value"}); err == nil {
		t.Fatal("session replacement reused old delivery admission")
	}
}

func TestInstructionRuntimeNonlocalBackendAndBlockedSources(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), "directory rules")
	ca := versionedAgent(t, dir)
	ca.directoryHints.mu.Lock()
	ca.directoryHints.syncScope()
	ca.directoryHints.tracker.canRead = func(string) error { return fmt.Errorf("explicit read required") }
	ca.directoryHints.mu.Unlock()
	if _, err := fileCall(ca, "read", map[string]string{"path": "sub/AGENTS.md"}); err != nil {
		t.Fatal(err)
	}
	reports := ca.directoryHints.inspect()
	if len(reports) != 1 || reports[0].Status != "blocked" || len(ca.directoryHints.pending) != 0 {
		t.Fatalf("blocked implicit source was loaded: %+v", reports)
	}
	ca.SetFileBackend(&fakeACPFS{content: []byte("editor buffer")})
	if _, err := fileCall(ca, "read", map[string]string{"path": "sub/AGENTS.md"}); err != nil {
		t.Fatal(err)
	}
	if len(ca.directoryHints.pending) != 0 {
		t.Fatal("editor-backed access discovered unrelated local instructions")
	}
}

func TestInstructionTrackerAggregateAndPhysicalConfinement(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "one", "AGENTS.md"), strings.Repeat("中文<&", 3000))
	writeInstructionFixture(t, filepath.Join(dir, "two", "AGENTS.md"), strings.Repeat("emoji🙂", 3000))
	tracker := NewSubdirectoryHintTracker(dir)
	text := tracker.CheckToolCall("move", map[string]any{"source": "one/file", "dest": "two/file"})
	if len(text) > maxHintBytes || !utf8.ValidString(text) || !strings.Contains(text, "one/AGENTS.md") {
		t.Fatal("runtime helper aggregate budget failed")
	}
	foundOmission := false
	for _, report := range tracker.reports {
		foundOmission = foundOmission || report.Status == "omitted"
	}
	if !foundOmission {
		t.Fatal("missing aggregate omission evidence")
	}
	outside := t.TempDir()
	writeInstructionFixture(t, filepath.Join(outside, "AGENTS.md"), "outside instruction")
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if text := tracker.CheckToolCall("read", map[string]any{"path": "escape/file"}); text != "" {
		t.Fatal("symlink escape loaded outside instructions")
	}
}

func TestInstructionRuntimeFirstWriteWaitsAndReadDoesNotGrantBaseline(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), "Use local naming conventions.")
	writeInstructionFixture(t, filepath.Join(dir, "sub", "existing"), "original")
	ca := versionedAgent(t, dir)
	ca.SessionManager().EnsureCurrentSession(context.Background(), "")
	if _, err := fileCall(ca, "read", map[string]string{"path": "sub/existing"}); err != nil {
		t.Fatal(err)
	}
	if ca.readTracker.HasRead("sub/AGENTS.md") {
		t.Fatal("implicit instruction loading granted a mutation baseline")
	}
	args := map[string]string{"path": "sub/new", "content": "created"}
	for i := 0; i < 2; i++ {
		if _, err := fileCall(ca, "write_file", args); err == nil || !strings.Contains(err.Error(), "await model review") {
			t.Fatalf("unreviewed write %d was accepted: %v", i, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "new")); !os.IsNotExist(err) {
		t.Fatal("first write executed before model review")
	}
	hook := &directoryContextHook{ca: ca}
	arc := &agentcore.AgentRunContext{Agent: ca.Core()}
	call := &agentcore.ModelCallContext{Request: &agentcore.ProviderRequest{}}
	if err := hook.BeforeModelCall(context.Background(), arc, call); err != nil {
		t.Fatal(err)
	}
	if len(call.Request.Messages) != 1 || call.Request.Messages[0].Name != ProjectContextName {
		t.Fatal("pending context was not staged")
	}
	if len(ca.Core().State().Messages()) != 0 {
		t.Fatal("staging changed history before model acceptance")
	}
	call.Response = &agentcore.ProviderResponse{Content: "reviewed"}
	hook.AfterModelCall(context.Background(), arc, call)
	if _, err := fileCall(ca, "write_file", args); err != nil {
		t.Fatalf("reviewed retry failed: %v", err)
	}
	message := ca.Core().State().Messages()[0]
	if !isExternalContextMessage(message) || message.Role != agentcore.RoleUser {
		t.Fatal("directory data was elevated")
	}
}

func TestInstructionRuntimeCancelledOrRebuiltRequestKeepsPending(t *testing.T) {
	for _, scenario := range []string{"cancelled", "rebuilt", "failed"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), "directory rules")
			ca := versionedAgent(t, dir)
			ca.SessionManager().EnsureCurrentSession(context.Background(), "")
			args := map[string]string{"path": "sub/new", "content": "created"}
			_, _ = fileCall(ca, "write_file", args)
			hook := &directoryContextHook{ca: ca}
			arc := &agentcore.AgentRunContext{Agent: ca.Core()}
			call := &agentcore.ModelCallContext{Request: &agentcore.ProviderRequest{}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := hook.BeforeModelCall(ctx, arc, call); err != nil {
				t.Fatal(err)
			}
			call.Response = &agentcore.ProviderResponse{}
			switch scenario {
			case "cancelled":
				cancel()
			case "rebuilt":
				call.Request.Messages = nil
			case "failed":
				call.Err = fmt.Errorf("model unavailable")
			}
			hook.AfterModelCall(ctx, arc, call)
			hook.AfterAgentRun(ctx, arc, "", call.Err)
			if _, err := fileCall(ca, "write_file", args); err == nil {
				t.Fatal("failed delivery released pending mutation")
			}
			if len(ca.Core().State().Messages()) != 0 {
				t.Fatal("unobserved context entered accepted history")
			}
		})
	}
}

func TestInstructionRuntimeEnvelopeBudgetAndTaskProvenance(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), strings.Repeat("中文<&>🙂", 2500))
	ca := versionedAgent(t, dir)
	ca.SessionManager().EnsureCurrentSession(context.Background(), "")
	if _, err := fileCall(ca, "read", map[string]string{"path": "sub/AGENTS.md"}); err != nil {
		t.Fatal(err)
	}
	hook := &directoryContextHook{ca: ca}
	arc := &agentcore.AgentRunContext{Agent: ca.Core()}
	call := &agentcore.ModelCallContext{Request: &agentcore.ProviderRequest{}}
	if err := hook.BeforeModelCall(context.Background(), arc, call); err != nil {
		t.Fatal(err)
	}
	message := call.Request.Messages[0]
	if len(message.Content) > maxHintBytes || !utf8.ValidString(message.Content) {
		t.Fatalf("escaped envelope exceeded budget: %d", len(message.Content))
	}
	var decoded struct{ Source, Data string }
	payload := strings.TrimSuffix(strings.TrimPrefix(message.Content, externalContextPrefix), externalContextSuffix)
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Source != ProjectContextName || !strings.HasSuffix(decoded.Data, "</project_context>") {
		t.Fatal("envelope shape corrupted")
	}
	user, _ := lastExchange([]agentcore.Message{{Role: agentcore.RoleUser, Content: "human request"}, message})
	if user != "human request" {
		t.Fatal("directory guidance became a follow-up task")
	}
}

func TestInstructionRuntimePathPolicyAndNestedInvocation(t *testing.T) {
	cli.Override("exec-policy", true)
	t.Cleanup(func() { cli.Override("exec-policy", false) })
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "sub", "AGENTS.md"), "private directory instructions")
	ca := versionedAgent(t, dir)
	policyDir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(policyDir, "policy.yaml"), "paths:\n  deny: ['Read(**/AGENTS.md)']\n")
	if err := ca.ApprovalSystem().LoadPolicyFromDirs(policyDir); err != nil {
		t.Fatal(err)
	}
	if _, err := fileCall(ca, "write_file", map[string]string{"path": "sub/allowed", "content": "allowed"}); err != nil {
		t.Fatal(err)
	}
	if len(ca.directoryHints.pending) != 0 {
		t.Fatal("implicit instruction loading bypassed a read deny")
	}
	reports := ca.directoryHints.inspect()
	if len(reports) != 1 || reports[0].Status != "blocked" {
		t.Fatal("read-policy omission was not surfaced")
	}
	writeInstructionFixture(t, filepath.Join(policyDir, "policy.yaml"), "{}")
	if err := ca.ApprovalSystem().LoadPolicyFromDirs(policyDir); err != nil {
		t.Fatal(err)
	}
	ca.Core().RegisterTools(&agentcore.Tool{
		Name:       "nested_write",
		Parameters: map[string]any{"type": "object"},
		Func: func(ctx context.Context, _ json.RawMessage) (any, error) {
			return ca.Core().InvokeTool(ctx, "write_file", json.RawMessage(`{"path":"sub/nested","content":"new"}`))
		},
	})
	if err := ca.directoryHintsBeforeHook()(context.Background(), &agentcore.HookContext{ToolName: "nested_write", Arguments: json.RawMessage(`"scalar input"`)}); err != nil {
		t.Fatalf("discovery rejected a non-filesystem scalar input: %v", err)
	}
	if _, err := ca.Core().InvokeTool(context.Background(), "nested_write", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "await model review") {
		t.Fatalf("nested invocation bypassed discovery: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "nested")); !os.IsNotExist(err) {
		t.Fatal("nested mutation executed before model review")
	}
}

func TestInstructionInspectReportsAreDetached(t *testing.T) {
	dir := t.TempDir()
	writeInstructionFixture(t, filepath.Join(dir, "AGENTS.md"), "project rules")
	ca := versionedAgent(t, dir)
	first := ca.InspectContext()
	if len(first.InstructionSources) == 0 {
		t.Fatal("inspection omitted source diagnostics")
	}
	first.InstructionSources[0].Name = "modified by caller"
	for _, source := range ca.InspectContext().InstructionSources {
		if source.Name == "modified by caller" {
			t.Fatal("inspection exposed mutable source records")
		}
	}
}

func TestInstructionRuntimeOmissionsRemainPending(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		writeInstructionFixture(t, filepath.Join(dir, name, "AGENTS.md"), strings.Repeat("中文<&>", 2000))
	}
	ca := versionedAgent(t, dir)
	ca.SessionManager().EnsureCurrentSession(context.Background(), "")
	for _, name := range []string{"a", "b"} {
		if _, err := fileCall(ca, "read", map[string]string{"path": name + "/AGENTS.md"}); err != nil {
			t.Fatal(err)
		}
	}
	hook := &directoryContextHook{ca: ca}
	arc := &agentcore.AgentRunContext{Agent: ca.Core()}
	for remaining := 2; remaining > 0; remaining-- {
		call := &agentcore.ModelCallContext{Request: &agentcore.ProviderRequest{}}
		if err := hook.BeforeModelCall(context.Background(), arc, call); err != nil {
			t.Fatal(err)
		}
		message := call.Request.Messages[0]
		if len(message.Content) > maxHintBytes {
			t.Fatal("aggregate delivery exceeded its envelope budget")
		}
		call.Response = &agentcore.ProviderResponse{}
		hook.AfterModelCall(context.Background(), arc, call)
		if len(ca.directoryHints.pending) != remaining-1 {
			t.Fatal("omitted source was falsely marked delivered")
		}
	}
}
