package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This client deliberately does not use SDK protocol types or private metadata.
type interopFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

type interopLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *interopLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(p)
}

func (l *interopLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

type interopClient struct {
	t             *testing.T
	input         io.WriteCloser
	messages      chan interopFrame
	readErr       chan error
	stderr        *interopLog
	stop          func()
	nextID        int
	updates       [][]byte
	permission    []string
	cwd           string
	onUpdate      func(json.RawMessage)
	onElicitation func(json.RawMessage) json.RawMessage
	onURLComplete func(json.RawMessage)
	onPermission  func(json.RawMessage) json.RawMessage
}

func startInteropClient(t *testing.T, binary, home, state, cwd, endpoint string) *interopClient {
	return startInteropClientWithCapabilities(t, binary, home, state, cwd, endpoint, map[string]any{})
}

func startInteropClientWithCapabilities(t *testing.T, binary, home, state, cwd, endpoint string, capabilities map[string]any) *interopClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	cmd := exec.CommandContext(ctx, binary, "acp", "--state-dir", state)
	cmd.Dir = cwd
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PROVIDER=openai",
		"AGENT_MODEL=gpt-5.6", "OPENAI_API_KEY=local-fixture",
		"OPENAI_BASE_URL=" + endpoint + "/v1",
		"COVO_WORKSPACE_ONLY=true",
	}
	c := &interopClient{t: t, messages: make(chan interopFrame, 256), readErr: make(chan error, 1), stderr: &interopLog{}, cwd: cwd}
	cmd.Stderr = c.stderr
	var err error
	c.input, err = cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		scanner := bufio.NewScanner(output)
		scanner.Buffer(make([]byte, 4096), 4<<20)
		for scanner.Scan() {
			var frame interopFrame
			if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
				c.readErr <- fmt.Errorf("non-JSON stdout: %w", err)
				return
			}
			select {
			case c.messages <- frame:
			case <-ctx.Done():
				return
			}
		}
		err := scanner.Err()
		if err == nil {
			err = io.EOF
		}
		c.readErr <- err
	}()
	done := make(chan struct{})
	var waitErr error
	go func() {
		<-readDone
		waitErr = cmd.Wait()
		close(done)
	}()
	var once sync.Once
	c.stop = func() {
		once.Do(func() {
			defer cancel()
			if err := c.input.Close(); err != nil {
				t.Errorf("close ACP stdin: %v", err)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				cancel()
				<-done
				t.Error("ACP process did not stop after stdin closed")
			}
			if waitErr != nil {
				t.Errorf("ACP process: %v\n%s", waitErr, c.stderr.String())
			}
		})
	}
	t.Cleanup(c.stop)
	result := c.call("initialize", map[string]any{
		"protocolVersion": 1, "clientCapabilities": capabilities,
		"clientInfo": map[string]string{"name": "independent-stdio-fixture", "version": "1"},
	})
	var initialized struct {
		ProtocolVersion int `json:"protocolVersion"`
		AgentInfo       struct {
			Name string `json:"name"`
		} `json:"agentInfo"`
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
			Prompt      struct {
				Image           bool `json:"image"`
				EmbeddedContext bool `json:"embeddedContext"`
			} `json:"promptCapabilities"`
			Sessions map[string]json.RawMessage `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	decodeInterop(t, result, &initialized)
	if initialized.ProtocolVersion != 1 || initialized.AgentInfo.Name != "covo-agent" || !initialized.AgentCapabilities.LoadSession {
		t.Fatalf("unexpected initialize result: %s", result)
	}
	if !initialized.AgentCapabilities.Prompt.Image || !initialized.AgentCapabilities.Prompt.EmbeddedContext {
		t.Fatal("image/embedded-context capabilities not advertised")
	}
	for _, capability := range []string{"fork", "close", "delete", "additionalDirectories"} {
		if _, supported := initialized.AgentCapabilities.Sessions[capability]; !supported {
			t.Fatalf("missing implemented session capability %q", capability)
		}
	}
	return c
}

func decodeInterop(t *testing.T, raw json.RawMessage, target any) {
	t.Helper()
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

func (c *interopClient) send(frame interopFrame) {
	c.t.Helper()
	frame.JSONRPC = "2.0"
	if err := json.NewEncoder(c.input).Encode(frame); err != nil {
		c.t.Fatal(err)
	}
}

func (c *interopClient) request(method string, params any) int {
	c.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		c.t.Fatal(err)
	}
	c.nextID++
	c.send(interopFrame{ID: json.RawMessage(fmt.Sprint(c.nextID)), Method: method, Params: raw})
	return c.nextID
}

func (c *interopClient) receive(id int) interopFrame {
	c.t.Helper()
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case frame := <-c.messages:
			if frame.JSONRPC != "2.0" {
				c.t.Fatalf("invalid JSON-RPC version: %+v", frame)
			}
			switch frame.Method {
			case "session/update":
				c.updates = append(c.updates, frame.Params)
				if c.onUpdate != nil {
					c.onUpdate(frame.Params)
				}
			case "session/request_permission":
				var params struct {
					ToolCall struct {
						ID        string         `json:"toolCallId"`
						Input     map[string]any `json:"rawInput"`
						Locations []struct {
							Path string `json:"path"`
						} `json:"locations"`
					} `json:"toolCall"`
					Options []struct {
						ID   string `json:"optionId"`
						Kind string `json:"kind"`
					} `json:"options"`
				}
				decodeInterop(c.t, frame.Params, &params)
				path, _ := params.ToolCall.Input["path"].(string)
				command, _ := params.ToolCall.Input["command"].(string)
				if path != "" || command != "" {
					if path == "" {
						path, _ = params.ToolCall.Input["workdir"].(string)
					}
					if path == "" {
						path = c.cwd
					} else if !filepath.IsAbs(path) {
						path = filepath.Join(c.cwd, path)
					}
					if len(params.ToolCall.Locations) != 1 || params.ToolCall.Locations[0].Path != filepath.Clean(path) {
						c.t.Fatalf("permission preview lost its actual file/workdir location: %s", frame.Params)
					}
				}
				option := ""
				for _, offered := range params.Options {
					if offered.Kind != "allow_once" && offered.Kind != "reject_once" {
						c.t.Fatalf("unexpected persistent permission: %s", frame.Params)
					}
					if offered.Kind == "allow_once" {
						option = offered.ID
					}
				}
				if len(frame.ID) == 0 || params.ToolCall.ID == "" || option == "" {
					c.t.Fatalf("invalid permission request: %s", frame.Params)
				}
				c.permission = append(c.permission, params.ToolCall.ID)
				if c.onPermission != nil {
					if result := c.onPermission(frame.Params); result != nil {
						c.send(interopFrame{ID: frame.ID, Result: result})
					}
					continue
				}
				result, err := json.Marshal(map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": option}})
				if err != nil {
					c.t.Fatal(err)
				}
				c.send(interopFrame{ID: frame.ID, Result: result})
			case "elicitation/create":
				if c.onElicitation == nil || len(frame.ID) == 0 {
					c.t.Fatalf("unexpected elicitation request: %s", frame.Params)
				}
				if result := c.onElicitation(frame.Params); result != nil {
					c.send(interopFrame{ID: frame.ID, Result: result})
				}
			case "elicitation/complete":
				if c.onURLComplete == nil || len(frame.ID) != 0 {
					c.t.Fatalf("unexpected URL completion: %s", frame.Params)
				}
				c.onURLComplete(frame.Params)
			case "":
				if string(frame.ID) != fmt.Sprint(id) {
					c.t.Fatalf("unexpected response ID %s, want %d", frame.ID, id)
				}
				return frame
			default:
				c.t.Fatalf("unexpected server method: %s", frame.Method)
			}
		case err := <-c.readErr:
			c.t.Fatalf("read ACP: %v\n%s", err, c.stderr.String())
		case <-timeout.C:
			c.t.Fatalf("ACP response timeout\n%s", c.stderr.String())
		}
	}
}

func (c *interopClient) call(method string, params any) json.RawMessage {
	c.t.Helper()
	response := c.receive(c.request(method, params))
	if len(response.Error) > 0 {
		c.t.Fatalf("%s failed: %s", method, response.Error)
	}
	return response.Result
}

func TestStandardACPActualProcess(t *testing.T) {
	binary := os.Getenv("COVO_TEST_ACP_BINARY")
	if binary == "" {
		t.Skip("set COVO_TEST_ACP_BINARY to a built covo-agent executable")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("COVO_TEST_ACP_BINARY must be absolute")
	}
	home, state, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "input.txt"), []byte("read-fixture-content"), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	var readObserved atomic.Bool
	var imageObserved atomic.Bool
	var effortObserved atomic.Bool
	thoughtReceived := make(chan struct{})
	textReceived := make(chan struct{})
	const fixtureImage = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aV1sAAAAASUVORK5CYII="
	imageBytes, err := base64.StdEncoding.DecodeString(fixtureImage)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "image.png"), imageBytes, 0600); err != nil {
		t.Fatal(err)
	}
	cancelStarted, cancelFinished, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read model request: %v", err)
			http.Error(w, "read request", http.StatusBadRequest)
			return
		}
		if bytes.Contains(body, []byte("display-only fixture text")) {
			t.Error("user-only content reached a model or auxiliary request")
		}
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer local-fixture" {
			t.Errorf("unexpected model endpoint: %s", r.URL)
			http.Error(w, "unexpected endpoint", http.StatusBadRequest)
			return
		}
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "decode request", http.StatusBadRequest)
			return
		}
		if !request.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"auxiliary","choices":[{"index":0,"message":{"role":"assistant","content":"Fixture session summary"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`)
			return
		}
		if bytes.Contains(body, []byte("read-fixture-content")) {
			readObserved.Store(true)
		}
		step := requests.Add(1)
		if step == 1 {
			if !bytes.Contains(body, []byte("synthetic input context")) {
				t.Error("assistant-only context did not reach the model")
			}
			if bytes.Contains(body, []byte("data:image/png;base64,"+fixtureImage)) && bytes.Contains(body, []byte("embedded resource fixture")) {
				imageObserved.Store(true)
			}
			if bytes.Contains(body, []byte(`"reasoning_effort":"high"`)) {
				effortObserved.Store(true)
			}
			if bytes.Count(body, []byte("standard fixture task")) != 1 {
				t.Error("rich prompt duplicated visible user text")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"rejected fixture thinking\"}}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-thoughtReceived:
			case <-r.Context().Done():
				return
			case <-release:
				return
			case <-time.After(10 * time.Second):
				t.Error("thinking was not published before the model response ended")
				return
			}
		}
		if step == 7 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"permanent fixture failure","type":"invalid_request_error","code":"invalid_request_error"}}`)
			return
		}
		if step == 8 {
			close(cancelStarted)
			defer close(cancelFinished)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		delta := map[string]any{"content": "accepted fixture answer"}
		finish := "stop"
		switch step {
		case 1:
			delta = map[string]any{}
		case 2, 3, 4:
			names := map[int64]string{2: "read", 3: "write_file", 4: "bash"}
			arguments := map[int64]string{
				2: `{"path":"input.txt"}`,
				3: `{"path":"output.txt","content":"standard ACP write"}`,
				4: `{"command":"printf 'once\\n' >> executions.txt"}`,
			}
			calls := []any{map[string]any{
				"index": 0, "id": fmt.Sprintf("call-%d", step), "type": "function",
				"function": map[string]string{"name": names[step], "arguments": arguments[step]},
			}}
			if step == 2 {
				calls = append(calls, map[string]any{
					"index": 1, "id": "call-image", "type": "function",
					"function": map[string]string{"name": "read", "arguments": `{"path":"image.png"}`},
				})
			}
			delta = map[string]any{"tool_calls": calls}
			finish = "tool_calls"
		case 5, 6:
		default:
			t.Errorf("unexpected model invocation %d", step)
			http.Error(w, "unexpected invocation", http.StatusBadRequest)
			return
		}
		if step == 5 {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"accepted fixture answer\"}}]}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-textReceived:
			case <-r.Context().Done():
				return
			case <-release:
				return
			case <-time.After(10 * time.Second):
				t.Error("text was not published before the model response ended")
				return
			}
			delta = map[string]any{}
		}
		chunk, err := json.Marshal(map[string]any{
			"id": fmt.Sprintf("completion-%d", step), "model": "gpt-5.6",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13},
		})
		if err != nil {
			t.Errorf("encode model response: %v", err)
			http.Error(w, "encode response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
	}))
	t.Cleanup(fixture.Close)
	t.Cleanup(func() { close(release) })

	client := startInteropClient(t, binary, home, state, cwd, fixture.URL)
	var thoughtOnce, textOnce sync.Once
	client.onUpdate = func(update json.RawMessage) {
		if bytes.Contains(update, []byte("rejected fixture thinking")) {
			thoughtOnce.Do(func() { close(thoughtReceived) })
		}
		if bytes.Contains(update, []byte("accepted fixture answer")) {
			textOnce.Do(func() { close(textReceived) })
		}
	}
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	var created struct {
		SessionID     string            `json:"sessionId"`
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	decodeInterop(t, client.call("session/new", params), &created)
	if created.SessionID == "" || len(created.ConfigOptions) < 2 {
		t.Fatalf("missing standard session/config options: %+v", created)
	}
	session := created.SessionID
	options := client.call("session/set_config_option", map[string]string{"sessionId": session, "configId": "mode", "value": "code"})
	if !bytes.Contains(options, []byte(`"currentValue":"code"`)) {
		t.Fatalf("mode configuration was not applied: %s", options)
	}
	options = client.call("session/set_config_option", map[string]string{"sessionId": session, "configId": "effort", "value": "high"})
	if !bytes.Contains(options, []byte(`"currentValue":"high"`)) {
		t.Fatal("effort config was not applied", string(options))
	}
	prompt := func(text string) map[string]any {
		return map[string]any{"sessionId": session, "prompt": []any{map[string]string{"type": "text", "text": text}}}
	}
	var outcome struct {
		StopReason string `json:"stopReason"`
		Usage      struct {
			TotalTokens int `json:"totalTokens"`
		} `json:"usage"`
	}
	firstPrompt := map[string]any{"sessionId": session, "prompt": []any{
		map[string]string{"type": "text", "text": "standard fixture task"},
		map[string]any{"type": "text", "text": "synthetic input context", "annotations": map[string]any{"audience": []string{"assistant"}}},
		map[string]any{"type": "text", "text": "display-only fixture text", "annotations": map[string]any{"audience": []string{"user"}}},
		map[string]string{"type": "image", "mimeType": "image/png", "data": fixtureImage},
		map[string]any{"type": "resource", "resource": map[string]string{"uri": "fixture://instructions", "mimeType": "text/plain", "text": "embedded resource fixture"}},
	}}
	decodeInterop(t, client.call("session/prompt", firstPrompt), &outcome)
	if outcome.StopReason != "end_turn" || outcome.Usage.TotalTokens != 65 || requests.Load() != 5 || !readObserved.Load() {
		t.Fatalf("incorrect accepted/rejected usage or tool loop: %+v, requests=%d, read=%v", outcome, requests.Load(), readObserved.Load())
	}
	if !imageObserved.Load() || !effortObserved.Load() {
		t.Fatalf("rich input or effort did not reach model: image=%v effort=%v", imageObserved.Load(), effortObserved.Load())
	}
	for path, want := range map[string]string{"output.txt": "standard ACP write", "executions.txt": "once\n"} {
		got, err := os.ReadFile(filepath.Join(cwd, path))
		if err != nil || string(got) != want {
			t.Fatalf("tool effect %s = %q, want %q: %v", path, got, want, err)
		}
	}
	wire := bytes.Join(client.updates, []byte("\n"))
	for _, invalid := range []string{"message_reset", "attempt_id"} {
		if bytes.Contains(wire, []byte(invalid)) {
			t.Fatalf("rejected/nonstandard output escaped: %s", wire)
		}
		if bytes.Count(wire, []byte("rejected fixture thinking")) != 1 {
			t.Fatal("live thinking was lost or duplicated")
		}
	}
	if bytes.Count(wire, []byte("accepted fixture answer")) != 1 || len(client.permission) < 2 {
		t.Fatalf("missing accepted text or tool permissions: %s", wire)
	}
	liveUserID := interopContentID(t, client.updates, "user_message_chunk", "standard fixture task")
	liveAnswerID := interopContentID(t, client.updates, "agent_message_chunk", "accepted fixture answer")
	used, size := interopContextUsage(t, client.updates)
	if used <= int64(outcome.Usage.TotalTokens) || size <= used {
		t.Fatalf("context usage is not current request pressure: used=%d size=%d billed=%d", used, size, outcome.Usage.TotalTokens)
	}
	assertInteropToolOutput(t, client.updates, cwd)
	for _, id := range client.permission {
		if !bytes.Contains(wire, []byte(`"toolCallId":"`+id+`"`)) {
			t.Fatalf("permission ID %s not correlated with tool updates", id)
		}
	}
	client.stop()

	client = startInteropClient(t, binary, home, state, cwd, fixture.URL)
	params["sessionId"] = session
	resumed := client.call("session/resume", params)
	if !bytes.Contains(resumed, []byte(`"currentValue":"high"`)) {
		t.Fatal("resume lost persisted effort", string(resumed))
	}
	if len(client.updates) != 0 {
		t.Fatal("resume replayed conversation history")
	}
	client.call("session/load", params)
	replay := bytes.Join(client.updates, []byte("\n"))
	assertRichReplay := func(replay []byte) {
		t.Helper()
		for _, content := range []string{"standard fixture task", "synthetic input context", "display-only fixture text", "embedded resource fixture", "accepted fixture answer"} {
			if count := bytes.Count(replay, []byte(content)); count != 1 {
				t.Fatalf("persisted rich content count=%d, want 1 for %q: %s", count, content, replay)
			}
		}
		if bytes.Count(replay, []byte(fixtureImage)) != 2 {
			t.Fatal("user image or native tool-result image lost on replay")
		}
	}
	assertRichReplay(replay)
	if interopContentID(t, client.updates, "user_message_chunk", "standard fixture task") != liveUserID ||
		interopContentID(t, client.updates, "agent_message_chunk", "accepted fixture answer") != liveAnswerID {
		t.Fatal("live message IDs changed after process restart")
	}
	assertInteropToolOutput(t, client.updates, cwd)
	fork := client.call("session/fork", params)
	var forked struct {
		SessionID string `json:"sessionId"`
	}
	decodeInterop(t, fork, &forked)
	if forked.SessionID == "" || forked.SessionID == session || !bytes.Contains(fork, []byte(`"currentValue":"high"`)) {
		t.Fatal("fork did not preserve independent session/configuration", string(fork))
	}
	client.call("session/close", map[string]string{"sessionId": forked.SessionID})
	forkParams := map[string]any{"sessionId": forked.SessionID, "cwd": cwd, "mcpServers": []any{}}
	client.call("session/resume", forkParams)
	client.updates = nil
	client.call("session/load", forkParams)
	assertRichReplay(bytes.Join(client.updates, []byte("\n")))
	if interopContentID(t, client.updates, "agent_message_chunk", "accepted fixture answer") != liveAnswerID {
		t.Fatal("fork changed inherited message identity")
	}
	client.call("session/delete", map[string]string{"sessionId": forked.SessionID})
	deleted := client.receive(client.request("session/load", forkParams))
	if len(deleted.Error) == 0 {
		t.Fatal("deleted fork was silently recreated")
	}
	client.call("session/close", map[string]string{"sessionId": session})
	client.call("session/resume", params)
	client.updates = nil
	client.call("session/load", params)
	assertRichReplay(bytes.Join(client.updates, []byte("\n")))
	if requests.Load() != 5 {
		t.Fatalf("restoring history reran the model: %d invocations", requests.Load())
	}
	content, err := os.ReadFile(filepath.Join(cwd, "executions.txt"))
	if err != nil || string(content) != "once\n" {
		t.Fatalf("restoring history replayed tools: %q, %v", content, err)
	}
	client.call("session/prompt", prompt("standard follow-up"))
	failed := client.receive(client.request("session/prompt", prompt("fail explicitly")))
	if len(failed.Error) == 0 || len(failed.Result) != 0 {
		t.Fatalf("model failure became success: %+v", failed)
	}
	id := client.request("session/prompt", prompt("cancel this prompt"))
	select {
	case <-cancelStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("cancel fixture did not reach provider")
	}
	raw, err := json.Marshal(map[string]string{"sessionId": session})
	if err != nil {
		t.Fatal(err)
	}
	client.send(interopFrame{Method: "session/cancel", Params: raw})
	cancelled := client.receive(id)
	if len(cancelled.Error) > 0 || !bytes.Contains(cancelled.Result, []byte(`"stopReason":"cancelled"`)) {
		t.Fatalf("incorrect cancellation outcome: %+v", cancelled)
	}
	select {
	case <-cancelFinished:
	case <-time.After(10 * time.Second):
		t.Fatal("ACP cancellation did not interrupt the provider request")
	}
	client.stop()
	if requests.Load() != 8 {
		t.Fatalf("unexpected retry/replay: %d model invocations", requests.Load())
	}
}
