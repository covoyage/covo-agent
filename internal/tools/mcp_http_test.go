package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMCPHTTPRejectsCrossOriginRedirect(t *testing.T) {
	for _, method := range []string{"initialize", "tools/call"} {
		t.Run(method, func(t *testing.T) {
			var leaked atomic.Int32
			destination := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				leaked.Add(1)
				writer.Header().Set("Content-Type", "application/json")
				_, _ = writer.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
			}))
			defer destination.Close()
			source := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				http.Redirect(writer, request, destination.URL, http.StatusFound)
			}))
			defer source.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := &httpClient{
				endpoint: source.URL,
				httpCli:  newMCPHTTPClient(),
				headers:  map[string]string{"X-Private-Token": "do-not-leak"},
			}
			_, err := client.call(ctx, method, map[string]any{})
			if err == nil || !strings.Contains(err.Error(), "different origin") {
				t.Fatalf("cross-origin redirect was not rejected: %v", err)
			}
			if leaked.Load() != 0 {
				t.Fatalf("redirect destination received %d requests", leaked.Load())
			}
		})
	}
}

func TestMCPHTTPAllowsSameOriginRedirect(t *testing.T) {
	var destinationRequests atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/mcp" {
			destinationRequests.Add(1)
			if request.Header.Get("X-Private-Token") != "same-origin-token" {
				t.Error("custom header lost on same-origin redirect")
			}
			writer.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(writer, `{"jsonrpc":"2.0","id":1,"result":{}}`)
			return
		}
		http.Redirect(writer, request, "/mcp", http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &httpClient{endpoint: source.URL, httpCli: newMCPHTTPClient(), headers: map[string]string{"X-Private-Token": "same-origin-token"}}
	if _, err := client.call(ctx, "initialize", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if destinationRequests.Load() != 1 {
		t.Fatalf("same-origin destination received %d requests", destinationRequests.Load())
	}
}
