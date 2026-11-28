package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/security"
)

type mcpURLCallbacks struct {
	request     func(context.Context, string, string) (json.RawMessage, error)
	complete    func(context.Context, string) error
	abandon     func(string)
	formRequest func(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

type mcpURLContextKey struct{}

const mcpCallIDMetaKey = "io.covoyage/callId"

type mcpInbound struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (m mcpInbound) hasID() bool { return len(m.ID) != 0 }

type mcpURLRequest struct {
	Mode            string          `json:"mode"`
	Message         string          `json:"message"`
	URL             string          `json:"url"`
	ID              string          `json:"elicitationId"`
	RequestedSchema json.RawMessage `json:"requestedSchema"`
	Meta            map[string]any  `json:"_meta"`
}

type mcpURLCall struct {
	ctx       context.Context
	cancel    context.CancelFunc
	callbacks mcpURLCallbacks
	token     string
}

type mcpURLFlow struct {
	call      *mcpURLCall
	handle    string
	completed bool
}

type mcpURLRouter struct {
	mu                 sync.Mutex
	calls              map[int64]*mcpURLCall
	byToken            map[string]*mcpURLCall
	flows              map[string]*mcpURLFlow
	closed             bool
	gate               chan struct{}
	unsupportedVersion bool
	reverse            map[string]context.CancelFunc
}

func mcpURLCapabilities() map[string]any {
	// Transport support for both standard modes is available before ACP session
	// construction. An unavailable interactive host produces an explicit error,
	// never a silent default or form fallback for secrets.
	return map[string]any{"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}}}
}

func (r *mcpURLRouter) begin(ctx context.Context, id int64) (*mcpURLCall, func()) {
	callbacks, _ := ctx.Value(mcpURLContextKey{}).(mcpURLCallbacks)
	ctx, cancel := context.WithCancel(ctx)
	token := fmt.Sprintf("mcp-call-%d", id)
	call := &mcpURLCall{ctx: ctx, cancel: cancel, callbacks: callbacks, token: token}
	r.mu.Lock()
	if r.calls == nil {
		r.calls = make(map[int64]*mcpURLCall)
	}
	if r.byToken == nil {
		r.byToken = make(map[string]*mcpURLCall)
	}
	r.calls[id] = call
	r.byToken[token] = call
	r.mu.Unlock()
	return call, func() {
		cancel()
		r.mu.Lock()
		delete(r.calls, id)
		delete(r.byToken, token)
		r.mu.Unlock()
	}
}

func (r *mcpURLRouter) callForMeta(params json.RawMessage) *mcpURLCall {
	if len(params) == 0 {
		return nil
	}
	var envelope struct {
		Meta map[string]any `json:"_meta"`
	}
	if err := json.Unmarshal(params, &envelope); err != nil || envelope.Meta == nil {
		return nil
	}
	token, _ := envelope.Meta[mcpCallIDMetaKey].(string)
	if token == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	return r.byToken[token]
}

func (r *mcpURLRouter) soleCall() *mcpURLCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) != 1 || r.closed {
		return nil
	}
	for _, call := range r.calls {
		return call
	}
	return nil
}

func (r *mcpURLRouter) serialize(ctx context.Context) (func(), error) {
	r.mu.Lock()
	if r.gate == nil {
		r.gate = make(chan struct{}, 1)
	}
	gate := r.gate
	r.mu.Unlock()
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *mcpURLRouter) request(call *mcpURLCall, request mcpURLRequest) (json.RawMessage, *rpcError) {
	if call == nil || call.ctx.Err() != nil {
		return nil, &rpcError{Code: -32602, Message: "URL elicitation requires an active originating tool call"}
	}
	if request.Mode != "url" || request.Message == "" || request.URL == "" || request.ID == "" {
		return nil, &rpcError{Code: -32602, Message: "Only valid URL elicitation is supported"}
	}
	if call.callbacks.request == nil || call.callbacks.complete == nil {
		return nil, &rpcError{Code: -32000, Message: "URL elicitation is unavailable in this host"}
	}
	flow := &mcpURLFlow{call: call}
	r.mu.Lock()
	if r.closed || r.unsupportedVersion || r.flows[request.ID] != nil || len(r.flows) >= 64 {
		r.mu.Unlock()
		return nil, &rpcError{Code: -32602, Message: "URL elicitation ID is outstanding or the connection is unavailable"}
	}
	if r.flows == nil {
		r.flows = make(map[string]*mcpURLFlow)
	}
	r.flows[request.ID] = flow
	r.mu.Unlock()
	raw, err := call.callbacks.request(call.ctx, request.Message, request.URL)
	var result struct {
		Action  string          `json:"action"`
		Handle  string          `json:"elicitationId"`
		Content json.RawMessage `json:"content"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &result)
	}
	if err == nil && (result.Action != "accept" && result.Action != "decline" && result.Action != "cancel" ||
		result.Action == "accept" && (result.Handle == "" || len(result.Content) != 0 && !bytes.Equal(bytes.TrimSpace(result.Content), []byte("null")))) {
		err = fmt.Errorf("invalid URL host response")
	}
	if err == nil {
		err = call.ctx.Err()
	}
	r.mu.Lock()
	valid := !r.closed && r.flows[request.ID] == flow
	completed := flow.completed
	if err == nil && valid && result.Action == "accept" {
		flow.handle = result.Handle
	} else {
		delete(r.flows, request.ID)
	}
	r.mu.Unlock()
	if err != nil || !valid {
		if result.Handle != "" && call.callbacks.abandon != nil {
			call.callbacks.abandon(result.Handle)
		}
		return nil, &rpcError{Code: -32000, Message: "URL elicitation failed or was cancelled"}
	}
	if completed && result.Action == "accept" {
		if err := r.complete(request.ID); err != nil {
			return nil, &rpcError{Code: -32000, Message: "URL completion delivery failed"}
		}
	}
	response, marshalErr := json.Marshal(map[string]string{"action": result.Action})
	if marshalErr != nil {
		return nil, &rpcError{Code: -32603, Message: "Cannot encode URL elicitation response"}
	}
	return response, nil
}

func (r *mcpURLRouter) negotiatedVersion(version string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsupportedVersion = version != "" && version != "2025-11-25"
}

func (r *mcpURLRouter) complete(id string) error {
	r.mu.Lock()
	flow := r.flows[id]
	if flow == nil || r.closed {
		r.mu.Unlock()
		return nil // MCP requires unknown/already-completed IDs to be ignored.
	}
	if flow.handle == "" {
		flow.completed = true
		r.mu.Unlock()
		return nil
	}
	delete(r.flows, id)
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := flow.call.callbacks.complete(ctx, flow.handle)
	if err != nil && flow.call.callbacks.abandon != nil {
		flow.call.callbacks.abandon(flow.handle)
	}
	return err
}

func (r *mcpURLRouter) observe(method string, params json.RawMessage) {
	if method == "notifications/cancelled" {
		var cancellation struct {
			ID json.RawMessage `json:"requestId"`
		}
		if err := json.Unmarshal(params, &cancellation); err != nil {
			slog.Warn("Invalid MCP server-request cancellation")
			return
		}
		key, ok := mcpServerIDKey(cancellation.ID)
		if !ok {
			slog.Warn("Invalid MCP server-request cancellation ID")
			return
		}
		r.mu.Lock()
		cancel := r.reverse[key]
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	if method != "notifications/elicitation/complete" {
		return
	}
	var notification struct {
		ID string `json:"elicitationId"`
	}
	if err := json.Unmarshal(params, &notification); err != nil || notification.ID == "" {
		slog.Warn("Invalid MCP URL completion notification")
		return
	}
	if err := r.complete(notification.ID); err != nil {
		slog.Warn("MCP URL completion delivery failed", "error", security.ErrorSummary(err))
	}
}

func (r *mcpURLRouter) close() {
	r.mu.Lock()
	r.closed = true
	for _, call := range r.calls {
		call.cancel()
	}
	for _, cancel := range r.reverse {
		cancel()
	}
	var flows []*mcpURLFlow
	for _, flow := range r.flows {
		flows = append(flows, flow)
	}
	clear(r.flows)
	r.mu.Unlock()
	for _, flow := range flows {
		if flow.handle != "" && flow.call.callbacks.abandon != nil {
			flow.call.callbacks.abandon(flow.handle)
		}
	}
}

func (r *mcpURLRouter) bindServerCall(message mcpInbound, origin *mcpURLCall) (*mcpURLCall, func()) {
	key, valid := mcpServerIDKey(message.ID)
	if origin == nil || !valid {
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(origin.ctx)
	r.mu.Lock()
	if r.closed || r.reverse[key] != nil || len(r.reverse) >= 64 {
		r.mu.Unlock()
		cancel()
		return nil, func() {}
	}
	if r.reverse == nil {
		r.reverse = make(map[string]context.CancelFunc)
	}
	r.reverse[key] = cancel
	r.mu.Unlock()
	return &mcpURLCall{ctx: ctx, callbacks: origin.callbacks}, func() {
		cancel()
		r.mu.Lock()
		delete(r.reverse, key)
		r.mu.Unlock()
	}
}

func (r *mcpURLRouter) requestForm(call *mcpURLCall, request mcpURLRequest) (json.RawMessage, *rpcError) {
	if call == nil || call.ctx.Err() != nil {
		return nil, &rpcError{Code: -32602, Message: "Form elicitation requires an active originating tool call"}
	}
	if request.Message == "" || len(bytes.TrimSpace(request.RequestedSchema)) == 0 {
		return nil, &rpcError{Code: -32602, Message: "Form elicitation requires message and requestedSchema"}
	}
	r.mu.Lock()
	unavailable := r.closed || r.unsupportedVersion
	r.mu.Unlock()
	if unavailable {
		return nil, &rpcError{Code: -32602, Message: "Form elicitation is unsupported on this MCP connection"}
	}
	if call.callbacks.formRequest == nil {
		return nil, &rpcError{Code: -32000, Message: "Form elicitation is unavailable in this host"}
	}
	raw, err := call.callbacks.formRequest(call.ctx, request.Message, request.RequestedSchema)
	if err != nil {
		return nil, &rpcError{Code: -32000, Message: "Form elicitation failed or is unavailable"}
	}
	if call.ctx.Err() != nil {
		return nil, &rpcError{Code: -32000, Message: "Form elicitation was cancelled"}
	}
	var result struct {
		Action  string          `json:"action"`
		Content json.RawMessage `json:"content,omitempty"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, &rpcError{Code: -32000, Message: "Invalid form elicitation host response"}
	}
	switch result.Action {
	case "accept":
		resp := map[string]any{"action": "accept"}
		trimmed := bytes.TrimSpace(result.Content)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			resp["content"] = json.RawMessage(trimmed)
		}
		encoded, marshalErr := json.Marshal(resp)
		if marshalErr != nil {
			return nil, &rpcError{Code: -32603, Message: "Cannot encode form elicitation response"}
		}
		return encoded, nil
	case "decline", "cancel":
		encoded, marshalErr := json.Marshal(map[string]string{"action": result.Action})
		if marshalErr != nil {
			return nil, &rpcError{Code: -32603, Message: "Cannot encode form elicitation response"}
		}
		return encoded, nil
	default:
		return nil, &rpcError{Code: -32000, Message: "Invalid form elicitation action"}
	}
}

