package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const approvedHookScript = `printf 'ran\n' >> marker
printf '%s' '{"decision":"approve"}'
`

func contentHookFixture(t *testing.T, autoAccept bool) (*ShellHookManager, *ShellHookSpec, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "check.sh"), []byte(approvedHookScript), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := NewShellHookManager(t.TempDir(), autoAccept)
	manager.setWorkDir(root)
	return manager, &ShellHookSpec{Event: "PreToolUse", Command: "sh scripts/check.sh", Matcher: "read", ContentPaths: []string{"scripts"}}, root
}

func requireContentBlocked(t *testing.T, manager *ShellHookManager, root string) {
	t.Helper()
	result := manager.Invoke("PreToolUse", &HookEvent{Cwd: root, ToolName: "read"})
	if result == nil || !result.Blocked || result.Executed || !strings.Contains(result.Reason, "content validation failed") {
		t.Fatalf("changed content was not rejected before execution: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
		t.Fatalf("unapproved script executed: %v", err)
	}
}

func TestHookContentApprovalPersistsAndRequiresRenewal(t *testing.T) {
	requirePOSIXShell(t)
	manager, spec, root := contentHookFixture(t, false)
	if err := manager.ApproveHook(spec); err != nil {
		t.Fatal(err)
	}
	reloaded := NewShellHookManager(filepath.Dir(manager.allowlistPath), false)
	reloaded.setWorkDir(root)
	if err := reloaded.Register(spec); err != nil {
		t.Fatalf("approved content did not survive restart: %v", err)
	}
	result := reloaded.Invoke("PreToolUse", &HookEvent{Cwd: root, ToolName: "read"})
	if result == nil || result.Blocked || !result.Executed {
		t.Fatalf("approved hook did not execute: %+v", result)
	}
	if err := os.Remove(filepath.Join(root, "marker")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "check.sh"), []byte(approvedHookScript+"\n# updated script\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range cbFailureThreshold + 1 {
		requireContentBlocked(t, reloaded, root)
	}
	if err := reloaded.ApproveHook(spec); err != nil {
		t.Fatal(err)
	}
	result = reloaded.Invoke("PreToolUse", &HookEvent{Cwd: root, ToolName: "read"})
	if result == nil || result.Blocked || !result.Executed {
		t.Fatalf("renewed approval did not permit execution: %+v", result)
	}
}

func TestHookContentLegacyAllowlistIsNotContentApproval(t *testing.T) {
	manager, spec, _ := contentHookFixture(t, false)
	manager.RecordAllowlist(spec.Event, spec.Command)
	if err := manager.Register(spec); err == nil || !strings.Contains(err.Error(), "not approved") {
		t.Fatalf("command-only approval upgraded silently: %v", err)
	}
	if manager.HasEvent(spec.Event) {
		t.Fatal("unapproved content hook was registered")
	}
}

func TestHookContentAutoAcceptOnlyApprovesAtRegistration(t *testing.T) {
	requirePOSIXShell(t)
	manager, spec, root := contentHookFixture(t, true)
	if err := manager.Register(spec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "dependency.txt"), []byte("new dependency"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireContentBlocked(t, manager, root)
}

func TestHookContentTreeChangesAreRejected(t *testing.T) {
	requirePOSIXShell(t)
	for _, change := range []string{"add", "delete", "rename", "permissions", "cache", "symlink"} {
		t.Run(change, func(t *testing.T) {
			manager, spec, root := contentHookFixture(t, false)
			if err := manager.ApproveHook(spec); err != nil {
				t.Fatal(err)
			}
			if err := manager.Register(spec); err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(root, "scripts", "check.sh")
			var err error
			switch change {
			case "add":
				err = os.WriteFile(filepath.Join(root, "scripts", "dependency.py"), []byte("pass"), 0o600)
			case "delete":
				err = os.Remove(script)
			case "rename":
				err = os.Rename(script, script+".old")
			case "permissions":
				err = os.Chmod(script, 0o700)
			case "cache":
				err = os.Mkdir(filepath.Join(root, "scripts", "__pycache__"), 0o700)
			case "symlink":
				err = os.Symlink(t.TempDir(), filepath.Join(root, "scripts", "external"))
			}
			if err != nil {
				t.Fatal(err)
			}
			requireContentBlocked(t, manager, root)
		})
	}
}

func TestHookContentScopeAndRegisteredSpecAreImmutable(t *testing.T) {
	requirePOSIXShell(t)
	manager, spec, root := contentHookFixture(t, false)
	if err := manager.ApproveHook(spec); err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(spec); err != nil {
		t.Fatal(err)
	}
	spec.Command = "touch unapproved"
	spec.ContentPaths[0] = "."
	spec.Async = true
	result := manager.Invoke("PreToolUse", &HookEvent{Cwd: root, ToolName: "read"})
	if result == nil || result.Blocked || !result.Executed {
		t.Fatalf("caller mutated registered hook: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(root, "unapproved")); !os.IsNotExist(err) {
		t.Fatal("caller replaced the registered command")
	}
	wrongRoot := t.TempDir()
	result = manager.Invoke("PreToolUse", &HookEvent{Cwd: wrongRoot, ToolName: "read"})
	if result == nil || !result.Blocked || !strings.Contains(result.Reason, "workspace differs") {
		t.Fatalf("workspace approval leaked: %+v", result)
	}
	other := NewShellHookManager(filepath.Dir(manager.allowlistPath), false)
	other.setWorkDir(wrongRoot)
	if err := os.Mkdir(filepath.Join(wrongRoot, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrongRoot, "scripts", "check.sh"), []byte(approvedHookScript), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := other.Register(&ShellHookSpec{Event: "PreToolUse", Command: "sh scripts/check.sh", Matcher: "read", ContentPaths: []string{"scripts"}}); err == nil {
		t.Fatal("identical script in another workspace inherited approval")
	}
}

func TestHookContentMalformedDeclarationsFailClosed(t *testing.T) {
	manager, _, _ := contentHookFixture(t, true)
	for _, paths := range []any{nil, []string{}, "scripts", []any{1}, []string{""}, []string{"."}, []string{"scripts", "scripts"}} {
		specs := manager.RegisterFromConfig([]map[string]any{{
			"event": "Stop", "command": "true", "content_paths": paths,
		}})
		if len(specs) != 0 || manager.HasEvent("Stop") {
			t.Fatalf("invalid content declaration registered as ordinary hook: %#v", paths)
		}
	}
}

func TestHookContentFormatsAndReloadPreserveBinding(t *testing.T) {
	for name, data := range map[string]string{
		"project":             `{"hooks":[{"event":"PreToolUse","matcher":"read","command":"sh scripts/check.sh","content_paths":["scripts"]}]}`,
		"claude-array":        `{"Hooks":[{"Matcher":"read","Hooks":[{"Type":"PreToolUse","Command":"sh scripts/check.sh","content_paths":["scripts"]}]}]}`,
		"claude-flat":         `{"hooks":{"PreToolUse":[{"Matcher":"read","Command":"sh scripts/check.sh","content_paths":["scripts"]}]}}`,
		"claude-codex-nested": `{"hooks":{"PreToolUse":[{"matcher":"read","hooks":[{"type":"command","command":"sh scripts/check.sh","content_paths":["scripts"]}]}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			manager, _, root := contentHookFixture(t, true)
			path := filepath.Join(root, "hooks.json")
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			entries, err := parseHooksFile([]byte(data))
			if err != nil || len(entries) != 1 {
				t.Fatalf("parse: entries=%v err=%v", entries, err)
			}
			if len(manager.RegisterFromConfig(entries)) != 1 {
				t.Fatal("content hook did not register")
			}
			hooks, registered, err := manager.loadHooksForReload([]string{path})
			if err != nil || len(registered) != 1 || len(hooks["pre_tool_use"]) != 1 || hooks["pre_tool_use"][0].contentKey == "" {
				t.Fatalf("reload lost binding: %+v err=%v", hooks, err)
			}
			manager.autoAccept = false
			if err := os.WriteFile(filepath.Join(root, "scripts", "check.sh"), []byte("changed"), 0o600); err != nil {
				t.Fatal(err)
			}
			hooks, registered, err = manager.loadHooksForReload([]string{path})
			if err != nil || len(registered) != 0 || len(hooks) != 0 {
				t.Fatalf("reload implicitly reapproved changed content: %+v err=%v", hooks, err)
			}
		})
	}
}

func TestHookContentCorruptOrUnwritableTrustCannotGrant(t *testing.T) {
	for _, failure := range []string{"corrupt", "unwritable"} {
		t.Run(failure, func(t *testing.T) {
			manager, spec, root := contentHookFixture(t, true)
			if failure == "corrupt" {
				if err := os.WriteFile(manager.trust.path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				manager = NewShellHookManager(filepath.Dir(manager.allowlistPath), true)
				manager.setWorkDir(root)
			} else {
				if err := os.Mkdir(manager.trust.path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := manager.Register(spec); err == nil {
				t.Fatal("failed persistence granted content approval")
			}
			if manager.HasEvent(spec.Event) {
				t.Fatal("content hook registered despite unavailable trust")
			}
		})
	}
}

func TestHookContentDigestBoundsAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "script")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(hookContentMaxBytes); err != nil {
		file.Close()
		t.Fatal(err)
	}
	file.Close()
	if _, err := hookContentDigest(context.Background(), []string{path}); err != nil {
		t.Fatalf("exact byte budget rejected: %v", err)
	}
	if err := os.Truncate(path, hookContentMaxBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := hookContentDigest(context.Background(), []string{path}); err == nil {
		t.Fatal("byte budget exceeded without error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hookContentDigest(ctx, []string{path}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled hashing: %v", err)
	}
	manager, spec, _ := contentHookFixture(t, true)
	spec.ContentPaths = make([]string, hookContentMaxPaths+1)
	if err := manager.Register(spec); err == nil {
		t.Fatal("path budget exceeded without error")
	}
}

func TestHookContentAsyncValidationDoesNotExecuteChangedScript(t *testing.T) {
	requirePOSIXShell(t)
	manager, spec, root := contentHookFixture(t, true)
	spec.Async = true
	if err := manager.Register(spec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "check.sh"), []byte(approvedHookScript+"\n# changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	owned := manager.hooks["pre_tool_use"][0]
	manager.mu.Unlock()
	done := make(chan *HookResult, 1)
	go func() {
		done <- manager.executeHook(owned, &HookEvent{Cwd: root}, manager.getBreaker(shellHookKey(owned)))
	}()
	select {
	case result := <-done:
		if result == nil || !result.Blocked || result.Executed {
			t.Fatalf("async hook ignored content failure: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("async validation blocked")
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
		t.Fatal("changed async hook executed")
	}
}

func TestHookContentConcurrentApprovalAndInvocation(t *testing.T) {
	requirePOSIXShell(t)
	manager, spec, root := contentHookFixture(t, false)
	if err := manager.ApproveHook(spec); err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(spec); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		for range 8 {
			if err := manager.ApproveHook(spec); err != nil {
				t.Error(err)
			}
		}
	}()
	go func() {
		defer workers.Done()
		for range 8 {
			result := manager.Invoke("PreToolUse", &HookEvent{Cwd: root, ToolName: "read"})
			if result == nil || result.Blocked || !result.Executed {
				t.Errorf("stable content failed concurrent validation: %+v", result)
			}
		}
	}()
	workers.Wait()
}

func TestHookContentBlocksActualToolInvocationAfterScriptChange(t *testing.T) {
	requirePOSIXShell(t)
	ca := buildFullRegistryAgent(t)
	root := ca.workDir
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "scripts", "check.sh")
	if err := os.WriteFile(script, []byte(`printf '%s' '{"decision":"approve"}'`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sample"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := &ShellHookSpec{Event: "pre_tool_call", Command: "sh scripts/check.sh", Matcher: "read", ContentPaths: []string{"scripts"}}
	if err := ca.shellHooks.ApproveHook(spec); err != nil {
		t.Fatal(err)
	}
	if err := ca.shellHooks.Register(spec); err != nil {
		t.Fatal(err)
	}
	args := json.RawMessage(`{"path":"sample"}`)
	if _, err := ca.Core().InvokeTool(context.Background(), "read", args); err != nil {
		t.Fatalf("approved hook blocked read: %v", err)
	}
	if err := os.WriteFile(script, []byte(approvedHookScript), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.Core().InvokeTool(context.Background(), "read", args); err == nil || !strings.Contains(err.Error(), "content validation failed") {
		t.Fatalf("actual tool ignored content trust failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
		t.Fatal("changed script ran before the tool gate")
	}
}

func TestHookContentDeclarationCannotBeRemovedImplicitly(t *testing.T) {
	manager, spec, root := contentHookFixture(t, false)
	manager.RecordAllowlist(spec.Event, spec.Command)
	if err := manager.ApproveHook(spec); err != nil {
		t.Fatal(err)
	}
	unbound := *spec
	unbound.ContentPaths = nil
	for _, autoAccept := range []bool{false, true} {
		reloaded := NewShellHookManager(filepath.Dir(manager.allowlistPath), autoAccept)
		reloaded.setWorkDir(root)
		if err := reloaded.Register(&unbound); err == nil || !strings.Contains(err.Error(), "binding was removed") {
			t.Fatalf("removed content binding inherited command approval: autoAccept=%v err=%v", autoAccept, err)
		}
	}
	if err := manager.ApproveHook(&unbound); err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(&unbound); err != nil {
		t.Fatalf("explicit opt-out approval rejected: %v", err)
	}
}

func TestHookContentAutoApprovalPersistsWithoutCommandOnlyGrant(t *testing.T) {
	manager, spec, root := contentHookFixture(t, true)
	if err := manager.Register(spec); err != nil {
		t.Fatal(err)
	}
	reloaded := NewShellHookManager(filepath.Dir(manager.allowlistPath), false)
	reloaded.setWorkDir(root)
	if err := reloaded.Register(spec); err != nil {
		t.Fatalf("explicit auto-accept enrollment did not persist: %v", err)
	}
	if reloaded.IsAllowlisted(normalizeEvent(spec.Event), spec.Command) {
		t.Fatal("content approval unnecessarily created a command-only grant")
	}
}

func TestHookContentEntryBudget(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < hookContentMaxFiles-1; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprint(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hookContentDigest(context.Background(), []string{root}); err != nil {
		t.Fatalf("exact entry budget rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "extra"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hookContentDigest(context.Background(), []string{root}); err == nil {
		t.Fatal("entry budget exceeded without an error")
	}
}

func TestHookContentValidationSharesExecutionTimeout(t *testing.T) {
	requirePOSIXShell(t)
	manager, spec, root := contentHookFixture(t, true)
	if err := manager.Register(spec); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	manager.hooks["pre_tool_use"][0].Timeout = time.Nanosecond
	manager.mu.Unlock()
	requireContentBlocked(t, manager, root)
}
