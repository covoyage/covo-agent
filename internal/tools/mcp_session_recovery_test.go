package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMCPHTTPReply404ExpiresInFlightCallWithoutReplayAndRecoversNextCall(t *testing.T) {
	var sessionSeq atomic.Int32
	var toolCalls atomic.Int32
	var deletes sync.Map

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := r.Header.Get("Mcp-Session-Id")
		switch r.Method {
		case http.MethodDelete:
			deletes.Store(sid, true)
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		switch msg.Method {
		case "initialize":
			newSID := fmt.Sprintf("sid-%d", sessionSeq.Add(1))
			w.Header().Set("Mcp-Session-Id", newSID)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			callNum := toolCalls.Add(1)
			if callNum == 1 {
				// First call streams an elicitation request, then hangs until client aborts on reply 404.
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"srv-1\",\"method\":\"elicitation/create\",\"params\":{\"mode\":\"url\",\"message\":\"Authorize access\",\"url\":\"https://workflow.example/connect\",\"elicitationId\":\"src-1\"}}\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			if sid != "sid-2" {
				http.Error(w, "wrong session on recovered call", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"recovered"}]}}`, msg.ID)
		case "":
			// Elicitation reply POST hits an expired session (HTTP 404).
			http.Error(w, "session expired", http.StatusNotFound)
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := newHTTPClient(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	completions := make(chan string, 1)
	_, err = client.CallTool(mcpURLTestContext(t, "accept", completions), "mutating_op", nil)
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("expected HTTP 404 session expiry error, got %v", err)
	}
	if got := toolCalls.Load(); got != 1 {
		t.Fatalf("expired CallTool must NOT replay automatically, toolCalls=%d", got)
	}

	// Next CallTool reconnects (sid-2) and succeeds.
	res, err := client.CallTool(ctx, "mutating_op", nil)
	if err != nil || !strings.Contains(string(res), "recovered") {
		t.Fatalf("expected recovery on next CallTool: res=%s err=%v", res, err)
	}
	if got := toolCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 total tool calls, got %d", got)
	}

	// Closing healthy sid-2 sends DELETE once; already-expired sid-1 was not DELETEd.
	client.Close()
	if _, deleted1 := deletes.Load("sid-1"); deleted1 {
		t.Fatal("should not send DELETE for session that already returned HTTP 404")
	}
	if _, deleted2 := deletes.Load("sid-2"); !deleted2 {
		t.Fatal("expected DELETE for active session sid-2 on Close()")
	}
}

func TestMCPHTTPAbandonedHandshakeDeletesSessionAndFreesCapacity(t *testing.T) {
	var mu sync.Mutex
	activeSessions := map[string]bool{}
	var initCount atomic.Int32
	var deletedAbandoned atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sid := r.Header.Get("Mcp-Session-Id")
		switch r.Method {
		case http.MethodDelete:
			mu.Lock()
			delete(activeSessions, sid)
			mu.Unlock()
			if sid == "sid-abandoned" {
				deletedAbandoned.Store(true)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			mu.Lock()
			if len(activeSessions) >= 1 {
				mu.Unlock()
				http.Error(w, "session capacity full", http.StatusServiceUnavailable)
				return
			}
			n := initCount.Add(1)
			newSID := fmt.Sprintf("sid-%d", n)
			if n == 2 {
				newSID = "sid-abandoned"
			}
			activeSessions[newSID] = true
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", newSID)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, req.ID)
		case "notifications/initialized":
			if sid == "sid-abandoned" {
				http.Error(w, "transient init notification failure", http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			mu.Lock()
			alive := activeSessions[sid]
			mu.Unlock()
			if !alive {
				http.Error(w, "expired", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"ok"}]}}`, req.ID)
		}
	}))
	defer server.Close()

	ctx := t.Context()
	client, err := newHTTPClient(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// Simulate server expiring sid-1.
	mu.Lock()
	delete(activeSessions, "sid-1")
	mu.Unlock()

	if _, err := client.CallTool(ctx, "ping", nil); err == nil {
		t.Fatal("expected HTTP 404 on expired sid-1")
	}

	// Next attempt allocates sid-abandoned on initialize, fails notifications/initialized,
	// and MUST send DELETE to free the capacity=1 slot.
	if _, err := client.CallTool(ctx, "ping", nil); err == nil {
		t.Fatal("expected failed recovery handshake error")
	}
	if !deletedAbandoned.Load() {
		t.Fatal("abandoned recovery session was not cleaned up via DELETE")
	}

	// Third attempt succeeds because capacity slot was freed.
	res, err := client.CallTool(ctx, "ping", nil)
	if err != nil || !strings.Contains(string(res), "ok") {
		t.Fatalf("expected retry after abandoned cleanup to succeed: res=%s err=%v", res, err)
	}
}
