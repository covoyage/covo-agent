package acp

import "fmt"

type missingACPHistory struct{ sessionID string }

func (e *missingACPHistory) Error() string {
	return fmt.Sprintf("ACP session history %s not found", e.sessionID)
}

func (*missingACPHistory) ACPSessionNotFound() bool { return true }
