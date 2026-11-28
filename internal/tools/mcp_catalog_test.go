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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covo-agent/internal/evolution"
	"github.com/covoyage/covonaut/agentcore"
)

type catalogMCPClient struct {
	revision atomic.Uint64
	listings atomic.Int64
	list     func(context.Context, int64) ([]mcpToolDef, error)
	call     func(context.Context, string, map[string]any) (json.RawMessage, error)
}

func (c *catalogMCPClient) ToolListRevision() uint64 { return c.revision.Load() }
func (c *catalogMCPClient) Close()                   {}
func (c *catalogMCPClient) ListTools(ctx context.Context) ([]mcpToolDef, error) {
	return c.list(ctx, c.listings.Add(1))
}
func (c *catalogMCPClient) CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	return c.call(ctx, name, args)
}

func catalogTool(name string) mcpToolDef {
	return mcpToolDef{Name: name, InputSchema: map[string]any{"type": "object"}}
}

func TestMCPCatalogStartupRetriesInvalidatedList(t *testing.T) {
	client := &catalogMCPClient{}
	client.list = func(_ context.Context, attempt int64) ([]mcpToolDef, error) {
		if attempt == 1 {
			client.revision.Add(1)
			return []mcpToolDef{catalogTool("obsolete")}, nil
		}
		return []mcpToolDef{catalogTool("current")}, nil
	}
	server := &mcpServer{client: client}
	if err := server.refreshCatalog(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if client.listings.Load() != 2 || server.tools[0].Name != "current" || server.listedRevision != 1 || server.catalogRevision != 1 {
		t.Fatalf("unstable initial catalog published: %+v, calls=%d", server.tools, client.listings.Load())
	}
}

func TestMCPCatalogCoalescesAndWaitersCanCancel(t *testing.T) {
	client := &catalogMCPClient{}
	client.revision.Store(1)
	started, release := make(chan struct{}), make(chan struct{})
	client.list = func(ctx context.Context, _ int64) ([]mcpToolDef, error) {
		close(started)
		select {
		case <-release:
			return []mcpToolDef{catalogTool("current")}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	server := &mcpServer{client: client}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	errs := make(chan error, 12)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() { defer workers.Done(); errs <- server.refreshCatalog(ctx, false) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("listing did not start")
	}
	for range 11 {
		workers.Add(1)
		go func() { defer workers.Done(); errs <- server.refreshCatalog(ctx, false) }()
	}
	cancelled, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if err := server.refreshCatalog(cancelled, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting reader did not cancel: %v", err)
	}
	close(release)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if client.listings.Load() != 1 || server.catalogRevision != 1 {
		t.Fatalf("refresh was not coalesced: calls=%d revision=%d", client.listings.Load(), server.catalogRevision)
	}
}

func TestMCPCatalogFailurePreservesSnapshotAndCooldown(t *testing.T) {
	for _, failure := range []string{"error", "cancelled", "churn"} {
		t.Run(failure, func(t *testing.T) {
			client := &catalogMCPClient{}
			client.revision.Store(1)
			client.list = func(ctx context.Context, _ int64) ([]mcpToolDef, error) {
				switch failure {
				case "cancelled":
					<-ctx.Done()
					return nil, ctx.Err()
				case "churn":
					client.revision.Add(1)
					return []mcpToolDef{catalogTool("mixed")}, nil
				default:
					return nil, fmt.Errorf("listing failed")
				}
			}
			server := &mcpServer{client: client, tools: []mcpToolDef{catalogTool("last-good")}, catalogRevision: 4}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if err := server.refreshCatalog(ctx, false); err == nil {
				t.Fatal("failed refresh reported success")
			}
			calls := client.listings.Load()
			if err := server.refreshCatalog(context.Background(), false); err == nil || !strings.Contains(err.Error(), "cooling down") {
				t.Fatalf("missing explicit cooldown error: %v", err)
			}
			if client.listings.Load() != calls || server.tools[0].Name != "last-good" || server.catalogRevision != 4 {
				t.Fatal("failed refresh replaced the snapshot or ignored cooldown")
			}
			client.list = func(context.Context, int64) ([]mcpToolDef, error) {
				return []mcpToolDef{catalogTool("recovered")}, nil
			}
			if err := server.refreshCatalog(context.Background(), true); err != nil {
				t.Fatalf("explicit recovery failed: %v", err)
			}
			if server.tools[0].Name != "recovered" || server.catalogRevision != 5 || server.refreshErr != nil {
				t.Fatal("recovery did not publish a new revision")
			}
		})
	}
}

func TestMCPStdioPaginationNotificationRestartsWholeListing(t *testing.T) {
	reader, writer := io.Pipe()
	requests := &captureMCPWriter{messages: make(chan []byte, 8)}
	client := &stdioClient{stdin: requests, pending: make(map[int64]chan<- rpcResponse), scanner: bufio.NewScanner(reader)}
	readDone := make(chan struct{})
	go func() { defer close(readDone); client.readLoop() }()
	t.Cleanup(func() { writer.Close(); reader.Close(); client.Close(); <-readDone })
	serverDone := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		defer close(serverDone)
		for page := 0; page < 4; page++ {
			select {
			case <-ctx.Done():
				return
			case data := <-requests.messages:
				var request rpcRequest
				if err := json.Unmarshal(data, &request); err != nil {
					t.Error(err)
					return
				}
				if page%2 == 1 {
					params := request.Params.(map[string]any)
					if params["cursor"] != "page-two" {
						t.Errorf("pagination lost cursor: %+v", params)
					}
				}
				name := fmt.Sprintf("tool_%d", page)
				result := map[string]any{"tools": []mcpToolDef{catalogTool(name)}}
				if page%2 == 0 {
					result["nextCursor"] = "page-two"
				}
				if page == 1 {
					if _, err := fmt.Fprintln(writer, `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`); err != nil {
						t.Error(err)
						return
					}
				}
				response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := fmt.Fprintln(writer, string(response)); err != nil {
					return
				}
			}
		}
	}()
	server := &mcpServer{client: client}
	if err := server.refreshCatalog(ctx, true); err != nil {
		t.Fatal(err)
	}
	<-serverDone
	if len(server.tools) != 2 || server.tools[0].Name != "tool_2" || server.tools[1].Name != "tool_3" || server.listedRevision != 1 {
		t.Fatalf("mixed pagination snapshot published: %+v", server.tools)
	}
}

func TestMCPListingRejectsRepeatedCursors(t *testing.T) {
	calls := 0
	_, err := listMCPTools(context.Background(), func(context.Context, string, any) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"tools":[],"nextCursor":"same"}`), nil
	})
	if err == nil || calls != 2 {
		t.Fatalf("cursor loop was not rejected: calls=%d err=%v", calls, err)
	}
}

func TestMCPAdmittedCallDoesNotBlockCatalogPublication(t *testing.T) {
	client := &catalogMCPClient{}
	started, release := make(chan struct{}), make(chan struct{})
	client.call = func(context.Context, string, map[string]any) (json.RawMessage, error) {
		close(started)
		<-release
		return json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`), nil
	}
	client.list = func(context.Context, int64) ([]mcpToolDef, error) {
		return []mcpToolDef{catalogTool("new")}, nil
	}
	server := &mcpServer{config: mcpServerConfig{Name: "test"}, connected: true, client: client, tools: []mcpToolDef{catalogTool("old")}, catalogRevision: 1}
	store := NewMCPStore()
	store.servers["test"] = server
	catalog, err := store.discoveryCatalog()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(catalog[0].Parameters)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := toolSchemaFingerprint(catalog[0].Name, encoded, catalog[0].Source)
	if err != nil {
		t.Fatal(err)
	}
	guard := mcpDiscoveryGuard{source: *catalog[0].Source, fingerprint: fingerprint}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	callDone := make(chan error, 1)
	go func() {
		_, err := buildMCPTool(store).Func(context.WithValue(ctx, mcpDiscoveryGuardKey{}, guard), json.RawMessage(`{"action":"call","server":"test","tool":"old","arguments":{}}`))
		callDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		close(release)
		t.Fatal("call was not admitted")
	}
	client.revision.Add(1)
	refreshed := make(chan error, 1)
	go func() { refreshed <- server.refreshCatalog(ctx, false) }()
	select {
	case err := <-refreshed:
		if err != nil {
			close(release)
			t.Fatal(err)
		}
	case <-ctx.Done():
		close(release)
		<-refreshed
		t.Fatal("active call blocked catalog publication")
	}
	if err := server.validateGuard("test", "old", map[string]any{}, guard); err == nil || !strings.Contains(err.Error(), "schema_changed") {
		close(release)
		t.Fatalf("old catalog admission still valid: %v", err)
	}
	close(release)
	if err := <-callDone; err != nil {
		t.Fatalf("already-admitted call failed: %v", err)
	}
	if server.tools[0].Name != "new" || server.catalogRevision != 2 {
		t.Fatal("refresh did not publish new tools")
	}
}

