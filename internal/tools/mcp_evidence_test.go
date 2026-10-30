package tools

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/rollout"
	"github.com/covoyage/covo-agent/internal/session/sqlitefs"
	"github.com/covoyage/covonaut/agentcore"
)

func invokeEvidenceMCP(t *testing.T, recorder *rollout.Recorder, store *MCPStore, ctx context.Context, arguments string) (any, error) {
	t.Helper()
	var output any
	_, err := rollout.ToolEvidenceMiddleware(recorder)(func(ctx context.Context, call agentcore.ToolCall) (string, error) {
		var err error
		output, err = buildMCPTool(store).Func(ctx, json.RawMessage(call.Arguments))
		return "", err
	})(ctx, agentcore.ToolCall{ID: "native-call", Name: "mcp", Arguments: arguments})
	return output, err
}

func evidenceMCPFixture(call func(context.Context, string, map[string]any) (json.RawMessage, error)) (*MCPStore, *mcpServer) {
	client := &catalogMCPClient{call: call}
	server := &mcpServer{config: mcpServerConfig{Name: "server"}, client: client, tools: []mcpToolDef{catalogTool("query")}, catalogRevision: 7}
	store := NewMCPStore()
	store.servers["server"] = server
	return store, server
}

func TestMCPEvidencePreservesRawStructuresWithoutChangingVisibleResults(t *testing.T) {
	raw := json.RawMessage(" {\"content\":[{\"type\":\"text\",\"text\":\"visible\"},{\"type\":\"image\",\"data\":\"aW1hZ2U=\",\"mimeType\":\"image/png\"},{\"type\":\"resource\",\"resource\":{\"uri\":\"custom://resource\",\"text\":\"native resource\"}}],\"structuredContent\":{\"value\":9007199254740993},\"_meta\":{\"proof\":\"native\"},\"isError\":true} \n")
	store, server := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) { return raw, nil })
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	input := " {\"action\":\"call\",\"server\":\"server\",\"tool\":\"query\",\"arguments\":{\"key\":\"value\"}} "
	result, err := invokeEvidenceMCP(t, recorder, store, context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	visible := result.(map[string]any)
	if visible["status"] != "error" || visible["output"] != "visible" || len(visible) != 3 {
		t.Fatalf("model-visible output changed: %+v", visible)
	}
	snapshot, err := recorder.Rollout()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.MCPEvidence) != 2 {
		t.Fatal("missing native MCP evidence")
	}
	admitted, finished := snapshot.MCPEvidence[0], snapshot.MCPEvidence[1]
	if !bytes.Equal(finished.Response.Data, raw) || string(admitted.Caller.Arguments.Data) != input || admitted.Call.Reviewed ||
		admitted.Call.CatalogRevision != 7 || admitted.Call.Connection == "" || admitted.Call.Contract == nil || admitted.Call.SchemaFingerprint == "" {
		t.Fatal("raw response/call identity/contract was lost")
	}
	server.tools[0].InputSchema["type"] = "mutated"
	if !strings.Contains(string(admitted.Call.Contract.Data), `"type":"object"`) {
		t.Fatal("admitted contract follows live mutable catalog")
	}
}

func TestMCPCallEvidenceCapturesOldConnectionAcrossReplacement(t *testing.T) {
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	var store *MCPStore
	store, _ = evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) {
		store.mu.Lock()
		store.servers["server"] = &mcpServer{discoveryID: "replacement", catalogRevision: 99}
		store.mu.Unlock()
		return json.RawMessage(`{"content":[{"type":"text","text":"old connection result"}]}`), nil
	})
	if _, err := invokeEvidenceMCP(t, recorder, store, context.Background(), `{"action":"call","server":"server","tool":"query","arguments":{}}`); err != nil {
		t.Fatal(err)
	}
	snapshot, err := recorder.Rollout()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.MCPEvidence[0].Call.Connection == "replacement" || snapshot.MCPEvidence[0].Call.CatalogRevision != 7 {
		t.Fatal("completion rebound to the replacement connection")
	}
}

func TestMCPGuardFailureAndDisabledRecordingDoNotCreateEvidence(t *testing.T) {
	var calls atomic.Int64
	store, _ := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) {
		calls.Add(1)
		return json.RawMessage(`{"content":[]}`), nil
	})
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	ctx := context.WithValue(context.Background(), mcpDiscoveryGuardKey{}, mcpDiscoveryGuard{source: toolSearchSource{Server: "server", Tool: "query", Connection: "stale"}})
	if _, err := invokeEvidenceMCP(t, recorder, store, ctx, `{"action":"call","server":"server","tool":"query","arguments":{}}`); err == nil {
		t.Fatal("stale review was admitted")
	}
	if calls.Load() != 0 {
		t.Fatal("rejected call reached remote server")
	}
	snapshot, err := recorder.Rollout()
	if err != nil || len(snapshot.MCPEvidence) != 0 {
		t.Fatal("rejected call became admitted evidence")
	}
	if _, err := invokeEvidenceMCP(t, nil, store, context.Background(), `{"action":"call","server":"server","tool":"query","arguments":{}}`); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("disabled evidence changed MCP execution")
	}
}

