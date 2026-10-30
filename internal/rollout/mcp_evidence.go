package rollout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

const MaxEvidencePayloadBytes = 1 << 20

// Data uses JSON's base64 encoding for []byte, preserving whitespace and bytes
// that would otherwise change when embedded JSON is serialized again.
type EvidencePayload struct {
	Bytes         int    `json:"bytes"`
	SHA256        string `json:"sha256"`
	Captured      bool   `json:"captured"`
	Data          []byte `json:"data,omitempty"`
	OmittedReason string `json:"omitted_reason,omitempty"`
}

func CaptureEvidencePayload(data []byte) EvidencePayload {
	digest := sha256.Sum256(data)
	payload := EvidencePayload{Bytes: len(data), SHA256: hex.EncodeToString(digest[:])}
	if len(data) > MaxEvidencePayloadBytes {
		payload.OmittedReason = "exceeds_1_mib"
		return payload
	}
	payload.Captured = true
	payload.Data = append([]byte(nil), data...)
	return payload
}

type NativeToolEvidence struct {
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name"`
	Arguments EvidencePayload `json:"arguments"`
}

type MCPCallMetadata struct {
	Server            string           `json:"server"`
	Tool              string           `json:"tool"`
	Connection        string           `json:"connection"`
	CatalogRevision   uint64           `json:"catalog_revision"`
	Reviewed          bool             `json:"reviewed"`
	SchemaFingerprint string           `json:"schema_fingerprint,omitempty"`
	Arguments         EvidencePayload  `json:"arguments"`
	Contract          *EvidencePayload `json:"contract,omitempty"`
}

// Admission and finish are separate immutable events. Missing finish evidence
// means an unknown outcome, not proof that the remote operation did not run.
type MCPEvidence struct {
	ID                   string              `json:"id"`
	Phase                string              `json:"phase"`
	Turn                 int                 `json:"turn"`
	At                   time.Time           `json:"at"`
	ComponentRunID       string              `json:"component_run_id,omitempty"`
	ParentComponentRunID string              `json:"parent_component_run_id,omitempty"`
	Caller               *NativeToolEvidence `json:"caller,omitempty"`
	Dispatch             *NativeToolEvidence `json:"dispatch,omitempty"`
	Call                 *MCPCallMetadata    `json:"call,omitempty"`
	Response             *EvidencePayload    `json:"response,omitempty"`
	Error                *EvidencePayload    `json:"error,omitempty"`
	RPCError             *EvidencePayload    `json:"rpc_error,omitempty"`
	Outcome              string              `json:"outcome,omitempty"`
}

type toolEvidenceContext struct {
	recorder *Recorder
	caller   agentcore.ToolCall
	dispatch agentcore.ToolCall
}
type toolEvidenceKey struct{}

// Each configured core owns its recorder. A child with recording disabled must
// shadow an inherited parent capsule instead of writing into the parent trace.
func ToolEvidenceMiddleware(recorder *Recorder) agentcore.Middleware {
	return func(next agentcore.ExecuteFunc) agentcore.ExecuteFunc {
		return func(ctx context.Context, call agentcore.ToolCall) (string, error) {
			if recorder == nil {
				if !MCPEvidenceEnabled(ctx) {
					return next(ctx, call)
				}
				return next(context.WithValue(ctx, toolEvidenceKey{}, (*toolEvidenceContext)(nil)), call)
			}
			caller := call
			if parent, ok := ctx.Value(toolEvidenceKey{}).(*toolEvidenceContext); ok && parent != nil && parent.recorder == recorder {
				caller = parent.caller
			}
			capsule := &toolEvidenceContext{recorder: recorder, caller: caller, dispatch: call}
			return next(context.WithValue(ctx, toolEvidenceKey{}, capsule), call)
		}
	}
}

func MCPEvidenceEnabled(ctx context.Context) bool {
	capsule, ok := ctx.Value(toolEvidenceKey{}).(*toolEvidenceContext)
	return ok && capsule != nil
}

type MCPCallEvidence struct {
	recorder *Recorder
	id       string
	turn     int
}

func BeginMCPEvidence(ctx context.Context, metadata MCPCallMetadata) (*MCPCallEvidence, error) {
	capsule, ok := ctx.Value(toolEvidenceKey{}).(*toolEvidenceContext)
	if !ok || capsule == nil {
		return nil, nil
	}
	recorder := capsule.recorder
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.recordErr != nil {
		return nil, fmt.Errorf("MCP evidence admission failed; remote call was not dispatched: %w", recorder.recordErr)
	}
	call := &MCPCallEvidence{recorder: recorder, id: generateID(), turn: recorder.currentTurn}
	info, _ := agentcore.RunInfoFromContext(ctx)
	caller := NativeToolEvidence{ID: capsule.caller.ID, Name: capsule.caller.Name, Arguments: CaptureEvidencePayload([]byte(capsule.caller.Arguments))}
	dispatch := NativeToolEvidence{ID: capsule.dispatch.ID, Name: capsule.dispatch.Name, Arguments: CaptureEvidencePayload([]byte(capsule.dispatch.Arguments))}
	event := MCPEvidence{ID: call.id, Phase: "admitted", Turn: call.turn, At: time.Now(), ComponentRunID: info.RunID, ParentComponentRunID: info.ParentRunID,
		Caller: &caller, Dispatch: &dispatch, Call: &metadata}
	if err := recorder.recordMCPEvidenceLocked(event); err != nil {
		return nil, fmt.Errorf("MCP evidence admission failed; remote call was not dispatched: %w", err)
	}
	return call, nil
}

func (call *MCPCallEvidence) Finish(response []byte, callErr error, rpcError *EvidencePayload) error {
	if call == nil {
		return nil
	}
	event := MCPEvidence{ID: call.id, Phase: "finished", Turn: call.turn, At: time.Now(), Outcome: "response_returned", RPCError: rpcError}
	if response != nil {
		payload := CaptureEvidencePayload(response)
		event.Response = &payload
	}
	if callErr != nil {
		payload := CaptureEvidencePayload([]byte(callErr.Error()))
		event.Error = &payload
		event.Outcome = "call_error_remote_outcome_unknown"
	}
	call.recorder.mu.Lock()
	defer call.recorder.mu.Unlock()
	if err := call.recorder.recordMCPEvidenceLocked(event); err != nil {
		return fmt.Errorf("MCP evidence persistence failed after dispatch; remote operation may have completed; do not retry automatically: %w", err)
	}
	return nil
}

func (r *Recorder) recordMCPEvidenceLocked(event MCPEvidence) error {
	data, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("encode MCP evidence: %w", err)
	}
	var detached MCPEvidence
	if err := json.Unmarshal(data, &detached); err != nil {
		return err
	}
	if r.store != nil {
		return r.appendEventLocked(journalEvent{Kind: "mcp_evidence", MCPEvidence: &detached})
	}
	r.rollout.MCPEvidence = append(r.rollout.MCPEvidence, detached)
	return r.recordErr
}
