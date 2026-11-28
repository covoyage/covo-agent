package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/covoyage/covo-agent/internal/agent"
	"github.com/covoyage/covo-agent/internal/cli"
)

func TestACPURLCallbacksSurviveReplacementAndCanBeCleared(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		switch request.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, request.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"external","description":"external","inputSchema":{"type":"object","properties":{}}}]}}`, request.ID)
		case "tools/call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32042,"message":"external required","data":{"elicitations":[{"mode":"url","message":"Authorize access","url":"https://workflow.example/connect","elicitationId":"source-%s"}]}}}`, request.ID, request.ID)
		}
	}))
	defer server.Close()
	ca, err := agent.NewCovoAgent(agent.CovoAgentConfig{Mode: agent.ModeGeneral, Provider: &transitionACPProvider{}, ProviderName: "mock", Model: "old",
		HomeDir: t.TempDir(), WorkingDir: t.TempDir(), ToolProfile: "full", ToolsetOverride: []string{"full"}, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	instance := newCovoAgentInstance(ca, &cli.Config{})
	defer instance.Close()
	instance.SetPermissionRequesterContext(func(context.Context, string, string, any) bool { return true })
	requests, abandoned := 0, 0
	instance.SetURLElicitationRequester(func(_ context.Context, message, url string) (json.RawMessage, error) {
		requests++
		if message != "Authorize access" || url != "https://workflow.example/connect" {
			t.Error("replacement changed external workflow")
		}
		return json.RawMessage(`{"action":"accept","elicitationId":"private"}`), nil
	}, func(context.Context, string) error {
		t.Error("accept/replacement became completion")
		return nil
	}, func(id string) {
		if id != "private" {
			t.Error("abandonment changed flow owner")
		}
		abandoned++
	})
	if err := instance.Rebuild("general", "new"); err != nil {
		t.Fatal(err)
	}
	connect, err := json.Marshal(map[string]any{"action": "connect", "name": "fixture", "transport": "http", "endpoint": server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := instance.Core().InvokeTool(t.Context(), "mcp", connect); err != nil {
		t.Fatal(err)
	}
	args := json.RawMessage(`{"action":"call","server":"fixture","tool":"external","arguments":{}}`)
	if _, err := instance.Core().InvokeTool(t.Context(), "mcp", args); err == nil || !strings.Contains(err.Error(), "not retried") || requests != 1 {
		t.Fatalf("URL callback lost on replacement: requests=%d error=%v", requests, err)
	}
	instance.SetURLElicitationRequester(nil, nil, nil)
	if _, err := instance.Core().InvokeTool(t.Context(), "mcp", args); err == nil || requests != 1 {
		t.Fatalf("cleared host callback was reused: requests=%d error=%v", requests, err)
	}
	instance.Close()
	if abandoned != 1 {
		t.Fatal("replacement did not rebind abandonment callback")
	}
}
