package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestRunCodePreservesOutputMetadataOnExecutionError(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	tool := BuildRunCodeToolWithRegistry(core)
	output, err := tool.Func(context.Background(), json.RawMessage(`{"code":"this is not valid go code !!!","timeout":30}`))
	if err == nil || output == nil {
		t.Fatalf("execution failure lost structured result: output=%+v err=%v", output, err)
	}
	result := output.(map[string]any)
	if result["status"] != "error" || result["exit_code"] == 0 || result["output_complete"] == nil ||
		result["omitted_bytes"] == nil || !strings.Contains(err.Error(), "output_complete=") {
		t.Fatalf("error/capture state not visible through tool wrapper: %+v err=%v", result, err)
	}
}
