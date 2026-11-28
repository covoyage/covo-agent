package rollout

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/safego"
	"github.com/covoyage/covonaut/agentcore"
)

// Recorder is a provider wrapper that captures every LLM request/response
// pair into a Rollout, enabling deterministic replay and debugging.
// It implements agentcore.Provider and wraps an inner provider.
//
// A logical agent Turn may contain multiple LLM Interactions: the main model
// call plus auxiliary calls (context compression, title generation, review,
// guardrails). The recorder distinguishes them via the model-run info in the
// call context and groups them under the active Turn so tool results attach
// to the main interaction precisely.
type Recorder struct {
	inner    agentcore.Provider
	rollout  *Rollout
	mu       sync.Mutex
	logger   *slog.Logger
	provider string
	model    string

	// All turn boundaries and journal publications are serialized by mu.
	currentTurn     int
	activeTurn      *Turn // current logical turn being built
	store           *Store
	sequence        int
	pending         []*pendingEvent
	pendingSpace    chan struct{}
	recordErr       error
	historyRevision int
	historySession  string
	historyHashes   [][sha256.Size]byte
	budget          *BundleBudget
	partialPayloads bool
	budgetStopped   bool
}

// RecorderConfig holds configuration for creating a new Recorder.
type RecorderConfig struct {
	Provider        string
	Model           string
	SessionID       string
	CWD             string
	Logger          *slog.Logger
	ParentID        string
	Store           *Store
	Budget          *BundleBudget
	MaxPayloadBytes int64
	MaxBundleBytes  int64
}

// NewRecorder creates a new Recorder that wraps the given provider.
func NewRecorder(cfg RecorderConfig) *Recorder {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	budget := cfg.Budget
	if budget == nil {
		budget = NewBundleBudget(cfg.MaxPayloadBytes, cfg.MaxBundleBytes)
	}
	return &Recorder{
		rollout: &Rollout{
			ID:        generateID(),
			SessionID: cfg.SessionID,
			ParentID:  cfg.ParentID,
			Provider:  cfg.Provider,
			Model:     cfg.Model,
			CWD:       cfg.CWD,
			StartedAt: time.Now(),
			Metadata:  make(map[string]string),
		},
		logger:       cfg.Logger,
		provider:     cfg.Provider,
		model:        cfg.Model,
		store:        cfg.Store,
		budget:       budget,
		pendingSpace: make(chan struct{}),
	}
}

// Budget returns the storage budget governing this recorder (and any children).
func (r *Recorder) Budget() *BundleBudget {
	return r.budget
}

// SetInner sets the inner provider to wrap. Must be called before any
// Complete/Stream calls.
func (r *Recorder) SetInner(p agentcore.Provider) {
	r.inner = p
}

// ID returns the rollout's unique identifier. Safe to call concurrently.
func (r *Recorder) ID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rollout.ID
}

// Rollout materializes a complete snapshot on demand. Recording itself does not
// retain journaled history; callers loading a full snapshot pay its memory cost.
func (r *Recorder) Rollout() (*Rollout, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recordErr != nil {
		return nil, r.recordErr
	}
	if r.store != nil && r.sequence > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), journalWriteTimeout)
		defer cancel()
		return r.store.Get(ctx, r.rollout.ID)
	}
	return deepCopyRollout(r.rollout)
}

func deepCopyRollout(src *Rollout) (*Rollout, error) {
	data, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("encode rollout snapshot: %w", err)
	}
	var copy Rollout
	if err := json.Unmarshal(data, &copy); err != nil {
		return nil, err
	}
	return &copy, nil
}

// MarkComplete finalizes the rollout's end time.
func (r *Recorder) MarkComplete() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rollout.EndedAt = time.Now()
	if r.partialPayloads || (r.budget != nil && r.budget.HasPartialPayloads()) {
		if r.rollout.Metadata == nil {
			r.rollout.Metadata = make(map[string]string)
		}
		r.rollout.Metadata["partial_payloads"] = "true"
		r.rollout.Metadata["completion_status"] = "closed_with_partial_payloads"
	}
	if r.store != nil {
		return r.appendEventLocked(journalEvent{Kind: "complete"})
	}
	if r.recordErr != nil {
		return r.recordErr
	}
	return nil
}

