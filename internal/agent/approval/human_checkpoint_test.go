package approval

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestPromptUserPrecedesEveryAutomaticApproval(t *testing.T) {
	enableExecPolicy(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "policy.yaml"), []byte("allow: ['*']\nprompt_user: ['echo checkpoint']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var smart, external atomic.Int64
	system := NewSystem(Config{StorageDir: t.TempDir(), Mode: "smart", YoloMode: true,
		SmartApprovalFn: func(context.Context, string, string) (string, error) { smart.Add(1); return "approve", nil }})
	system.SetExternalApprover(func(context.Context, ExternalApprovalRequest) (string, error) { external.Add(1); return "always", nil })
	system.ApproveSession("session", "tool:bash")
	system.ApprovePermanent("tool:bash")
	system.EnableSessionYolo("session")
	if err := system.LoadPolicyFromDirs(dir); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"smart", "off", "manual"} {
		system.SetMode(mode)
		decision := system.CheckCommand(context.Background(), "echo checkpoint now", "session")
		if decision.Approved || decision.RequiresApproval || !decision.RequiresHuman {
			t.Fatalf("ordinary approval path accepted a checkpoint: %+v", decision)
		}
	}
	if smart.Load() != 0 || external.Load() != 0 {
		t.Fatal("fresh checkpoint consulted an automatic/legacy approver")
	}
}

func TestPromptUserLiteralPrefixIncludesPathsAndShellSuffixes(t *testing.T) {
	engine := &PolicyEngine{rules: []rule{{action: RulePromptUser, pattern: "echo checkpoint"}}}
	for _, command := range []string{"echo checkpoint > /tmp/file", "echo checkpoint /path/with/slashes", "echo checkpoint; echo next", "  echo checkpoint\nnext"} {
		if action, _, matched := engine.check(command); !matched || action != RulePromptUser {
			t.Fatalf("prefix missed command with suffix: %q", command)
		}
	}
	if _, _, matched := engine.check("wrapper echo checkpoint"); matched {
		t.Fatal("literal prefix was treated as a shell-parser guarantee")
	}
}

func TestPromptUserDenyPrecedenceAndMalformedPatterns(t *testing.T) {
	enableExecPolicy(t)
	for _, content := range []string{"prompt_user: ['']\n", "prompt_user: ['[']\n"} {
		path := writeTestPolicy(t, content)
		system := NewSystem(Config{StorageDir: t.TempDir()})
		if err := system.LoadPolicyFromDirs(filepath.Dir(path)); err == nil {
			t.Fatal("invalid checkpoint policy silently disabled")
		}
		if err := LoadPolicy(path); err == nil {
			t.Fatal("global loader ignored invalid checkpoint pattern")
		}
	}
	path := writeTestPolicy(t, "allow: ['*']\nprompt_user: ['echo']\ndeny: ['echo blocked*']\n")
	system := NewSystem(Config{StorageDir: t.TempDir(), YoloMode: true})
	if err := system.LoadPolicyFromDirs(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if decision := system.CheckCommand(context.Background(), "echo blocked command", ""); decision.Approved || decision.RequiresHuman {
		t.Fatal("checkpoint overrode a deny")
	}
	if decision := system.CheckCommand(context.Background(), "printf safe", ""); !decision.Approved {
		t.Fatal("unmatched command behavior changed")
	}
}
