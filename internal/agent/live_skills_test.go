package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveSkillCatalogDeliversUserTurnDeltasWithoutMutatingSystemPrompt(t *testing.T) {
	workDir := t.TempDir()
	homeDir := t.TempDir()
	skillsRoot := filepath.Join(workDir, "skills")
	writeSkill := func(name, desc, body string) {
		dir := filepath.Join(skillsRoot, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill("initial-skill", "Initial skill desc", "initial body")

	provider := &thinkingCaptureProvider{}
	ca, err := NewCovoAgent(CovoAgentConfig{
		Mode:          ModeGeneral,
		Provider:      provider,
		ProviderName:  "mock",
		Model:         "mock",
		HomeDir:       homeDir,
		WorkingDir:    workDir,
		WorkspaceOnly: true,
		ToolProfile:   "minimal",
		Logger:        slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ca.Close()

	// Turn 1: initial catalog is in system prompt; no delta message yet.
	if _, err := ca.RunDirect(context.Background(), "turn one"); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	req1 := provider.requests[0]
	provider.mu.Unlock()
	sysPrompt1 := req1.Messages[0].Content
	if !strings.Contains(sysPrompt1, "initial-skill") {
		t.Fatalf("initial system prompt missing initial-skill")
	}
	for _, m := range req1.Messages {
		if m.Name == "covo_skill_catalog_delta" {
			t.Fatalf("unexpected delta before any skill change: %+v", m)
		}
	}

	// Add a brand-new skill while the session is already running!
	writeSkill("hot-added", "Hot added skill", "hot body content")

	// Turn 2: System prompt stays byte-identical (preserving KV prefix cache),
	// while a user-turn <skill_catalog_delta> announces "+ hot-added".
	if _, err := ca.RunDirect(context.Background(), "turn two"); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	req2 := provider.requests[1]
	provider.mu.Unlock()
	if req2.Messages[0].Content != sysPrompt1 {
		t.Fatal("system prompt mutated after adding a live skill (broke KV prefix stability)")
	}
	sawDelta := false
	for _, m := range req2.Messages {
		if m.Name == "covo_skill_catalog_delta" && strings.Contains(m.Content, "+ hot-added: Hot added skill") {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatalf("expected <skill_catalog_delta> announcing + hot-added in turn 2 messages: %+v", req2.Messages)
	}

	// Explicit /skill:hot-added works immediately without session restart.
	if _, err := ca.RunDirect(context.Background(), "/skill:hot-added do it"); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	req3 := provider.requests[2]
	provider.mu.Unlock()
	expanded := false
	for _, m := range req3.Messages {
		if strings.Contains(m.Content, "hot body content") {
			expanded = true
		}
	}
	if !expanded {
		t.Fatalf("live-added skill did not expand on /skill:hot-added")
	}

	// InspectSkills also sees hot-added immediately.
	entries := ca.InspectSkills()
	foundInspect := false
	for _, entry := range entries {
		if entry.Name == "hot-added" && entry.Kept {
			foundInspect = true
		}
	}
	if !foundInspect {
		t.Fatalf("InspectSkills missing live-added skill: %+v", entries)
	}
}
