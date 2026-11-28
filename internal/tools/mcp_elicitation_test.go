package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mcpURLTestContext(t *testing.T, action string, completions chan<- string) context.Context {
	t.Helper()
	return context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
		request: func(_ context.Context, message, url string) (json.RawMessage, error) {
			if message != "Authorize access" || url != "https://workflow.example/connect" {
				t.Errorf("incorrect URL transport: %q %q", message, url)
			}
			return json.RawMessage(fmt.Sprintf(`{"action":%q,"elicitationId":"private-acp-handle"}`, action)), nil
		},
		complete: func(_ context.Context, id string) error {
			completions <- id
			return nil
		},
	})
}

func TestMCPStdioURLReverseRequestsPreserveIDsAndDoNotBecomeResponses(t *testing.T) {
	for _, serverID := range []string{`1`, `"server-request"`} {
		t.Run(serverID, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer writer.Close()
			defer reader.Close()
			input := &captureMCPWriter{messages: make(chan []byte, 8)}
			client := &stdioClient{stdin: input, scanner: bufio.NewScanner(reader), pending: make(map[int64]chan<- rpcResponse)}
			defer client.Close()
			go client.readLoop()
			completions := make(chan string, 4)
			done := make(chan error, 1)
			go func() {
				result, err := client.CallTool(mcpURLTestContext(t, "accept", completions), "external", nil)
				if err == nil && string(result) != `{"content":[{"type":"text","text":"finished"}]}` {
					err = fmt.Errorf("incorrect tool result: %s", result)
				}
				done <- err
			}()
			request := <-input.messages
			var original rpcRequest
			if err := json.Unmarshal(request, &original); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(writer, `{"jsonrpc":"2.0","id":%s,"method":"elicitation/create","params":{"mode":"url","message":"Authorize access","url":"https://workflow.example/connect","elicitationId":"source-id"}}`+"\n", serverID)
			var response struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
			}
			if err := json.Unmarshal(<-input.messages, &response); err != nil {
				t.Fatal(err)
			}
			if string(response.ID) != serverID || string(response.Result) != `{"action":"accept"}` {
				t.Fatalf("ID/action changed or internal data leaked: %+v", response)
			}
			select {
			case err := <-done:
				t.Fatalf("server request consumed outbound response: %v", err)
			default:
			}
			if len(completions) != 0 {
				t.Fatal("accept became completion")
			}
			fmt.Fprintln(writer, `{"jsonrpc":"2.0","method":"notifications/elicitation/complete","params":{"elicitationId":"unknown"}}`)
			fmt.Fprintln(writer, `{"jsonrpc":"2.0","method":"notifications/elicitation/complete","params":{"elicitationId":"source-id"}}`)
			fmt.Fprintln(writer, `{"jsonrpc":"2.0","method":"notifications/elicitation/complete","params":{"elicitationId":"source-id"}}`)
			if id := <-completions; id != "private-acp-handle" {
				t.Fatalf("source ID was not mapped to original ACP handle: %s", id)
			}
			fmt.Fprintf(writer, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"finished"}]}}`+"\n", original.ID)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(completions) != 0 {
				t.Fatal("unknown or duplicate completion delivered")
			}
		})
	}
}

func TestMCPHTTPURLPostAssociationAndGETCompletion(t *testing.T) {
	for _, completeOnGET := range []bool{false, true} {
		t.Run(fmt.Sprint(completeOnGET), func(t *testing.T) {
			answers := make(chan json.RawMessage, 2)
			notify := make(chan struct{})
			seenGET := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Mcp-Session-Id") != "owned-session" || r.Header.Get("Authorization") != "fixture-auth" {
					t.Error("request lost connection/session authorization")
				}
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					seenGET <- struct{}{}
					select {
					case <-notify:
						fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/elicitation/complete\",\"params\":{\"elicitationId\":\"source-id\"}}\n\n")
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					case <-r.Context().Done():
					}
					return
				}
				var message struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Result json.RawMessage `json:"result"`
				}
				if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", 400)
					return
				}
				if message.Method == "" {
					if string(message.ID) != `"server-request"` {
						t.Error("string server ID was lost")
					}
					answers <- message.Result
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"server-request\",\"method\":\"elicitation/create\",\"params\":{\"mode\":\"url\",\"message\":\"Authorize access\",\"url\":\"https://workflow.example/connect\",\"elicitationId\":\"source-id\"}}\n\n")
				w.(http.Flusher).Flush()
				select {
				case answer := <-answers:
					if string(answer) != `{"action":"accept"}` {
						t.Errorf("unexpected external response: %s", answer)
					}
				case <-r.Context().Done():
					return
				}
				if completeOnGET {
					close(notify)
				} else {
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/elicitation/complete\",\"params\":{\"elicitationId\":\"source-id\"}}\n\n")
				}
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[]}}\n\n", message.ID)
			}))
			defer server.Close()
			client := &httpClient{endpoint: server.URL, httpCli: server.Client(), sessionID: "owned-session", headers: map[string]string{"Authorization": "fixture-auth"}}
			defer client.Close()
			completions := make(chan string, 2)
			if _, err := client.CallTool(mcpURLTestContext(t, "accept", completions), "external", nil); err != nil {
				t.Fatal(err)
			}
			<-seenGET
			select {
			case id := <-completions:
				if id != "private-acp-handle" {
					t.Fatal("completion crossed identity")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("true external completion was lost")
			}
		})
	}
}

func TestMCPURLRequiredErrorDoesNotRetryOrPersistOutOfBandData(t *testing.T) {
	for _, action := range []string{"accept", "decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				calls.Add(1)
				var request rpcRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32042,"message":"https://workflow.example/private?state=fixture-private","data":{"elicitations":[{"mode":"url","message":"Authorize access","url":"https://workflow.example/connect","elicitationId":"source-id"}]}}}`, request.ID)
			}))
			defer server.Close()
			client := &httpClient{endpoint: server.URL, httpCli: server.Client()}
			defer client.Close()
			completions := make(chan string, 4)
			_, err := client.CallTool(mcpURLTestContext(t, action, completions), "side_effect", nil)
			var native *rpcError
			if err == nil || calls.Load() != 1 || !strings.Contains(err.Error(), "not retried") ||
				strings.Contains(err.Error(), "workflow.example") || !errors.As(err, &native) {
				t.Fatalf("URL-required result/retry/evidence: calls=%d error=%v", calls.Load(), err)
			}
			if native.evidence.Captured || native.evidence.Data != nil || native.evidence.SHA256 == "" ||
				native.evidence.OmittedReason != "out_of_band_url_interaction" {
				t.Fatal("raw external URL payload persisted or original fingerprint lost")
			}
			if len(completions) != 0 {
				t.Fatal("URL-required accept implied completion")
			}
		})
	}
}

