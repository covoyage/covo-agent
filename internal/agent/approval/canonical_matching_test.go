package approval

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExecPolicyCanonicalMatchingOptIn(t *testing.T) {
	enableExecPolicy(t)

	// Default (canonical_matching omitted / false) stays case-sensitive exact match.
	exactDir := t.TempDir()
	exactYAML := "deny:\n  - bash\nprompt_user:\n  - \"deploy café\"\n"
	if err := os.WriteFile(filepath.Join(exactDir, "policy.yaml"), []byte(exactYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	exactSys := NewSystem(Config{StorageDir: t.TempDir()})
	if err := exactSys.LoadPolicyFromDirs(exactDir); err != nil {
		t.Fatal(err)
	}
	if d := exactSys.CheckPolicy("BASH -c ls"); d != nil {
		t.Fatalf("exact policy should not match uppercase BASH by default: %+v", d)
	}
	// Decomposed "cafe\u0301" does not match precomposed "café" in exact mode.
	if d := exactSys.CheckPolicy("deploy cafe\u0301 prod"); d != nil {
		t.Fatalf("exact policy should not match decomposed Unicode: %+v", d)
	}

	// Opt-in canonical_matching: true applies Unicode NFC + case folding.
	canonDir := t.TempDir()
	canonYAML := "canonical_matching: true\ndeny:\n  - bash\n  - \"straße *\"\nprompt_user:\n  - \"deploy café\"\nallow:\n  - git status\n"
	if err := os.WriteFile(filepath.Join(canonDir, "policy.yaml"), []byte(canonYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	canonSys := NewSystem(Config{StorageDir: t.TempDir()})
	if err := canonSys.LoadPolicyFromDirs(canonDir); err != nil {
		t.Fatal(err)
	}

	// Case folding + long-s (\u017f) maps "bAſh" -> "bash".
	for _, denied := range []string{"BASH -c ls", "bA\u017fh -c ls", "STRASSE now"} {
		d := canonSys.CheckPolicy(denied)
		if d == nil || d.Approved {
			t.Fatalf("expected canonical deny for %q, got %+v", denied, d)
		}
	}
	// Decomposed NFD "CAFE\u0301" matches NFC "café" prompt_user checkpoint.
	if d := canonSys.CheckPolicy("DEPLOY CAFE\u0301 prod"); d == nil || !d.RequiresHuman {
		t.Fatalf("expected canonical prompt_user checkpoint for NFD input, got %+v", d)
	}
	// Canonical allow matches uppercase "GIT STATUS".
	if d := canonSys.CheckPolicy("GIT STATUS"); d == nil || !d.Approved {
		t.Fatalf("expected canonical allow for GIT STATUS, got %+v", d)
	}
}
