package rollout

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/covoyage/covonaut/agentcore"
)

const (
	DefaultMaxPayloadBytes int64 = 64 << 20  // 64 MiB per individual payload field
	DefaultMaxBundleBytes  int64 = 256 << 20 // 256 MiB shared across root and child rollouts
	lifecycleReserveBytes  int64 = 64 << 10  // 64 KiB reserved for skeleton/completion events
)

// PayloadOmission records original byte size and digest when a field is omitted
// to stay within rollout storage limits.
type PayloadOmission struct {
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
}

func formatOmittedMarker(data []byte, reason string) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("[rollout payload omitted: reason=%s bytes=%d sha256=%s]",
		reason, len(data), hex.EncodeToString(sum[:]))
}

// BundleBudget tracks storage bytes across a root rollout and all spawned
// descendant rollouts.
type BundleBudget struct {
	maxPayloadBytes int64
	maxBundleBytes  int64
	usedBytes       atomic.Int64
	partial         atomic.Bool
}

// NewBundleBudget creates a shared storage budget. Zero values select defaults.
func NewBundleBudget(maxPayloadBytes, maxBundleBytes int64) *BundleBudget {
	if maxPayloadBytes <= 0 {
		maxPayloadBytes = DefaultMaxPayloadBytes
	}
	if maxBundleBytes <= 0 {
		maxBundleBytes = DefaultMaxBundleBytes
	}
	return &BundleBudget{
		maxPayloadBytes: maxPayloadBytes,
		maxBundleBytes:  maxBundleBytes,
	}
}

// ParseBundleBudgetFromEnv reads optional COVO_ROLLOUT_MAX_PAYLOAD_BYTES and
// COVO_ROLLOUT_MAX_BYTES overrides, failing explicitly on invalid values.
func ParseBundleBudgetFromEnv() (*BundleBudget, error) {
	parseLimit := func(envKey string, def int64) (int64, error) {
		raw := strings.TrimSpace(os.Getenv(envKey))
		if raw == "" {
			return def, nil
		}
		val, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || val <= 0 {
			return 0, fmt.Errorf("invalid %s=%q: must be a positive integer byte count", envKey, raw)
		}
		return val, nil
	}
	maxPayload, err := parseLimit("COVO_ROLLOUT_MAX_PAYLOAD_BYTES", DefaultMaxPayloadBytes)
	if err != nil {
		return nil, err
	}
	maxBundle, err := parseLimit("COVO_ROLLOUT_MAX_BYTES", DefaultMaxBundleBytes)
	if err != nil {
		return nil, err
	}
	return NewBundleBudget(maxPayload, maxBundle), nil
}

func (b *BundleBudget) UsedBytes() int64         { return b.usedBytes.Load() }
func (b *BundleBudget) MaxPayloadBytes() int64   { return b.maxPayloadBytes }
func (b *BundleBudget) MaxBundleBytes() int64    { return b.maxBundleBytes }
func (b *BundleBudget) HasPartialPayloads() bool { return b.partial.Load() }

func (b *BundleBudget) payloadCeiling() int64 {
	if b == nil {
		return DefaultMaxPayloadBytes
	}
	return b.maxPayloadBytes
}