func (r *mcpURLRouter) inbound(message mcpInbound, call *mcpURLCall) ([]byte, error) {
	var result json.RawMessage
	protocolError := &rpcError{Code: -32601, Message: "Method not found"}
	if message.JSONRPC != "2.0" || !validMCPServerID(message.ID) {
		protocolError = &rpcError{Code: -32600, Message: "Invalid MCP server request"}
	} else if message.Method == "elicitation/create" {
		var request mcpURLRequest
		if err := json.Unmarshal(message.Params, &request); err != nil {
			protocolError = &rpcError{Code: -32602, Message: "Invalid elicitation parameters"}
		} else {
			mode := request.Mode
			if mode == "" && len(bytes.TrimSpace(request.RequestedSchema)) > 0 {
				mode = "form"
			}
			switch mode {
			case "url":
				result, protocolError = r.request(call, request)
			case "form":
				result, protocolError = r.requestForm(call, request)
			default:
				protocolError = &rpcError{Code: -32602, Message: "Unsupported elicitation mode"}
			}
		}
	}
	return json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result,omitempty"`
		Error   *rpcError       `json:"error,omitempty"`
	}{"2.0", message.ID, result, protocolError})
}

func validMCPServerID(raw json.RawMessage) bool {
	_, valid := mcpServerIDKey(raw)
	return valid
}

