package agent

import (
	"context"
	"fmt"

	"github.com/covoyage/covonaut/agentcore"
)

type compactionCommitterInstaller interface {
	SetCompactionCommitter(func(context.Context) (func(context.Context, agentcore.StateSnapshot) error, error))
}

func compactionPublicationSupported() bool {
	_, supported := any(new(agentcore.Agent)).(compactionCommitterInstaller)
	return supported
}

func (ca *CovoAgent) installCompactionCommitter() error {
	core := ca.core
	setter, ok := any(core).(compactionCommitterInstaller)
	if !ok {
		return fmt.Errorf("ordinary compaction requires coordinated covonaut SDK publication support")
	}
	setter.SetCompactionCommitter(func(ctx context.Context) (func(context.Context, agentcore.StateSnapshot) error, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id, version := ca.sessionMgr.CurrentIdentity()
		if id == "" {
			return nil, fmt.Errorf("ordinary compaction requires an owned session")
		}
		return func(ctx context.Context, snapshot agentcore.StateSnapshot) error {
			if ca.core != core {
				return fmt.Errorf("agent changed during compaction; original history retained")
			}
			return ca.sessionMgr.WithCurrentIdentity(id, version, func() error {
				return ca.sessionMgr.DB().ReplaceCompactionSnapshot(ctx, id, snapshot)
			})
		}, nil
	})
	outputRecovery, supported := any(core).(interface{ SetOutputRecoveryRetries(int) error })
	if !supported {
		return fmt.Errorf("empty-output recovery requires coordinated covonaut SDK support")
	}
	if err := outputRecovery.SetOutputRecoveryRetries(2); err != nil {
		return err
	}
	return nil
}
