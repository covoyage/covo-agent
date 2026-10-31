package recovery

import (
	"errors"
	"testing"
)

func TestQuotaDecisionPrecedesGeneric429AndDoesNotRotate(t *testing.T) {
	err := errors.New(`api error (status 429): {"error":{"code":"429","type":"limitation","message":"quota exhausted"}}`)
	if normalizeProviderFailure(err, 0) == nil {
		t.Skip("coordinated SDK required")
	}
	for _, status := range []int{0, 429} {
		classified := ClassifyError(err, status, "mock", "mock")
		if classified.Reason != FailoverBilling || classified.Retryable || classified.ShouldRotateCred || classified.ShouldFallback ||
			classified.ShouldCompress || !classified.Reason.IsTerminal() || classified.Reason.NeedsCredentialRotation() || classified.Reason.NeedsFallback() {
			t.Fatalf("quota was treated as a recoverable limit: %+v", classified)
		}
	}
}

func TestTransientLimitAndQuotaHaveDifferentActions(t *testing.T) {
	err := errors.New(`api error (status 429): {"error":{"code":"429","type":"limitation","message":"Too many requests"}}`)
	if normalizeProviderFailure(err, 0) == nil {
		t.Skip("coordinated SDK required")
	}
	classified := ClassifyError(err, 0, "mock", "mock")
	if classified.Reason != FailoverRateLimit || !classified.Retryable || classified.ShouldFallback {
		t.Fatalf("temporary rate limit became terminal: %+v", classified)
	}
}