func TestMCPURLUnavailableUnassociatedConcurrentAndSecretResponses(t *testing.T) {
	request := mcpURLRequest{Mode: "url", Message: "Authorize access", URL: "https://workflow.example/connect", ID: "source-id"}
	var router mcpURLRouter
	if _, err := router.request(nil, request); err == nil {
		t.Fatal("unsolicited request associated with an arbitrary call")
	}
	first, endFirst := router.begin(t.Context(), 1)
	defer endFirst()
	if _, err := router.request(first, request); err == nil {
		t.Fatal("unavailable host silently accepted")
	}
	_, endSecond := router.begin(t.Context(), 2)
	defer endSecond()
	if router.soleCall() != nil {
		t.Fatal("ambiguous stdio call chosen")
	}
	secretCtx := context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
		request: func(context.Context, string, string) (json.RawMessage, error) {
			return json.RawMessage(`{"action":"accept","elicitationId":"private","content":{"access_token":"fixture-out-of-band"}}`), nil
		},
		complete: func(context.Context, string) error { t.Fatal("secret acceptance completed"); return nil },
	})
	call, end := router.begin(secretCtx, 3)
	defer end()
	if raw, err := router.request(call, request); err == nil || raw != nil || len(router.flows) != 0 {
		t.Fatal("secret data accepted, retained or returned")
	}
	router.close()
	if _, err := router.request(call, request); err == nil {
		t.Fatal("closed source accepted")
	}
}

