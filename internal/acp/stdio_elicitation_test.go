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
	"testing"
)

func TestStandardACPFormElicitationActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("COVO_TEST_ACP_BINARY must be absolute")
	}
	cases := []string{"single", "multi", "custom", "decline", "malformed", "cancel", "sensitive", "unavailable"}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read model request: %v", err)
			http.Error(w, "read request", http.StatusBadRequest)
			return
		}
		var request struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "decode request", http.StatusBadRequest)
			return
		}
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"Form fixture title"},"finish_reason":"stop"}]}`)
			return
		}
		scenario, toolResult := "", ""
		for _, message := range request.Messages {
			var text string
			if err := json.Unmarshal(message.Content, &text); err != nil {
				continue
			}
			if message.Role == "user" {
				for _, candidate := range cases {
					if strings.Contains(text, "form fixture "+candidate) {
						scenario = candidate
					}
				}
			}
			if message.Role == "tool" {
				toolResult = text
			}
		}
		if scenario == "" {
			t.Error("model did not receive fixture task")
			http.Error(w, "missing fixture task", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if toolResult != "" {
			if scenario == "malformed" || scenario == "sensitive" {
				if !strings.HasPrefix(toolResult, "Error: ") || strings.Contains(toolResult, `"used_default":true`) {
					t.Errorf("protocol/sensitive failure became success: %s", toolResult)
				}
			} else {
				var answer struct {
					Response  string   `json:"response"`
					Responses []string `json:"responses"`
					Default   bool     `json:"used_default"`
				}
				if err := json.Unmarshal([]byte(toolResult), &answer); err != nil {
					t.Errorf("invalid tool answer: %s", toolResult)
				}
				want := map[string]string{"single": "B", "multi": "A, B, custom C", "custom": "custom C", "decline": "A", "unavailable": "A"}[scenario]
				if answer.Response != want || answer.Default != (scenario == "decline" || scenario == "unavailable") ||
					scenario == "multi" && len(answer.Responses) != 3 {
					t.Errorf("wrong structured answer: case=%s answer=%s", scenario, toolResult)
				}
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Question result observed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		name := "ask_user"
		arguments := `{"question":"Choose scope","options":["A","B"],"default":"A"}`
		if scenario == "multi" {
			name = "clarify"
			arguments = `{"question":"Choose scope","header":"Scope","options":[{"label":"A","description":"First choice"},{"label":"B"}],"multi_select":true,"default_choice":"A"}`
		} else if scenario == "sensitive" {
			arguments = `{"question":"Enter a password","default":"A"}`
		}
		delta := map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": "form-call-" + scenario, "type": "function",
			"function": map[string]string{"name": name, "arguments": arguments},
		}}}
		data, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": "tool_calls"}}})
		if err != nil {
			t.Errorf("encode model fixture: %v", err)
			return
		}
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	}))
	defer fixture.Close()
	home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	client := startInteropClientWithCapabilities(t, binary, home, state, cwd, fixture.URL,
		map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	for _, scenario := range cases {
		if scenario == "unavailable" {
			client.stop()
			client = startInteropClient(t, binary, home, state, cwd, fixture.URL)
		}
		var created struct {
			SessionID string `json:"sessionId"`
		}
		decodeInterop(t, client.call("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}), &created)
		shown := 0
		client.onElicitation = func(raw json.RawMessage) json.RawMessage {
			shown++
			var params struct {
				Mode            string          `json:"mode"`
				SessionID       string          `json:"sessionId"`
				ToolCallID      string          `json:"toolCallId"`
				RequestedSchema json.RawMessage `json:"requestedSchema"`
			}
			decodeInterop(t, raw, &params)
			if params.Mode != "form" || params.SessionID != created.SessionID || params.ToolCallID != "form-call-"+scenario {
				t.Fatalf("form was not bound to active session/tool: %s", raw)
			}
			if scenario == "multi" && !bytes.Contains(params.RequestedSchema, []byte(`"description":"First choice"`)) {
				t.Fatal("option description was lost")
			}
			switch scenario {
			case "multi":
				return json.RawMessage(`{"action":"accept","content":{"response":["A","B"],"response_custom":"custom C"}}`)
			case "custom":
				return json.RawMessage(`{"action":"accept","content":{"response":"A","response_custom":"custom C"}}`)
			case "decline":
				return json.RawMessage(`{"action":"decline","content":"ignored"}`)
			case "malformed":
				return json.RawMessage(`{"action":"accept","content":{"response":"unoffered"}}`)
			case "cancel":
				client.send(interopFrame{Method: "session/cancel", Params: json.RawMessage(fmt.Sprintf(`{"sessionId":%q}`, created.SessionID))})
				return nil
			case "sensitive", "unavailable":
				t.Fatalf("unavailable or sensitive form was requested: %s", raw)
			}
			return json.RawMessage(`{"action":"accept","content":{"response":"B"}}`)
		}
		client.updates = nil
		result := client.call("session/prompt", map[string]any{"sessionId": created.SessionID, "prompt": []any{
			map[string]string{"type": "text", "text": "form fixture " + scenario},
		}})
		if scenario == "cancel" {
			if !bytes.Contains(result, []byte(`"stopReason":"cancelled"`)) || bytes.Contains(bytes.Join(client.updates, nil), []byte(`"used_default":true`)) {
				t.Fatalf("cancelled form became a default: %s", result)
			}
		} else {
			interopContentID(t, client.updates, "agent_message_chunk", "Question result observed")
		}
		wantShown := 1
		if scenario == "sensitive" || scenario == "unavailable" {
			wantShown = 0
		}
		if shown != wantShown {
			t.Fatalf("case=%s shown=%d want=%d", scenario, shown, wantShown)
		}
		if scenario == "malformed" || scenario == "sensitive" {
			failed := false
			for _, raw := range client.updates {
				var update interopSessionUpdate
				decodeInterop(t, raw, &update)
				failed = failed || update.Update.ToolCallID == "form-call-"+scenario && update.Update.Status == "failed"
			}
			if !failed {
				t.Fatal("failed question was displayed as completed")
			}
		}
	}
	client.stop()
}
