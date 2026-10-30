package lifecycle

import (
	"log/slog"
	"time"
)

type ModelRequestPhase string

const (
	PreModelRequest  ModelRequestPhase = "pre_model_request"
	PostModelRequest ModelRequestPhase = "post_model_request"
)

// ModelRequestEvent contains no mutable request, response, context or usage pointers.
type ModelRequestEvent struct {
	Phase                ModelRequestPhase
	InvocationID         string
	CallID               string
	RunID                string
	ComponentRunID       string
	ParentComponentRunID string
	SessionID            string
	AgentID              string
	SubagentID           string
	Turn                 int
	Attempt              int
	Provider             string
	Model                string
	Kind                 string
	Streaming            bool
	At                   time.Time
	Duration             time.Duration
	Status               string
	Error                string
	HasUsage             bool
	PromptTokens         int64
	CompletionTokens     int64
	TotalTokens          int64
}

// TimingEvent is exclusive wall time, not aggregate work or a causal critical path.
type TimingEvent struct {
	Scope     string
	RunID     string
	SessionID string
	AgentID   string
	Turn      int
	Status    string
	Total     time.Duration
	Model     time.Duration
	Auxiliary time.Duration
	Approval  time.Duration
	Tools     time.Duration
	Overhead  time.Duration
}

// Observer callbacks are synchronous diagnostics. They cannot veto operations.
// Callbacks may run concurrently and should not block or retain unbounded history.
type Observer struct {
	Name         string
	ModelRequest func(ModelRequestEvent)
	Timing       func(TimingEvent)
}

func (r *Registry) RegisterObserver(observer Observer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observers = append(r.observers, observer)
}

func (r *Registry) UnregisterObserver(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	remaining := r.observers[:0]
	for _, observer := range r.observers {
		if observer.Name != name {
			remaining = append(remaining, observer)
		}
	}
	clear(r.observers[len(remaining):])
	r.observers = remaining
}

func (r *Registry) observerSnapshot() []Observer {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Observer(nil), r.observers...)
}

func invokeObserver(name string, callback func()) {
	defer func() {
		if recover() != nil {
			slog.Warn("lifecycle observer panicked", "observer", name)
		}
	}()
	callback()
}

func (r *Registry) ObserveModelRequest(event ModelRequestEvent) {
	for _, observer := range r.observerSnapshot() {
		if observer.ModelRequest != nil {
			invokeObserver(observer.Name, func() { observer.ModelRequest(event) })
		}
	}
}

func (r *Registry) ObserveTiming(event TimingEvent) {
	for _, observer := range r.observerSnapshot() {
		if observer.Timing != nil {
			invokeObserver(observer.Name, func() { observer.Timing(event) })
		}
	}
}
