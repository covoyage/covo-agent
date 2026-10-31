package recovery

import (
	"errors"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type normalizedProviderFailure interface {
	error
	ProviderFailureReason() string
	ProviderStatusCode() int
	ProviderRetryable() bool
	ProviderRetryAfter() time.Duration
}

func normalizeProviderFailure(err error, status int) normalizedProviderFailure {
	normalizer, supported := any(new(agentcore.Agent)).(interface {
		NormalizeProviderFailure(error, int) error
	})
	if !supported {
		return nil
	}
	var failure normalizedProviderFailure
	if errors.As(normalizer.NormalizeProviderFailure(err, status), &failure) {
		return failure
	}
	return nil
}
