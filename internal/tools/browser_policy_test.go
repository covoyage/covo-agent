package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	builtin "github.com/covoyage/covonaut/tools"
)

func TestBrowserPolicyPrecedenceAndActions(t *testing.T) {
	policy := &BrowserPolicyConfig{
		DefaultOriginPolicy: &BrowserOriginPolicy{
			Access:    "deny",
			Downloads: "deny",
			Uploads:   "deny",
		},
		Origins: map[string]BrowserOriginPolicy{
			"*.example.com": {
				Access:    "allow",
				Downloads: "deny",
			},
			"docs.example.com": {
				Downloads: "allow",
			},
			"https://docs.example.com:443": {
				Uploads: "allow",
			},
			"https://blocked.example.com": {
				Access: "deny",
			},
		},
	}

	// Default policy denies unlisted origins.
	if err := policy.CheckAccess("https://other.org/page"); err == nil {
		t.Fatal("expected unlisted origin access denied")
	}
	// Wildcard allows access on sub.example.com, inherits deny for downloads/uploads.
	if err := policy.CheckAccess("https://sub.example.com/a"); err != nil {
		t.Fatalf("expected wildcard access allowed: %v", err)
	}
	if err := policy.CheckDownloads("https://sub.example.com/file.zip"); err == nil {
		t.Fatal("expected wildcard downloads denied")
	}
	if err := policy.CheckUploads("https://sub.example.com/upload"); err == nil {
		t.Fatal("expected wildcard uploads denied")
	}
	// Exact origin (normalized default port :443) overrides host/wildcard for uploads.
	if err := policy.CheckUploads("https://docs.example.com/upload"); err != nil {
		t.Fatalf("expected exact normalized origin upload allowed: %v", err)
	}
	// Exact origin overrides wildcard to deny access.
	if err := policy.CheckAccess("https://blocked.example.com/secret"); err == nil {
		t.Fatal("expected explicit origin deny to override wildcard")
	}
}

func TestBrowserPolicyFailsClosedWithoutCurrentOrigin(t *testing.T) {
	ext := NewBrowserToolsExtension(builtin.ExtensionConfig{Browser: &builtin.BrowserToolConfig{}}, nil, BrowserOptions{Policy: &BrowserPolicyConfig{}})
	if err := ext.checkBrowserOriginURL(""); err == nil {
		t.Fatal("empty current URL was accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ext.checkCurrentOrigin(ctx); err == nil || !strings.Contains(err.Error(), "cannot determine current origin") {
		t.Fatalf("unavailable current URL did not fail closed: %v", err)
	}
	if err := NewBrowserToolsExtension(builtin.ExtensionConfig{Browser: &builtin.BrowserToolConfig{}}, nil).checkBrowserOriginURL(""); err != nil {
		t.Fatalf("empty policy changed behavior: %v", err)
	}
}

func TestBrowserToolsExtensionEnforcesNavigateOriginPolicyBeforeBoot(t *testing.T) {
	ext := NewBrowserToolsExtension(
		builtin.ExtensionConfig{
			Browser: &builtin.BrowserToolConfig{Headless: true},
		},
		nil,
		BrowserOptions{
			Policy: &BrowserPolicyConfig{
				DefaultOriginPolicy: &BrowserOriginPolicy{Access: "deny"},
				Origins: map[string]BrowserOriginPolicy{
					"https://allowed.example.com": {Access: "allow"},
				},
			},
		},
	)
	raw, _ := json.Marshal(map[string]any{
		"action": "navigate",
		"url":    "https://forbidden.example.com/admin",
	})
	_, err := ext.run(context.Background(), raw)
	if err == nil || !strings.Contains(err.Error(), "browser policy") {
		t.Fatalf("expected browser policy denial before browser boot, got: %v", err)
	}
	if ext.driver != nil {
		t.Fatal("denied navigate should not boot Chromium")
	}
}
