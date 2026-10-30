package approval

import (
	"context"
	"encoding/json"
)

type HumanCheckpointChoice string

const (
	HumanAccept  HumanCheckpointChoice = "accept"
	HumanDecline HumanCheckpointChoice = "decline"
	HumanCancel  HumanCheckpointChoice = "cancel"
)

type HumanCheckpointRequest struct {
	ID              string
	ToolName        string
	Command         string
	Arguments       json.RawMessage
	ArgumentsSHA256 string
	Rule            string
	SessionID       string
}

type HumanCheckpointResponse struct {
	RequestID string
	Choice    HumanCheckpointChoice
}

// This capability is separate from bool permission checkers, smart reviewers,
// remote ordinary approvals, and saved grants. Hosts must bind it to a human UI.
type HumanCheckpointRequester func(context.Context, HumanCheckpointRequest) (HumanCheckpointResponse, error)