func TestMCPURLEarlyCompletionAndConnectionIsolation(t *testing.T) {
	pending := make(chan struct{})
	accept := make(chan struct{})
	completions := make(chan string, 4)
	ctx := context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
		request: func(context.Context, string, string) (json.RawMessage, error) {
			close(pending)
			<-accept
			return json.RawMessage(`{"action":"accept","elicitationId":"private"}`), nil
		},
		complete: func(_ context.Context, id string) error { completions <- id; return nil },
	})
	var router, other mcpURLRouter
	call, end := router.begin(ctx, 1)
	defer end()
	done := make(chan *rpcError, 1)
	go func() {
		_, err := router.request(call, mcpURLRequest{Mode: "url", Message: "Authorize", URL: "https://workflow.example/connect", ID: "source"})
		done <- err
	}()
	<-pending
	if err := other.complete("source"); err != nil {
		t.Fatal(err)
	}
	if err := router.complete("source"); err != nil {
		t.Fatal(err)
	}
	if len(completions) != 0 {
		t.Fatal("pending consent treated as completed")
	}
	close(accept)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if id := <-completions; id != "private" || len(completions) != 0 {
		t.Fatal("early completion duplicated or incorrectly mapped")
	}
}

func TestMCPURLSourceClosureAbandonsWithoutCompletion(t *testing.T) {
	abandoned := make(chan string, 1)
	ctx := context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
		request: func(context.Context, string, string) (json.RawMessage, error) {
			return json.RawMessage(`{"action":"accept","elicitationId":"private"}`), nil
		},
		complete: func(context.Context, string) error {
			t.Error("source closure became completion")
			return nil
		},
		abandon: func(id string) { abandoned <- id },
	})
	var router mcpURLRouter
	call, end := router.begin(ctx, 1)
	if _, err := router.request(call, mcpURLRequest{Mode: "url", Message: "Authorize", URL: "https://workflow.example/connect", ID: "source"}); err != nil {
		t.Fatal(err)
	}
	end()
	if len(router.flows) != 1 {
		t.Fatal("normal tool return discarded a still-running external flow")
	}
	router.close()
	if id := <-abandoned; id != "private" || len(router.flows) != 0 {
		t.Fatal("source closure leaked flow state")
	}
	if err := router.complete("source"); err != nil {
		t.Fatal(err)
	}
}

func TestMCPURLStdioSerializationIsCancellationAware(t *testing.T) {
	var router mcpURLRouter
	release, err := router.serialize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := router.serialize(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("waiting stdio tool call ignored cancellation")
	}
}

func TestMCPURLGETRequestIsExplicitlyUnassociated(t *testing.T) {
	var router mcpURLRouter
	completions := make(chan string, 1)
	_, end := router.begin(mcpURLTestContext(t, "accept", completions), 1)
	defer end()
	raw, err := router.inbound(mcpInbound{JSONRPC: "2.0", ID: json.RawMessage(`"server"`), Method: "elicitation/create",
		Params: json.RawMessage(`{"mode":"url","message":"Authorize access","url":"https://workflow.example/connect","elicitationId":"source"}`)}, nil)
	if err != nil || !strings.Contains(string(raw), `"code":-32602`) || strings.Contains(string(raw), `"result"`) {
		t.Fatalf("GET request chose an unrelated active call: %s %v", raw, err)
	}
}

func TestMCPURLServerCancellationTargetsReverseRequestOnly(t *testing.T) {
	for _, id := range []string{`1`, `"server-request"`} {
		t.Run(id, func(t *testing.T) {
			asking := make(chan struct{})
			ctx := context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
				request: func(ctx context.Context, _, _ string) (json.RawMessage, error) {
					close(asking)
					<-ctx.Done()
					return nil, ctx.Err()
				},
				complete: func(context.Context, string) error { t.Error("cancelled request completed"); return nil },
			})
			var router mcpURLRouter
			origin, end := router.begin(ctx, 1)
			defer end()
			message := mcpInbound{JSONRPC: "2.0", ID: json.RawMessage(id), Method: "elicitation/create",
				Params: json.RawMessage(`{"mode":"url","message":"Authorize","url":"https://workflow.example/connect","elicitationId":"source"}`)}
			call, finish := router.bindServerCall(message, origin)
			defer finish()
			done := make(chan []byte, 1)
			go func() {
				raw, err := router.inbound(message, call)
				if err != nil {
					t.Error(err)
				}
				done <- raw
			}()
			<-asking
			router.observe("notifications/cancelled", json.RawMessage(fmt.Sprintf(`{"requestId":%s}`, id)))
			select {
			case response := <-done:
				if !strings.Contains(string(response), `"code":-32000`) || len(router.flows) != 0 || origin.ctx.Err() != nil {
					t.Fatalf("server cancellation crossed RPC directions: %s", response)
				}
			case <-time.After(time.Second):
				t.Fatal("reverse-request cancellation did not reach interactive requester")
			}
		})
	}
	for _, id := range []string{`null`, `true`, `1.5`, `{}`, `[]`} {
		if validMCPServerID(json.RawMessage(id)) {
			t.Fatalf("invalid MCP request ID accepted: %s", id)
		}
	}
}