func TestMCPRPCErrorEvidenceRetainsDataAndUnknownFields(t *testing.T) {
	raw := []byte(` {"code":-32000,"message":"failure","data":{"encrypted":"native"},"_meta":{"proof":true}} `)
	var native rpcError
	if err := json.Unmarshal(raw, &native); err != nil {
		t.Fatal(err)
	}
	store, _ := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) { return nil, &native })
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	if _, err := invokeEvidenceMCP(t, recorder, store, context.Background(), `{"action":"call","server":"server","tool":"query","arguments":{}}`); err == nil || !strings.Contains(err.Error(), "MCP error -32000: failure") {
		t.Fatal("RPC error behavior changed")
	}
	snapshot, err := recorder.Rollout()
	if err != nil {
		t.Fatal(err)
	}
	finished := snapshot.MCPEvidence[1]
	// json.Unmarshal passes the JSON value, excluding surrounding whitespace.
	if !bytes.Equal(finished.RPCError.Data, bytes.TrimSpace(raw)) || finished.Error == nil || finished.Outcome != "call_error_remote_outcome_unknown" {
		t.Fatal("native RPC error data was flattened or outcome was overstated")
	}
}

func TestMCPEvidenceOversizedResponseHasDigestNotPartialJSON(t *testing.T) {
	raw := json.RawMessage(`{"content":[{"type":"text","text":"` + strings.Repeat("x", rollout.MaxEvidencePayloadBytes) + `"}]}`)
	store, _ := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) { return raw, nil })
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	result, err := invokeEvidenceMCP(t, recorder, store, context.Background(), `{"action":"call","server":"server","tool":"query","arguments":{}}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.(map[string]any)["output"].(string)) != rollout.MaxEvidencePayloadBytes {
		t.Fatal("evidence cap changed tool output")
	}
	snapshot, err := recorder.Rollout()
	if err != nil {
		t.Fatal(err)
	}
	payload := snapshot.MCPEvidence[1].Response
	if payload.Captured || len(payload.Data) != 0 || payload.Bytes != len(raw) || payload.SHA256 == "" || payload.OmittedReason == "" {
		t.Fatal("oversized response retained as misleading partial evidence")
	}
}

func TestMCPEvidencePersistenceFailureNeverRepeatsRemoteOperation(t *testing.T) {
	for _, phase := range []string{"admitted", "finished"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			journal, err := rollout.NewStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			db, err := sql.Open("sqlite", sqlitefs.BuildDSN(dir))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			installFailure := func() {
				t.Helper()
				if _, err := db.Exec(`CREATE TRIGGER reject_evidence BEFORE INSERT ON rollout_events WHEN json_extract(new.data_json,'$.mcp_evidence.phase')='` + phase + `' BEGIN SELECT RAISE(ABORT,'offline'); END`); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int64
			store, _ := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) {
				calls.Add(1)
				if phase == "finished" {
					installFailure()
				}
				return json.RawMessage(`{"content":[{"type":"text","text":"remote write completed"}]}`), nil
			})
			if phase == "admitted" {
				installFailure()
			}
			recorder := rollout.NewRecorder(rollout.RecorderConfig{Store: journal})
			_, err = invokeEvidenceMCP(t, recorder, store, context.Background(), `{"action":"call","server":"server","tool":"query","arguments":{}}`)
			expected := int64(0)
			if phase == "finished" {
				expected = 1
			}
			if err == nil || recorder.Err() == nil || calls.Load() != expected {
				t.Fatalf("unsafe dispatch/retry behavior: calls=%d err=%v", calls.Load(), err)
			}
			if phase == "finished" && !strings.Contains(err.Error(), "do not retry automatically") {
				t.Fatal("post-dispatch failure concealed uncertain remote outcome")
			}
			if _, err := db.Exec(`DROP TRIGGER reject_evidence`); err != nil {
				t.Fatal(err)
			}
			if err := recorder.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != expected {
				t.Fatal("evidence recovery repeated the remote operation")
			}
		})
	}
}

func TestMCPEvidenceCapsArgumentsAndContractWithoutChangingDispatch(t *testing.T) {
	value := strings.Repeat("x", rollout.MaxEvidencePayloadBytes)
	store, server := evidenceMCPFixture(func(_ context.Context, _ string, arguments map[string]any) (json.RawMessage, error) {
		if arguments["value"] != value {
			t.Fatal("evidence cap changed remote arguments")
		}
		return json.RawMessage(`{"content":[]}`), nil
	})
	server.tools[0].Description = value
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	arguments := `{"action":"call","server":"server","tool":"query","arguments":{"value":"` + value + `"}}`
	if _, err := invokeEvidenceMCP(t, recorder, store, context.Background(), arguments); err != nil {
		t.Fatal(err)
	}
	snapshot, err := recorder.Rollout()
	if err != nil {
		t.Fatal(err)
	}
	admitted := snapshot.MCPEvidence[0]
	for _, payload := range []rollout.EvidencePayload{admitted.Call.Arguments, *admitted.Call.Contract, admitted.Caller.Arguments, admitted.Dispatch.Arguments} {
		if payload.Captured || len(payload.Data) != 0 || payload.Bytes <= rollout.MaxEvidencePayloadBytes || payload.OmittedReason == "" || payload.SHA256 == "" {
			t.Fatal("oversized arguments/contract were retained or mislabeled")
		}
	}
}

func TestCodeModeHostDelegationRetainsCallerAndRespectsToolGate(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		t.Run(map[bool]string{false: "denied", true: "allowed"}[allowed], func(t *testing.T) {
			recorder := rollout.NewRecorder(rollout.RecorderConfig{})
			var calls atomic.Int64
			store, _ := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) {
				calls.Add(1)
				return json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`), nil
			})
			core := agentcore.New(agentcore.Config{ExecutionConfig: agentcore.ExecutionConfig{
				Middleware: []agentcore.Middleware{rollout.ToolEvidenceMiddleware(recorder)},
				GlobalBefore: []agentcore.BeforeHook{func(context.Context, *agentcore.HookContext) error {
					if !allowed {
						return errors.New("permission denied")
					}
					return nil
				}},
			}})
			defer core.Close()
			core.RegisterTools(buildMCPTool(store))
			delegate := rollout.ToolEvidenceMiddleware(recorder)(func(ctx context.Context, _ agentcore.ToolCall) (string, error) {
				result, err := nestedRunCodeExecutor(core)(ctx, "mcp", json.RawMessage(`{"action":"call","server":"server","tool":"query","arguments":{}}`))
				if err != nil {
					return "", err
				}
				return result.(string), nil
			})
			_, err := delegate(context.Background(), agentcore.ToolCall{ID: "native-code", Name: "run_code", Arguments: `{"code":"original code"}`})
			if (err == nil) != allowed {
				t.Fatalf("tool gate behavior changed: %v", err)
			}
			snapshot, err := recorder.Rollout()
			if err != nil {
				t.Fatal(err)
			}
			if !allowed {
				if calls.Load() != 0 || len(snapshot.MCPEvidence) != 0 {
					t.Fatal("denied nested call produced remote work or admitted evidence")
				}
				return
			}
			if calls.Load() != 1 || len(snapshot.MCPEvidence) != 2 || snapshot.MCPEvidence[0].Caller.ID != "native-code" || snapshot.MCPEvidence[0].Caller.Name != "run_code" || snapshot.MCPEvidence[0].Dispatch.Name != "mcp" {
				t.Fatal("Code Mode delegation lost original call or bypassed executor")
			}
		})
	}
}

