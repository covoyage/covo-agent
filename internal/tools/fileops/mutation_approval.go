package fileops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

type mutationApprovalKey struct{}
type mutationApproval struct {
	request  func(context.Context, json.RawMessage) error
	expected map[string]FileVersion
}

func WithMutationApproval(ctx context.Context, request func(context.Context, json.RawMessage) error) context.Context {
	return context.WithValue(ctx, mutationApprovalKey{}, &mutationApproval{request: request, expected: make(map[string]FileVersion)})
}

func mutationApprovalFromContext(ctx context.Context) *mutationApproval {
	scope, _ := ctx.Value(mutationApprovalKey{}).(*mutationApproval)
	return scope
}

func newMutationPreview(ctx context.Context) (context.Context, *DiffCollector) {
	var preview *DiffCollector
	if mutationApprovalFromContext(ctx) != nil {
		preview = &DiffCollector{}
	}
	return context.WithValue(ctx, diffCollectorKey{}, preview), preview
}

func RevalidateMutation(ctx context.Context) error {
	scope := mutationApprovalFromContext(ctx)
	if scope == nil || len(scope.expected) == 0 {
		return fmt.Errorf("mutation approval has no versioned plan")
	}
	for path, expected := range scope.expected {
		actual, err := CheckCurrentFileVersion(ctx, path)
		if err != nil {
			return err
		}
		if actual != expected {
			InvalidateFileVersions(ctx, []string{path})
			return fmt.Errorf("file changed during mutation approval; reread %s", path)
		}
	}
	return ctx.Err()
}

func approveMutation(ctx context.Context, collector *DiffCollector) error {
	scope := mutationApprovalFromContext(ctx)
	if scope == nil {
		return nil
	}
	diffs := collector.diffs()
	raw, err := json.Marshal(diffs)
	if err != nil {
		return fmt.Errorf("encode mutation preview: %w", err)
	}
	return scope.request(ctx, raw)
}

func MutationNotStarted(err error) bool {
	var marker interface{ MutationNotStarted() bool }
	return errors.As(err, &marker) && marker.MutationNotStarted()
}