// RecordSubagentEvent records a subagent lifecycle event (spawn, send_message,
// result, close, timeout) on this rollout, anchored to the current turn. This
// links the parent trace to a spawned child's session/rollout.
func (r *Recorder) RecordSubagentEvent(kind, childID, childSession, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	edge := InteractionEdge{
		Kind:         kind,
		ChildID:      childID,
		ChildSession: childSession,
		ParentTurn:   r.currentTurn,
		Message:      message,
		Timestamp:    time.Now(),
	}
	if r.store != nil {
		return r.appendEventLocked(journalEvent{Kind: "edge", Edge: &edge})
	}
	ev := journalEvent{Kind: "edge", Edge: &edge}
	if !r.prepareBudgetedEventLocked(&ev) || ev.Edge == nil {
		return nil
	}
	r.rollout.Edges = append(r.rollout.Edges, *ev.Edge)
	return nil
}

// BeginTurn signals the start of a new logical turn and returns its number.
func (r *Recorder) BeginTurn() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recordErr != nil {
		return r.currentTurn
	}
	r.currentTurn++
	turn := &Turn{
		Number:    r.currentTurn,
		StartedAt: time.Now(),
	}
	r.rollout.EndedAt = time.Time{}
	r.activeTurn = turn
	if r.store != nil {
		r.appendEventLocked(journalEvent{Kind: "begin", Turn: turn.Number, StartedAt: turn.StartedAt})
	} else {
		r.rollout.Turns = append(r.rollout.Turns, *turn)
		r.activeTurn = &r.rollout.Turns[len(r.rollout.Turns)-1]
	}
	return r.currentTurn
}

// CompleteTurn records the end time of the current logical turn.
func (r *Recorder) CompleteTurn() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeTurn != nil {
		r.activeTurn.EndedAt = time.Now()
		event := journalEvent{Kind: "end", Turn: r.activeTurn.Number, StartedAt: r.activeTurn.StartedAt, EndedAt: r.activeTurn.EndedAt}
		r.activeTurn = nil
		if r.store != nil {
			return r.appendEventLocked(event)
		}
	}
	return nil
}

// RecordToolResult fills in the result for a tool call by matching tool call ID
// across the active turn's interactions and its aggregated tool calls.
func (r *Recorder) RecordToolResult(toolCallID, result string, err error, duration time.Duration) error {
	return r.RecordToolResultsBatch([]agentcore.ToolResult{{ToolCallID: toolCallID, Result: result, Err: err, Duration: duration}})
}

// RecordToolResultsBatch fills in results for multiple tool calls at once.
func (r *Recorder) RecordToolResultsBatch(results []agentcore.ToolResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeTurn == nil {
		return nil
	}
	if r.store != nil {
		snapshots := make([]ToolCallSnapshot, len(results))
		for i, result := range results {
			snapshots[i] = ToolCallSnapshot{ID: result.ToolCallID, Result: result.Result, Duration: result.Duration.Milliseconds()}
			if result.Err != nil {
				snapshots[i].Error = result.Err.Error()
			}
		}
		return r.appendEventLocked(journalEvent{Kind: "results", Turn: r.activeTurn.Number, StartedAt: r.activeTurn.StartedAt, Results: snapshots})
	}
	if r.recordErr != nil {
		return r.recordErr
	}
	snapshots := make([]ToolCallSnapshot, len(results))
	for i, result := range results {
		snapshots[i] = ToolCallSnapshot{ID: result.ToolCallID, Result: result.Result, Duration: result.Duration.Milliseconds()}
		if result.Err != nil {
			snapshots[i].Error = result.Err.Error()
		}
	}
	ev := journalEvent{Kind: "results", Turn: r.activeTurn.Number, StartedAt: r.activeTurn.StartedAt, Results: snapshots}
	if !r.prepareBudgetedEventLocked(&ev) {
		return nil
	}
	for _, snap := range ev.Results {
		var resultErr error
		if snap.Error != "" {
			resultErr = errors.New(snap.Error)
		}
		dur := time.Duration(snap.Duration) * time.Millisecond
		setToolResult(&r.activeTurn.ToolCalls, snap.ID, snap.Result, resultErr, dur)
		for i := range r.activeTurn.Interactions {
			setToolResult(&r.activeTurn.Interactions[i].ToolCalls, snap.ID, snap.Result, resultErr, dur)
		}
	}
	return nil
}