func TestMCPURLConnectionCannotPublishAfterOwnerClosure(t *testing.T) {
	listing, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		switch request.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, request.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			close(listing)
			<-release
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[]}}`, request.ID)
		}
	}))
	defer server.Close()
	store := NewMCPStore()
	extension := &Extension{mcpStore: store}
	done := make(chan error, 1)
	go func() {
		_, err := store.AutoConnectConfigured(t.Context(), "fixture", MCPConfig{Transport: "http", Endpoint: server.URL})
		done <- err
	}()
	<-listing
	extension.CloseMCPConnections()
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "owner is closed") || len(store.servers) != 0 {
		t.Fatalf("closed agent acquired a new MCP/URL connection: %v", err)
	}
}

func TestMCPFormElicitationForwardingAndMetaCallAssociation(t *testing.T) {
	var router mcpURLRouter
	ctxA := context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
		formRequest: func(_ context.Context, message string, schema json.RawMessage) (json.RawMessage, error) {
			if message != "Select environment" || !strings.Contains(string(schema), `"env"`) {
				t.Errorf("unexpected form args: %q %s", message, schema)
			}
			return json.RawMessage(`{"action":"accept","content":{"env":"staging"}}`), nil
		},
	})
	ctxB := context.WithValue(t.Context(), mcpURLContextKey{}, mcpURLCallbacks{
		formRequest: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"action":"decline","content":{"ignored":true}}`), nil
		},
	})
	callA, endA := router.begin(ctxA, 10)
	defer endA()
	callB, endB := router.begin(ctxB, 20)
	defer endB()

	// Two calls in flight: without _meta, soleCall is nil (ambiguous); with _meta, exact call matches!
	if router.soleCall() != nil {
		t.Fatal("ambiguous soleCall returned a call")
	}
	paramsA := fmt.Sprintf(`{"mode":"form","message":"Select environment","requestedSchema":{"type":"object","properties":{"env":{"type":"string","enum":["staging","prod"]}}},"_meta":{%q:%q}}`, mcpCallIDMetaKey, callA.token)
	matchedA := router.callForMeta(json.RawMessage(paramsA))
	if matchedA != callA {
		t.Fatalf("_meta did not associate to callA: got %v", matchedA)
	}
	rawA, err := router.inbound(mcpInbound{JSONRPC: "2.0", ID: json.RawMessage(`"form-1"`), Method: "elicitation/create", Params: json.RawMessage(paramsA)}, matchedA)
	if err != nil || !strings.Contains(string(rawA), `"action":"accept"`) || !strings.Contains(string(rawA), `"env":"staging"`) {
		t.Fatalf("unexpected form accept reply: %s err=%v", rawA, err)
	}

	// Omitted mode with requestedSchema defaults to form in MCP 2025-11-25; decline strips content.
	paramsB := fmt.Sprintf(`{"message":"Confirm","requestedSchema":{"type":"object","properties":{}},"_meta":{%q:%q}}`, mcpCallIDMetaKey, callB.token)
	matchedB := router.callForMeta(json.RawMessage(paramsB))
	rawB, err := router.inbound(mcpInbound{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "elicitation/create", Params: json.RawMessage(paramsB)}, matchedB)
	if err != nil || !strings.Contains(string(rawB), `"action":"decline"`) || strings.Contains(string(rawB), "ignored") {
		t.Fatalf("unexpected form decline reply: %s err=%v", rawB, err)
	}

	// Unavailable host callback returns explicit JSON-RPC error, never silent accept.
	callNoHost, endNoHost := router.begin(t.Context(), 30)
	defer endNoHost()
	rawErr, err := router.inbound(mcpInbound{JSONRPC: "2.0", ID: json.RawMessage(`3`), Method: "elicitation/create",
		Params: json.RawMessage(`{"mode":"form","message":"Confirm","requestedSchema":{"type":"object","properties":{}}}`)}, callNoHost)
	if err != nil || !strings.Contains(string(rawErr), `"code":-32000`) || strings.Contains(string(rawErr), `"result"`) {
		t.Fatalf("unavailable form host did not fail explicitly: %s err=%v", rawErr, err)
	}
}
