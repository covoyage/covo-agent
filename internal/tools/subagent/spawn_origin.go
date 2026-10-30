package subagent

import (
	"context"

	"github.com/covoyage/covonaut/agentcore"
)

// SpawnOrigin is host-owned routing metadata, never a tool argument.
type SpawnOrigin struct {
	Parent         *agentcore.Agent
	SessionID      string
	SessionVersion uint64
	PhaseVersion   uint64
	WakeScope      string
	MessageID      int64
}

type spawnOriginKey struct{}

func WithSpawnOrigin(ctx context.Context, origin SpawnOrigin) context.Context {
	return context.WithValue(ctx, spawnOriginKey{}, origin)
}

func SpawnOriginFromContext(ctx context.Context) (SpawnOrigin, bool) {
	origin, ok := ctx.Value(spawnOriginKey{}).(SpawnOrigin)
	return origin, ok
}