func (b *BundleBudget) reserve(n int64, allowReserve bool) bool {
	if b == nil || n <= 0 {
		return true
	}
	limit := b.maxBundleBytes
	if !allowReserve {
		headroom := min(lifecycleReserveBytes, limit/8)
		if limit > headroom {
			limit -= headroom
		}
	}
	for {
		cur := b.usedBytes.Load()
		if cur+n > limit {
			b.partial.Store(true)
			return false
		}
		if b.usedBytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (b *BundleBudget) boundString(s string) (string, bool) {
	limit := b.payloadCeiling()
	if int64(len(s)) <= limit {
		return s, false
	}
	if b != nil {
		b.partial.Store(true)
	}
	return formatOmittedMarker([]byte(s), "exceeds_max_payload_bytes"), true
}

func (b *BundleBudget) boundBlocks(blocks []agentcore.ContentBlock) ([]agentcore.ContentBlock, bool) {
	if len(blocks) == 0 {
		return blocks, false
	}
	limit := b.payloadCeiling()
	changed := false
	out := make([]agentcore.ContentBlock, len(blocks))
	copy(out, blocks)
	for i := range out {
		raw, err := json.Marshal(out[i])
		if err == nil && int64(len(raw)) > limit {
			out[i] = agentcore.ContentBlock{
				Kind: agentcore.BlockKindText,
				Text: formatOmittedMarker(raw, "exceeds_max_payload_bytes"),
			}
			changed = true
		}
	}
	if changed && b != nil {
		b.partial.Store(true)
	}
	return out, changed
}

func (b *BundleBudget) applyPerPayloadBounds(ev *journalEvent) bool {
	partial := false
	switch ev.Kind {
	case "interaction":
		if ev.Interaction == nil {
			return false
		}
		inter := *ev.Interaction
		req := inter.Request
		msgs := make([]MessageSnapshot, len(req.Messages))
		copy(msgs, req.Messages)
		for i := range msgs {
			if s, ok := b.boundString(msgs[i].Content); ok {
				msgs[i].Content = s
				partial = true
			}
			if blks, ok := b.boundBlocks(msgs[i].Blocks); ok {
				msgs[i].Blocks = blks
				partial = true
			}
			if len(msgs[i].ToolCalls) > 0 {
				tcs := make([]ToolCallSnapshot, len(msgs[i].ToolCalls))
				copy(tcs, msgs[i].ToolCalls)
				for j := range tcs {
					if s, ok := b.boundString(tcs[j].Arguments); ok {
						tcs[j].Arguments = s
						partial = true
					}
				}
				msgs[i].ToolCalls = tcs
			}
		}
		req.Messages = msgs
		inter.Request = req
		if s, ok := b.boundString(inter.Response.Content); ok {
			inter.Response.Content = s
			partial = true
		}
		if len(inter.ToolCalls) > 0 {
			tcs := make([]ToolCallSnapshot, len(inter.ToolCalls))
			copy(tcs, inter.ToolCalls)
			for i := range tcs {
				if s, ok := b.boundString(tcs[i].Arguments); ok {
					tcs[i].Arguments = s
					partial = true
				}
			}
			inter.ToolCalls = tcs
		}
		ev.Interaction = &inter
	case "results":
		if len(ev.Results) > 0 {
			res := make([]ToolCallSnapshot, len(ev.Results))
			copy(res, ev.Results)
			for i := range res {
				if s, ok := b.boundString(res[i].Result); ok {
					res[i].Result = s
					partial = true
				}
			}
			ev.Results = res
		}
	case "edge":
		if ev.Edge != nil {
			edge := *ev.Edge
			if s, ok := b.boundString(edge.Message); ok {
				edge.Message = s
				partial = true
			}
			ev.Edge = &edge
		}
	case "history":
		if ev.History != nil && len(ev.History.Messages) > 0 {
			raw, err := json.Marshal(ev.History.Messages)
			if err == nil && int64(len(raw)) > b.payloadCeiling() {
				sum := sha256.Sum256(raw)
				hist := *ev.History
				hist.Messages = nil
				hist.Omitted = true
				hist.OmittedBytes = len(raw)
				hist.OmittedSHA256 = hex.EncodeToString(sum[:])
				hist.OmittedReason = "exceeds_max_payload_bytes"
				ev.History = &hist
				if b != nil {
					b.partial.Store(true)
				}
				partial = true
			}
		}
	}
	return partial
}

func stripEventPayloadsForExhaustedBudget(ev *journalEvent) {
	switch ev.Kind {
	case "interaction":
		if ev.Interaction == nil {
			return
		}
		inter := *ev.Interaction
		req := inter.Request
		req.Tools = nil
		msgs := make([]MessageSnapshot, len(req.Messages))
		for i, m := range req.Messages {
			msgs[i] = MessageSnapshot{
				ID:         m.ID,
				Role:       m.Role,
				Name:       m.Name,
				ToolCallID: m.ToolCallID,
				Type:       m.Type,
				Content:    formatOmittedMarker([]byte(m.Content), "bundle_budget_exhausted"),
			}
		}
		req.Messages = msgs
		inter.Request = req
		if inter.Response.Content != "" {
			inter.Response.Content = formatOmittedMarker([]byte(inter.Response.Content), "bundle_budget_exhausted")
		}
		tcs := make([]ToolCallSnapshot, len(inter.ToolCalls))
		for i, tc := range inter.ToolCalls {
			tcs[i] = ToolCallSnapshot{
				ID:        tc.ID,
				Name:      tc.Name,
				Arguments: formatOmittedMarker([]byte(tc.Arguments), "bundle_budget_exhausted"),
			}
		}
		inter.ToolCalls = tcs
		ev.Interaction = &inter
	case "results":
		res := make([]ToolCallSnapshot, len(ev.Results))
		for i, r := range ev.Results {
			res[i] = ToolCallSnapshot{
				ID:       r.ID,
				Name:     r.Name,
				Duration: r.Duration,
				Error:    r.Error,
				Result:   formatOmittedMarker([]byte(r.Result), "bundle_budget_exhausted"),
			}
		}
		ev.Results = res
	case "history":
		if ev.History != nil && !ev.History.Omitted {
			raw, _ := json.Marshal(ev.History.Messages)
			sum := sha256.Sum256(raw)
			hist := *ev.History
			hist.Messages = nil
			hist.Omitted = true
			hist.OmittedBytes = len(raw)
			hist.OmittedSHA256 = hex.EncodeToString(sum[:])
			hist.OmittedReason = "bundle_budget_exhausted"
			ev.History = &hist
		}
	case "mcp_evidence":
		if ev.MCPEvidence != nil {
			cp := *ev.MCPEvidence
			stripPayload := func(p *EvidencePayload) *EvidencePayload {
				if p == nil || !p.Captured {
					return p
				}
				return &EvidencePayload{
					Bytes:         p.Bytes,
					SHA256:        p.SHA256,
					Captured:      false,
					OmittedReason: "bundle_budget_exhausted",
				}
			}
			cp.Response = stripPayload(cp.Response)
			cp.Error = stripPayload(cp.Error)
			cp.RPCError = stripPayload(cp.RPCError)
			ev.MCPEvidence = &cp
		}
	case "edge":
		if ev.Edge != nil && len(ev.Edge.Message) > 256 {
			edge := *ev.Edge
			edge.Message = formatOmittedMarker([]byte(edge.Message), "bundle_budget_exhausted")
			ev.Edge = &edge
		}
	}
}