func TestMCPRPCErrorEvidenceAcrossTransports(t *testing.T) {
	for _, transport := range []string{"stdio", "http-json", "http-sse"} {
		t.Run(transport, func(t *testing.T) {
			rawError := `{"code":-32001,"message":"native failure","data":{"encrypted":"retained"},"_meta":{"proof":true}}`
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var client mcpClient
			if transport == "stdio" {
				writer := &captureMCPWriter{messages: make(chan []byte, 1)}
				stdio := &stdioClient{stdin: writer, pending: make(map[int64]chan<- rpcResponse)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					select {
					case data := <-writer.messages:
						var request rpcRequest
						if err := json.Unmarshal(data, &request); err != nil {
							t.Error(err)
							return
						}
						stdio.scanner = bufio.NewScanner(strings.NewReader(fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"error\":%s}\n", request.ID, rawError)))
						stdio.readLoop()
					case <-ctx.Done():
					}
				}()
				defer func() { cancel(); stdio.Close(); <-done }()
				client = stdio
			} else {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var request rpcRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					response := fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"error\":%s}", request.ID, rawError)
					if transport == "http-sse" {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, "data: %s\n\n", response)
					} else {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, response)
					}
				}))
				defer server.Close()
				client = &httpClient{endpoint: server.URL, httpCli: server.Client()}
				defer client.Close()
			}
			store, server := evidenceMCPFixture(nil)
			server.client = client
			recorder := rollout.NewRecorder(rollout.RecorderConfig{})
			if _, err := invokeEvidenceMCP(t, recorder, store, ctx, `{"action":"call","server":"server","tool":"query","arguments":{}}`); err == nil {
				t.Fatal("native error disappeared")
			}
			snapshot, err := recorder.Rollout()
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.MCPEvidence) != 2 || snapshot.MCPEvidence[1].RPCError == nil || string(snapshot.MCPEvidence[1].RPCError.Data) != rawError {
				t.Fatal("transport flattened native RPC error evidence")
			}
		})
	}
}

func TestMCPTransportErrorRetainsContextCancellation(t *testing.T) {
	store, _ := evidenceMCPFixture(func(context.Context, string, map[string]any) (json.RawMessage, error) { return nil, context.Canceled })
	recorder := rollout.NewRecorder(rollout.RecorderConfig{})
	_, err := invokeEvidenceMCP(t, recorder, store, context.Background(), `{"action":"call","server":"server","tool":"query","arguments":{}}`)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("capture masked transport cancellation")
	}
}
