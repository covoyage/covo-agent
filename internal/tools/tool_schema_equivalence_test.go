package tools

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestPreparedSchemaSearchMatchesIndependentPreparation(t *testing.T) {
	catalogs := schemaBenchmarkCatalogs(t, 3, 10)
	pool := &toolSearchPreparationPool{}
	var anchors []*toolSearchCache
	for _, catalog := range catalogs {
		shared := &toolSearchCache{preparations: pool}
		independent := &toolSearchCache{preparations: &toolSearchPreparationPool{}}
		a, err := shared.snapshotCatalog(catalog)
		if err != nil {
			t.Fatal(err)
		}
		b, err := independent.snapshotCatalog(catalog)
		if err != nil {
			t.Fatal(err)
		}
		anchors = append(anchors, shared, independent)
		for _, query := range []string{"stock query warehouse", "read inventory metadata", "lookup_007", "select:mcp__inventory__lookup_009,mcp__inventory__lookup_003"} {
			sharedResult, err := json.Marshal(a.search(query, 5))
			if err != nil {
				t.Fatal(err)
			}
			independentResult, err := json.Marshal(b.search(query, 5))
			if err != nil {
				t.Fatal(err)
			}
			if string(sharedResult) != string(independentResult) {
				t.Fatalf("shared preparation changed output/ranking for %q", query)
			}
		}
	}
	runtime.KeepAlive(anchors)
}

func TestPreparedSchemaOutputBudgetsRemainPerRequest(t *testing.T) {
	// Large enough to be deferred at 1 KiB, but valid under a larger budget.
	definitions := []agentcore.ToolDefinition{{
		Name: "budget_fixture", Parameters: map[string]any{
			"type": "object", "description": strings.Repeat("x", 2048),
		},
	}}
	search := buildToolSearchTool(func() []agentcore.ToolDefinition { return definitions })
	small, err := search.Func(context.Background(), json.RawMessage(`{"query":"select:budget_fixture","max_output_bytes":1024}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(small.(map[string]any)["matches"].([]map[string]any)) != 0 {
		t.Fatal("small budget returned an oversized declaration")
	}
	large, err := search.Func(context.Background(), json.RawMessage(`{"query":"select:budget_fixture","max_output_bytes":16384}`))
	if err != nil {
		t.Fatal(err)
	}
	matches := large.(map[string]any)["matches"].([]map[string]any)
	if len(matches) != 1 || !json.Valid(matches[0]["parameters"].(json.RawMessage)) {
		t.Fatalf("budget-limited request altered the prepared full schema: %+v", large)
	}
}