func setToolResult(calls *[]ToolCallSnapshot, id, result string, err error, duration time.Duration) {
	for i := range *calls {
		if (*calls)[i].ID == id {
			(*calls)[i].Result = result
			(*calls)[i].Duration = duration.Milliseconds()
			if err != nil {
				(*calls)[i].Error = err.Error()
			}
			return
		}
	}
}

// SetError records an error on the current turn.
func (r *Recorder) SetError(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		return nil
	}
	if r.store != nil {
		return r.appendEventLocked(journalEvent{Kind: "error", Turn: r.currentTurn, Error: err.Error()})
	}
	if r.recordErr != nil {
		return r.recordErr
	}
	if r.activeTurn != nil {
		r.activeTurn.Error = err.Error()
	}
	if len(r.rollout.Turns) > 0 {
		r.rollout.Turns[len(r.rollout.Turns)-1].Error = err.Error()
	}
	return nil
}

func (r *Recorder) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return r.recordComplete(ctx, r.inner, req)
}

// RecordComplete records a single LLM call against an arbitrary provider
// rather than the recorder's inner (main) provider. This is used to capture
// auxiliary calls that route to a dedicated auxiliary provider which would
// otherwise bypass the recorder entirely. The interaction's kind and turn are
// derived from the call context, so callers should annotate it with
// WithInteractionKind.
func (r *Recorder) RecordComplete(ctx context.Context, provider agentcore.Provider, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return r.recordComplete(ctx, provider, req)
}

func (r *Recorder) recordComplete(ctx context.Context, provider agentcore.Provider, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	started := time.Now()
	turn, err := r.captureTurn(started)
	if err != nil {
		return nil, err
	}
	request, err := freezeRequest(req)
	if err != nil {
		return nil, err
	}
	resp, err := provider.Complete(ctx, req)
	recordErr := r.recordInteraction(ctx, request, resp, err, started, turn)
	if recordErr != nil {
		return resp, errors.Join(err, recordErr)
	}
	return resp, err
}

func (r *Recorder) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	started := time.Now()
	turn, err := r.captureTurn(started)
	if err != nil {
		return nil, err
	}
	request, err := freezeRequest(req)
	if err != nil {
		return nil, err
	}
	stream, err := r.inner.Stream(ctx, req)
	if err != nil {
		recordErr := r.recordInteraction(ctx, request, nil, err, started, turn)
		if recordErr != nil {
			return stream, errors.Join(err, recordErr)
		}
		return stream, err
	}

	out := make(chan agentcore.StreamDelta)
	safego.SafeGo(func() {
		defer close(out)
		acc := &streamAccumulator{}
		var terminal *agentcore.StreamDelta
		var streamErr error
		for delta := range stream {
			acc.add(delta)
			if delta.Err != nil {
				streamErr = delta.Err
			}
			if delta.Done || delta.Err != nil {
				copy := delta
				terminal = &copy
				continue
			}
			select {
			case out <- delta:
			case <-ctx.Done():
				streamErr = ctx.Err()
			}
		}
		if streamErr == nil {
			streamErr = ctx.Err()
		}
		recordErr := r.recordInteraction(ctx, request, acc.buildResponse(), streamErr, started, turn)
		if recordErr != nil {
			terminal = &agentcore.StreamDelta{Done: true, Err: errors.Join(streamErr, recordErr)}
		}
		if terminal != nil {
			select {
			case out <- *terminal:
			case <-ctx.Done():
			}
		}
	}, r.logger)
	return out, nil
}

// streamAccumulator collects streaming deltas into a complete response.
type streamAccumulator struct {
	content   strings.Builder
	toolCalls map[int64]*agentcore.ToolCall
	usage     agentcore.TokenUsage
	finish    string
}

