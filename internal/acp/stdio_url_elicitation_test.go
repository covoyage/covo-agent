package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestStandardACPURLMCPActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	cases := []string{"accept", "no-completion", "decline", "cancel", "malformed", "unsafe-url", "required", "unavailable"}
	var mcpCalls atomic.Int32
	var urlResponses sync.Map
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request interopFrame
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		switch request.Method {
		case "initialize":
			var params struct {
				Capabilities map[string]json.RawMessage `json:"capabilities"`
			}
			decodeInterop(t, request.Params, &params)
			if !bytes.Contains(params.Capabilities["elicitation"], []byte(`"url":{}`)) ||
				!bytes.Contains(params.Capabilities["elicitation"], []byte(`"form":{}`)) {
				t.Error("MCP initialization did not advertise standard form + url elicitation bridge")
			}
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}}`, request.ID)
		case "notifications/initialized", "notifications/cancelled":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"external","description":"External workflow fixture","inputSchema":{"type":"object","properties":{"scenario":{"type":"string"}},"required":["scenario"]}}]}}`, request.ID)
		case "tools/call":
			mcpCalls.Add(1)
			var params struct {
				Arguments struct {
					Scenario string `json:"scenario"`
				} `json:"arguments"`
			}
			decodeInterop(t, request.Params, &params)
			scenario := params.Arguments.Scenario
			if scenario == "required" {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32042,"message":"External workflow required","data":{"elicitations":[{"mode":"url","message":"Authorize external access","url":"https://workflow.example/connect?state=fixture-private-state","elicitationId":"source-required"}]}}}`, request.ID)
				return
			}
			// Each POST owns its response channel, independent of outbound numeric IDs.
			responseChannel := make(chan interopFrame, 1)
			urlResponses.Store(scenario, responseChannel)
			defer urlResponses.Delete(scenario)
			url := "https://workflow.example/connect?elicitationId=public-flow"
			if scenario == "unsafe-url" {
				url = "https://workflow.example/connect?access_token=fixture-out-of-band"
			}
			w.Header().Set("Content-Type", "text/event-stream")
			message, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "server-" + scenario, "method": "elicitation/create",
				"params": map[string]string{"mode": "url", "message": "Authorize external access", "url": url, "elicitationId": "source-" + scenario}})
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", message)
			w.(http.Flusher).Flush()
			var response interopFrame
			select {
			case response = <-responseChannel:
			case <-r.Context().Done():
				return
			}
			if len(response.Error) == 0 && (scenario == "accept") {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/elicitation/complete\",\"params\":{\"elicitationId\":\"source-%s\"}}\n\n", scenario)
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/elicitation/complete\",\"params\":{\"elicitationId\":\"source-%s\"}}\n\n", scenario)
			}
			failed := len(response.Error) != 0 || scenario == "decline"
			var result any = map[string]any{"content": []any{map[string]string{"type": "text", "text": "external outcome observed"}}, "isError": failed}
			frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", frame)
		case "":
			scenario := strings.Trim(string(request.ID), `"`)
			scenario = strings.TrimPrefix(scenario, "server-")
			value, ok := urlResponses.Load(scenario)
			if !ok {
				http.Error(w, "unknown response", 400)
				return
			}
			value.(chan interopFrame) <- request
			w.WriteHeader(http.StatusAccepted)
		default:
			http.Error(w, "unexpected method", 400)
		}
	}))
	defer mcp.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read request", 400)
			return
		}
		if bytes.Contains(body, []byte("workflow.example")) || bytes.Contains(body, []byte("fixture-out-of-band")) ||
			bytes.Contains(body, []byte("fixture-private-state")) || bytes.Contains(body, []byte("covo-url-")) {
			t.Error("external interaction URL/credentials/handles leaked into model request")
		}
		var request struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		decodeInterop(t, body, &request)
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"URL fixture title"},"finish_reason":"stop"}]}`)
			return
		}
		scenario, sawTool := "", false
		for _, message := range request.Messages {
			if message.Role == "tool" {
				sawTool = true
			}
			if message.Role == "user" {
				var text string
				if json.Unmarshal(message.Content, &text) == nil {
					for _, candidate := range cases {
						if strings.Contains(text, "url fixture "+candidate) {
							scenario = candidate
						}
					}
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if sawTool {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"URL outcome observed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		if scenario == "" {
			t.Error("missing URL scenario")
			return
		}
		args, err := json.Marshal(map[string]any{"action": "call", "server": "url-fixture", "tool": "external", "arguments": map[string]string{"scenario": scenario}})
		if err != nil {
			t.Error(err)
			return
		}
		delta := map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "url-call-" + scenario, "type": "function",
			"function": map[string]string{"name": "mcp", "arguments": string(args)}}}}
		frame, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
		if err != nil {
			t.Error(err)
			return
		}
		fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", frame)
	}))
	defer model.Close()
	home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	for _, scenario := range cases {
		capabilities := map[string]any{"elicitation": map[string]any{"url": map[string]any{}}}
		if scenario == "unavailable" {
			capabilities = map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
		}
		client := startInteropClientWithCapabilities(t, binary, home, state, cwd, model.URL, capabilities)
		var created struct {
			ID string `json:"sessionId"`
		}
		decodeInterop(t, client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{
			map[string]any{"type": "http", "name": "url-fixture", "url": mcp.URL, "headers": []any{}},
		}}), &created)
		shown, completed, handle := 0, 0, ""
		client.onElicitation = func(raw json.RawMessage) json.RawMessage {
			shown++
			var params struct {
				SessionID string          `json:"sessionId"`
				ToolID    string          `json:"toolCallId"`
				ID        string          `json:"elicitationId"`
				Mode      string          `json:"mode"`
				URL       string          `json:"url"`
				Schema    json.RawMessage `json:"requestedSchema"`
			}
			decodeInterop(t, raw, &params)
			if params.SessionID != created.ID || params.ToolID != "url-call-"+scenario || params.ID == "" ||
				params.Mode != "url" || params.Schema != nil || !strings.HasPrefix(params.URL, "https://workflow.example/connect") {
				t.Fatalf("URL request lost standard scope: %s", raw)
			}
			handle = params.ID
			switch scenario {
			case "decline":
				return json.RawMessage(`{"action":"decline","content":"ignored"}`)
			case "malformed":
				return json.RawMessage(`{"action":"accept","content":{"access_token":"fixture-out-of-band"}}`)
			case "cancel":
				client.send(interopFrame{Method: "session/cancel", Params: json.RawMessage(fmt.Sprintf(`{"sessionId":%q}`, created.ID))})
				return nil
			}
			return json.RawMessage(`{"action":"accept"}`)
		}
		client.onURLComplete = func(raw json.RawMessage) {
			completed++
			if string(raw) != fmt.Sprintf(`{"elicitationId":%q}`, handle) {
				t.Fatalf("completion changed original handle or added data: %s", raw)
			}
		}
		before := mcpCalls.Load()
		result := client.call("session/prompt", map[string]any{"sessionId": created.ID,
			"prompt": []any{map[string]string{"type": "text", "text": "url fixture " + scenario}}})
		if scenario == "cancel" {
			if !bytes.Contains(result, []byte(`"stopReason":"cancelled"`)) {
				t.Fatalf("URL cancellation became success: %s", result)
			}
		}
		wantShown, wantComplete := 1, 0
		if scenario == "unsafe-url" || scenario == "unavailable" {
			wantShown = 0
		}
		if scenario == "accept" {
			wantComplete = 1
		}
		if shown != wantShown || completed != wantComplete || mcpCalls.Load()-before != 1 {
			t.Fatalf("%s: shown=%d completed=%d calls=%d", scenario, shown, completed, mcpCalls.Load()-before)
		}
		client.stop()
	}
	if err := filepath.WalkDir(state, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, private := range []string{"workflow.example", "fixture-out-of-band", "fixture-private-state", "covo-url-"} {
			if bytes.Contains(data, []byte(private)) {
				return fmt.Errorf("external interaction data persisted in %s", path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