func mcpServerIDKey(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return "string:" + text, true
	}
	var number int64
	if json.Unmarshal(raw, &number) == nil {
		return "number:" + strconv.FormatInt(number, 10), true
	}
	return "", false
}

func (r *mcpURLRouter) required(ctx context.Context, callErr error) (resultErr error) {
	var native *rpcError
	if !errors.As(callErr, &native) || native.Code != -32042 {
		return callErr
	}
	defer func() { resultErr = fmt.Errorf("%w: %w", resultErr, native) }()
	var data struct {
		Elicitations []mcpURLRequest `json:"elicitations"`
	}
	if err := json.Unmarshal(native.Data, &data); err != nil || len(data.Elicitations) == 0 || len(data.Elicitations) > 64 {
		return fmt.Errorf("MCP returned invalid URL elicitation requirements; original tool was not retried")
	}
	callbacks, _ := ctx.Value(mcpURLContextKey{}).(mcpURLCallbacks)
	call := &mcpURLCall{ctx: ctx, callbacks: callbacks}
	for _, request := range data.Elicitations {
		raw, err := r.request(call, request)
		if err != nil {
			return fmt.Errorf("%s; original tool was not retried", err.Message)
		}
		var action struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(raw, &action); err != nil {
			return fmt.Errorf("invalid URL elicitation action; original tool was not retried")
		}
		if action.Action != "accept" {
			return fmt.Errorf("external URL interaction %s; original tool was not retried", action.Action)
		}
	}
	return fmt.Errorf("external URL interaction requested; consent is not completion; original tool was not retried")
}