func (a *streamAccumulator) add(d agentcore.StreamDelta) {
	if d.Content != "" {
		a.content.WriteString(d.Content)
	}
	if d.Usage != nil {
		a.usage.Merge(*d.Usage)
	}
	if d.FinishReason != "" {
		a.finish = d.FinishReason
	}
	for _, tc := range d.ToolCalls {
		if a.toolCalls == nil {
			a.toolCalls = make(map[int64]*agentcore.ToolCall)
		}
		call := a.toolCalls[tc.Index]
		if call == nil {
			call = &agentcore.ToolCall{}
			a.toolCalls[tc.Index] = call
		}
		if tc.ID != "" {
			call.ID = tc.ID
		}
		if tc.Name != "" {
			call.Name = tc.Name
		}
		call.Arguments += tc.Arguments
	}
}

func (a *streamAccumulator) buildResponse() *agentcore.ProviderResponse {
	indices := make([]int64, 0, len(a.toolCalls))
	for index := range a.toolCalls {
		indices = append(indices, index)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	calls := make([]agentcore.ToolCall, 0, len(indices))
	for _, index := range indices {
		calls = append(calls, *a.toolCalls[index])
	}
	return &agentcore.ProviderResponse{
		Content:      a.content.String(),
		ToolCalls:    calls,
		Usage:        a.usage,
		FinishReason: a.finish,
	}
}

// classifyKind determines whether a call is the main agent model call or an
// auxiliary call. It prefers an explicit interaction-kind annotation set by
// the calling subsystem (e.g. AuxiliaryClient naming a task like
// "compression"/"title"/"review"); otherwise it inspects the model-run info in
// the context — when a "model" component RunInfo is present, the call is the
// main path (or a nested main call), otherwise "aux".
func classifyKind(ctx context.Context) string {
	if kind, ok := InteractionKindFromContext(ctx); ok {
		return kind
	}
	info, ok := agentcore.RunInfoFromContext(ctx)
	if ok && info.Component == "model" {
		return "main"
	}
	return "aux"
}

func (r *Recorder) captureTurn(started time.Time) (Turn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recordErr != nil {
		return Turn{}, r.recordErr
	}
	if r.activeTurn == nil {
		r.currentTurn++
		turn := Turn{Number: r.currentTurn, StartedAt: started}
		r.activeTurn = &turn
		if r.store != nil {
			if err := r.appendEventLocked(journalEvent{Kind: "begin", Turn: turn.Number, StartedAt: turn.StartedAt}); err != nil {
				return Turn{}, err
			}
		} else {
			r.rollout.Turns = append(r.rollout.Turns, turn)
			r.activeTurn = &r.rollout.Turns[len(r.rollout.Turns)-1]
		}
	}
	return Turn{Number: r.activeTurn.Number, StartedAt: r.activeTurn.StartedAt}, nil
}

func (r *Recorder) recordInteraction(ctx context.Context, req RequestSnapshot, resp *agentcore.ProviderResponse, callErr error, started time.Time, turn Turn) error {
	inter := buildInteraction(req, resp, callErr, started)
	inter.Kind = classifyKind(ctx)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.store != nil {
		return r.appendEventLocked(journalEvent{Kind: "interaction", Turn: turn.Number, StartedAt: turn.StartedAt, Interaction: &inter})
	}
	ev := journalEvent{Kind: "interaction", Turn: turn.Number, StartedAt: turn.StartedAt, Interaction: &inter}
	if !r.prepareBudgetedEventLocked(&ev) || ev.Interaction == nil {
		return nil
	}
	inter = *ev.Interaction
	target := &r.rollout.Turns[turn.Number-1]
	target.Interactions = append(target.Interactions, inter)

	// Aggregate the tool calls from the main interaction onto the turn so
	// replay/diff operate on the primary tool path.
	if inter.Kind == "main" {
		target.ToolCalls = append(append([]ToolCallSnapshot{}, inter.ToolCalls...), target.ToolCalls...)
	}
	return nil
}

func buildInteraction(req RequestSnapshot, resp *agentcore.ProviderResponse, callErr error, started time.Time) Interaction {
	inter := Interaction{
		StartedAt: started,
		Request:   req,
	}
	if resp != nil {
		inter.Response = snapshotResponse(resp)
		inter.ToolCalls = make([]ToolCallSnapshot, len(resp.ToolCalls))
		for i, tc := range resp.ToolCalls {
			inter.ToolCalls[i] = ToolCallSnapshot{
				ID:        tc.ID,
				Name:      tc.Name,
				Arguments: tc.Arguments,
			}
		}
	}
	if callErr != nil {
		inter.Error = callErr.Error()
	}
	inter.EndedAt = time.Now()
	return inter
}

func snapshotRequest(req *agentcore.ProviderRequest) RequestSnapshot {
	snap := RequestSnapshot{
		Model:            req.Model,
		Temperature:      req.Temperature,
		MaxTokens:        req.MaxTokens,
		FrequencyPenalty: req.FrequencyPenalty,
		PresencePenalty:  req.PresencePenalty,
		FastMode:         req.FastMode,
	}

	// Snapshot messages.
	snap.Messages = make([]MessageSnapshot, len(req.Messages))
	for i, m := range req.Messages {
		ms := MessageSnapshot{
			ID: m.ID, Type: m.Type, Metadata: m.Metadata, Blocks: m.Blocks, InvocationID: m.InvocationID, CacheControl: m.CacheControl,
			Role:       string(m.Role),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if len(m.ToolCalls) > 0 {
			ms.ToolCalls = make([]ToolCallSnapshot, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				ms.ToolCalls[j] = ToolCallSnapshot{
					ID:        tc.ID,
					Name:      tc.Name,
					Arguments: tc.Arguments,
				}
			}
		}
		snap.Messages[i] = ms
	}

	// Snapshot tools.
	if len(req.Tools) > 0 {
		snap.Tools = make([]ToolDefSnapshot, len(req.Tools))
		for i, t := range req.Tools {
			snap.Tools[i] = ToolDefSnapshot{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			}
		}
	}

	// Snapshot thinking config.
	if req.Thinking != nil {
		snap.Thinking = &ThinkingSnapshot{
			IncludeThoughts: req.Thinking.IncludeThoughts,
			Display:         string(req.Thinking.Display),
			Effort:          string(req.Thinking.Effort),
			Budget:          req.Thinking.Budget,
		}
	}

	// Snapshot response format.
	if req.ResponseFormat != nil {
		rfs := &ResponseFmtSnapshot{
			Type: string(req.ResponseFormat.Type),
		}
		if req.ResponseFormat.JSONSchema != nil {
			rfs.JSONSchema = map[string]any{
				"name":   req.ResponseFormat.JSONSchema.Name,
				"schema": req.ResponseFormat.JSONSchema.Schema,
			}
		}
		snap.ResponseFormat = rfs
	}

	return snap
}

func freezeRequest(req *agentcore.ProviderRequest) (RequestSnapshot, error) {
	if req == nil {
		return RequestSnapshot{}, fmt.Errorf("cannot record a nil provider request")
	}
	data, err := json.Marshal(snapshotRequest(req))
	if err != nil {
		return RequestSnapshot{}, fmt.Errorf("encode provider request: %w", err)
	}
	var copy RequestSnapshot
	if err := json.Unmarshal(data, &copy); err != nil {
		return RequestSnapshot{}, err
	}
	return copy, nil
}

func snapshotResponse(resp *agentcore.ProviderResponse) ResponseSnapshot {
	return ResponseSnapshot{
		Content:          resp.Content,
		FinishReason:     resp.FinishReason,
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
		TotalTokens:      resp.Usage.TotalTokens,
		SuppressPersist:  resp.SuppressPersist,
	}
}

func generateID() string {
	return time.Now().Format("20060102-150405") + "-" + randomHex(8)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp-based if crypto/rand fails (shouldn't happen).
		return time.Now().Format("01020405") + "00000000"
	}
	return hex.EncodeToString(b)
}
