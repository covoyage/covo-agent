package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func schemaBenchmarkCatalogs(tb testing.TB, agents, tools int) [][]toolSearchDefinition {
	tb.Helper()
	definitions := make([]toolSearchDefinition, tools)
	for i := range definitions {
		definitions[i] = toolSearchDefinition{
			ToolDefinition: agentcore.ToolDefinition{
				Name:        MCPToolName("inventory", fmt.Sprintf("lookup_%03d", i)),
				Description: "Look up inventory by SKU. Supports warehouse selection, paginated results, action filtering, and optional metadata.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"sku":       map[string]any{"type": "string", "description": "Product stock keeping unit"},
						"action":    map[string]any{"type": "string", "enum": []string{"stock_query", "warehouse_lookup", "list_available"}},
						"warehouse": map[string]any{"type": "integer", "minimum": json.Number("9007199254740993")},
						"page":      map[string]any{"type": "integer", "minimum": 1, "maximum": 1000},
						"filters":   map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/filter"}},
					},
					"$defs": map[string]any{"filter": map[string]any{
						"type": "object", "properties": map[string]any{
							"field": map[string]any{"type": "string"},
							"value": map[string]any{"type": "string", "description": "Exact stock metadata value"},
						}, "required": []string{"field", "value"},
					}},
					"required": []string{"sku", "action"}, "additionalProperties": false,
				},
			},
			RetrievalTerms: []string{"inventory", fmt.Sprintf("lookup_%03d", i)},
		}
	}
	encoded, err := json.Marshal(definitions)
	if err != nil {
		tb.Fatal(err)
	}
	catalogs := make([][]toolSearchDefinition, agents)
	for agent := range catalogs {
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&catalogs[agent]); err != nil {
			tb.Fatal(err)
		}
		for i := range catalogs[agent] {
			catalogs[agent][i].Source = &toolSearchSource{
				Server: "inventory", Tool: fmt.Sprintf("lookup_%03d", i),
				Connection: fmt.Sprintf("connection-%d", agent), Revision: 1,
			}
		}
	}
	return catalogs
}

func BenchmarkToolSchemaMultiAgent(b *testing.B) {
	for _, agents := range []int{1, 8} {
		catalogs := schemaBenchmarkCatalogs(b, agents, 100)
		b.Run(fmt.Sprintf("agents_%d", agents), func(b *testing.B) {
			b.Run("cold_catalog", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					caches := make([]toolSearchCache, agents)
					pool := &toolSearchPreparationPool{}
					for i := range caches {
						caches[i].preparations = pool
						if _, err := caches[i].snapshotCatalog(catalogs[i]); err != nil {
							b.Fatal(err)
						}
					}

					runtime.KeepAlive(caches)
				}
			})
			for _, search := range []bool{false, true} {
				name := "warm_catalog"
				if search {
					name = "warm_search"
				}
				b.Run(name, func(b *testing.B) {
					caches := make([]toolSearchCache, agents)
					pool := &toolSearchPreparationPool{}
					for i := range caches {
						caches[i].preparations = pool
						if _, err := caches[i].snapshotCatalog(catalogs[i]); err != nil {
							b.Fatal(err)
						}
					}
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						for i := range caches {
							index, err := caches[i].snapshotCatalog(catalogs[i])
							if err != nil {
								b.Fatal(err)
							}
							if search {
								result := index.search("stock query warehouse", 5)
								if _, err := json.Marshal(result); err != nil {
									b.Fatal(err)
								}
							}
						}
					}
				})
			}
		})
	}
}
