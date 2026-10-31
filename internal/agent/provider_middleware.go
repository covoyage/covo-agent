package agent

import (
	"context"
	"log/slog"

	"github.com/covoyage/covo-agent/internal/safego"
	"github.com/covoyage/covonaut/agentcore"
)

// ProviderMiddleware wraps an agentcore.Provider to add cross-cutting behavior.
type ProviderMiddleware func(agentcore.Provider) agentcore.Provider

// ApplyProviderMiddleware chains middlewares onto a provider.
// The last middleware wraps the outermost layer.
func ApplyProviderMiddleware(p agentcore.Provider, mws []ProviderMiddleware) agentcore.Provider {
	for _, mw := range mws {
		p = mw(p)
	}
	return p
}

// ---------- CostTrackingMiddleware ----------

type costTrackingMiddleware struct {
	tracker *CostTracker
	metrics costMetricsSink
	inner   agentcore.Provider
	logger  *slog.Logger
}

func (m *costTrackingMiddleware) recordUsage(ctx context.Context, model string, usage *agentcore.TokenUsage) {
	if usage == nil || (usage.PromptTokens == 0 && usage.CompletionTokens == 0) {
		return
	}
	result := m.tracker.RecordUsage(&CanonicalUsage{
		InputTokens:      int(usage.PromptTokens),
		OutputTokens:     int(usage.CompletionTokens),
		CacheReadTokens:  0,
		CacheWriteTokens: 0,
		RequestCount:     1,
	})
	if m.metrics != nil && result != nil {
		m.metrics.RecordCost(ctx, model, result.AmountUSD, string(result.Status), result.Label)
	}
	// Record raw prompt_tokens for context window percentage display.
	m.tracker.RecordPromptTokens(usage.PromptTokens)
}

func (m *costTrackingMiddleware) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	resp, err := m.inner.Complete(ctx, req)
	if err == nil && resp != nil {
		u := resp.Usage
		m.recordUsage(ctx, req.Model, &u)
	}
	return resp, err
}

func (m *costTrackingMiddleware) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	started := false
	defer func() {
		if !started {
			cancel()
		}
	}()
	stream, err := m.inner.Stream(streamCtx, req)
	if err != nil {
		cancel()
		return stream, err
	}

	out := make(chan agentcore.StreamDelta)
	model := req.Model
	safego.SafeGo(func() {
		defer close(out)
		defer cancel()
		var usage *agentcore.TokenUsage
		settled := false
		settle := func() {
			if !settled {
				settled = true
				m.recordUsage(context.WithoutCancel(ctx), model, usage)
			}
		}
		defer settle()
		for {
			if streamCtx.Err() != nil {
				return
			}
			var delta agentcore.StreamDelta
			var ok bool
			select {
			case <-streamCtx.Done():
				return
			case delta, ok = <-stream:
			}
			if !ok {
				return
			}
			if delta.Usage != nil {
				if usage == nil {
					usage = &agentcore.TokenUsage{}
				}
				usage.Merge(*delta.Usage)
			}
			if delta.Err != nil {
				cancel()
				settle()
				select {
				case out <- delta:
				case <-ctx.Done():
				}
				return
			}
			select {
			case out <- delta:
			case <-streamCtx.Done():
				return
			}
		}
	}, m.logger)
	started = true
	return out, nil
}

func NewCostTrackingMiddleware(tracker *CostTracker, metrics costMetricsSink, logger *slog.Logger) ProviderMiddleware {
	return func(inner agentcore.Provider) agentcore.Provider {
		return &costTrackingMiddleware{tracker: tracker, metrics: metrics, inner: inner, logger: logger}
	}
}

// ---------- RateLimitTrackingMiddleware ----------

type rateLimitTrackingMiddleware struct {
	state *RateLimitState
	inner agentcore.Provider
}

func (m *rateLimitTrackingMiddleware) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return m.inner.Complete(ctx, req)
}

func (m *rateLimitTrackingMiddleware) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return m.inner.Stream(ctx, req)
}

func NewRateLimitTrackingMiddleware(state *RateLimitState) ProviderMiddleware {
	return func(inner agentcore.Provider) agentcore.Provider {
		return &rateLimitTrackingMiddleware{state: state, inner: inner}
	}
}

// ---------- PromptCachingMiddleware (adapter) ----------

func NewPromptCachingMiddleware(enabled bool, cacheTTL string) ProviderMiddleware {
	return func(inner agentcore.Provider) agentcore.Provider {
		return &PromptCachingMiddleware{
			Enabled:  enabled,
			CacheTTL: cacheTTL,
			Provider: inner,
		}
	}
}