func TestMCPHTTPNotificationRefreshesDiscoveryAndReviewInSameTurn(t *testing.T) {
	var updated atomic.Bool
	var remoteCalls atomic.Int64
	var listings atomic.Int64
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			listings.Add(1)
			tools := []mcpToolDef{catalogTool("enable"), catalogTool("lookup")}
			if updated.Load() {
				tools = append(tools, catalogTool("new_tool"))
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			params := request.Params.(map[string]any)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}}
			if params["name"] == "enable" {
				updated.Store(true)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
				response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
				if err != nil {
					t.Error(err)
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", response)
				return
			}
			remoteCalls.Add(1)
		default:
			t.Errorf("unexpected MCP method %q", request.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	defer httpServer.Close()
	home := t.TempDir()
	extension := NewExtension(ExtensionConfig{HomeDir: home, SessionsDir: home, WorkDir: home})
	t.Cleanup(func() { _ = extension.Dispose() })
	workshop := evolution.NewWorkshopStore(home)
	if err := workshop.Init(); err != nil {
		t.Fatal(err)
	}
	extension.SetWorkshopStore(workshop)
	core := agentcore.New(agentcore.Config{})
	t.Cleanup(core.Close)
	if err := extension.Init(context.Background(), core); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connect, err := json.Marshal(map[string]any{"action": "connect", "name": "test", "transport": "http", "endpoint": httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.InvokeTool(ctx, "mcp", connect); err != nil {
		t.Fatal(err)
	}
	search := func(name string) map[string]any {
		t.Helper()
		raw, err := core.InvokeTool(ctx, "tool_search", json.RawMessage(`{"query":"select:mcp__test__`+name+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			t.Fatal(err)
		}
		retainDiscoveryResult(t, core, "tool_search", result)
		extension.toolReview.replace(core.State().Messages())
		return result
	}
	old := search("lookup")
	if _, err := core.InvokeTool(ctx, "mcp", json.RawMessage(`{"action":"call","server":"test","tool":"enable","arguments":{}}`)); err != nil {
		t.Fatal(err)
	}
	raw, err := core.InvokeTool(ctx, "tool_call", json.RawMessage(`{"name":"mcp__test__lookup","arguments":{}}`))
	if err != nil || !strings.Contains(raw, "schema_changed") || remoteCalls.Load() != 0 {
		t.Fatalf("stale review admitted a call: %s err=%v calls=%d", raw, err, remoteCalls.Load())
	}
	current := search("new_tool")
	matches := current["matches"].([]any)
	if len(matches) != 1 || matches[0].(map[string]any)["name"] != "mcp__test__new_tool" {
		t.Fatalf("same-turn new tool not found: %+v", current)
	}
	oldRevision := old["matches"].([]any)[0].(map[string]any)["source"].(map[string]any)["revision"]
	newRevision := matches[0].(map[string]any)["source"].(map[string]any)["revision"]
	if oldRevision == newRevision {
		t.Fatal("directory revision did not change")
	}
	raw, err = core.InvokeTool(ctx, "tool_call", json.RawMessage(`{"name":"mcp__test__new_tool","arguments":{}}`))
	if err != nil || !strings.Contains(raw, `"status":"ok"`) || remoteCalls.Load() != 1 {
		t.Fatalf("new tool not callable after review: %s err=%v calls=%d", raw, err, remoteCalls.Load())
	}
	client := extension.mcpStore.servers["test"].client.(*httpClient)
	client.toolListRevision.Add(1)
	before := listings.Load()
	extension.SetToolDiscoveryPolicy(func(_ context.Context, names []string) []string {
		var allowed []string
		for _, name := range names {
			if name != "mcp" && !strings.HasPrefix(name, "mcp__") {
				allowed = append(allowed, name)
			}
		}
		return allowed
	})
	raw, err = core.InvokeTool(ctx, "tool_search", json.RawMessage(`{"query":"select:mcp__test__new_tool"}`))
	if err != nil || listings.Load() != before {
		t.Fatalf("disabled MCP policy triggered network discovery: listings=%d before=%d err=%v", listings.Load(), before, err)
	}
	var hidden struct {
		Matches []json.RawMessage `json:"matches"`
	}
	if err := json.Unmarshal([]byte(raw), &hidden); err != nil || len(hidden.Matches) != 0 {
		t.Fatalf("disabled MCP exposed a tool: %s err=%v", raw, err)
	}
}

func TestMCPSSEMultilineAndParseFailures(t *testing.T) {
	var delivered int
	err := readMCPSSE(strings.NewReader(": heartbeat\n\ndata: {\"jsonrpc\":\"2.0\",\ndata: \"method\":\"notifications/tools/list_changed\"}\n\n"), func(data []byte) (bool, error) {
		var message rpcResponse
		if err := json.Unmarshal(data, &message); err != nil {
			return false, err
		}
		delivered++
		return false, nil
	})
	if err != nil || delivered != 1 {
		t.Fatalf("multiline SSE: delivered=%d err=%v", delivered, err)
	}
	cause := errors.New("bad event")
	if err := readMCPSSE(strings.NewReader("data: invalid\n\n"), func([]byte) (bool, error) { return false, cause }); !errors.Is(err, cause) {
		t.Fatalf("SSE swallowed receiver error: %v", err)
	}
}

func TestMCPHTTPServerStreamRefreshesPaginatedCatalog(t *testing.T) {
	var version atomic.Int64
	notify := make(chan struct{}, 1)
	streamClosed := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet {
			defer close(streamClosed)
			if r.Header.Get("Mcp-Session-Id") != "catalog-session" || r.Header.Get("Mcp-Protocol-Version") != "2025-11-25" {
				t.Error("GET stream lost session identity or protocol version")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-notify:
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
					w.(http.Flusher).Flush()
				}
			}
		}
		var request rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "catalog-session")
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{"listChanged": true}}}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			page := 1
			if params, ok := request.Params.(map[string]any); ok && params["cursor"] == "next" {
				page = 2
			}
			result = map[string]any{"tools": []mcpToolDef{catalogTool(fmt.Sprintf("v%d_page%d", version.Load(), page))}}
			if page == 1 {
				result.(map[string]any)["nextCursor"] = "next"
			}
		default:
			t.Errorf("unexpected method: %s", request.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			t.Error(err)
		}
	}))
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := newHTTPClient(ctx, httpServer.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := &mcpServer{client: client, connected: true}
	if err := server.refreshCatalog(ctx, true); err != nil {
		t.Fatal(err)
	}
	version.Store(1)
	notify <- struct{}{}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for client.ToolListRevision() == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("GET notification was not observed")
		case <-ticker.C:
		}
	}
	if err := server.refreshCatalog(ctx, false); err != nil {
		t.Fatal(err)
	}
	if len(server.tools) != 2 || server.tools[0].Name != "v1_page1" || server.tools[1].Name != "v1_page2" || server.catalogRevision != 2 {
		t.Fatalf("GET notification did not refresh all pages: %+v", server.tools)
	}
	client.Close()
	select {
	case <-streamClosed:
	case <-ctx.Done():
		t.Fatal("closing client did not release GET stream")
	}
}

func TestMCPHTTPOptionalStreamAndExplicitFailures(t *testing.T) {
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.WriteHeader(status)
					return
				}
				var request rpcRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if request.ID == 0 {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{
					"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{"listChanged": true}},
				}}); err != nil {
					t.Error(err)
				}
			}))
			defer httpServer.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			client, err := newHTTPClient(ctx, httpServer.URL, nil)
			if status == http.StatusMethodNotAllowed {
				if err != nil {
					t.Fatal(err)
				}
				client.Close()
			} else if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
				if client != nil {
					client.Close()
				}
				t.Fatalf("stream failure was not surfaced: %v", err)
			}
		})
	}
}
