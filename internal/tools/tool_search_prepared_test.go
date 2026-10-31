package tools

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/covoyage/covonaut/agentcore"
)

func TestPreparedSchemasShareOnlySourceFreeData(t *testing.T) {
	catalogs := schemaBenchmarkCatalogs(t, 8, 100)
	pool := &toolSearchPreparationPool{}
	caches := make([]toolSearchCache, len(catalogs))
	unique := make(map[*toolSearchPreparedDocument]bool)
	for agent := range caches {
		caches[agent].preparations = pool
		index, err := caches[agent].snapshotCatalog(catalogs[agent])
		if err != nil {
			t.Fatal(err)
		}
		for position, definition := range catalogs[agent] {
			document := caches[agent].documents[definition.Name]
			unique[document.prepared] = true
			if document.prepared.definition.Source != nil || document.prepared.document.source != nil {
				t.Fatal("shared preparation retained connection identity")
			}
			if document.definition.Source == definition.Source || document.document.source != document.definition.Source ||
				!toolSearchSourceEqual(document.definition.Source, definition.Source) {
				t.Fatal("source was not frozen in an independent binding")
			}
			if index.documents[position].source.Connection != definition.Source.Connection {
				t.Fatal("agent's index inherited another connection")
			}
		}
	}
	if len(unique) != 100 {
		t.Fatalf("800 tool bindings should retain 100 shared preparations, got %d", len(unique))
	}
	if caches[0].index == caches[1].index || caches[0].documents[catalogs[0][0].Name] == caches[1].documents[catalogs[1][0].Name] {
		t.Fatal("per-agent index or binding was shared")
	}
	before := caches[1].documents[catalogs[1][0].Name]
	catalogs[1][0].Source.Revision++
	catalogs[1][0].Source.Connection = "replaced"
	if _, err := caches[1].snapshotCatalog(catalogs[1]); err != nil {
		t.Fatal(err)
	}
	after := caches[1].documents[catalogs[1][0].Name]
	if before == after || before.prepared != after.prepared || before.definition.Source.Connection == "replaced" {
		t.Fatal("source-only update rebuilt shared metadata or mutated an old binding")
	}
	runtime.KeepAlive(caches)
}

func TestPreparedSchemasInvalidateAllRelevantMetadata(t *testing.T) {
	for _, field := range []string{"name", "description", "terms", "schema"} {
		t.Run(field, func(t *testing.T) {
			definition := schemaBenchmarkCatalogs(t, 1, 1)[0][0]
			pool := &toolSearchPreparationPool{}
			first, err := pool.acquire(definition)
			if err != nil {
				t.Fatal(err)
			}
			switch field {
			case "name":
				definition.Name += "_changed"
			case "description":
				definition.Description += " Updated capability."
			case "terms":
				definition.RetrievalTerms = append(definition.RetrievalTerms, "changed")
			case "schema":
				definition.Parameters["properties"].(map[string]any)["warehouse"].(map[string]any)["minimum"] = json.Number("9007199254740992")
			}
			second, err := pool.acquire(definition)
			if err != nil {
				t.Fatal(err)
			}
			if first == second {
				t.Fatalf("%s change reused stale preparation", field)
			}
			if !strings.Contains(string(first.document.parameters), "9007199254740993") {
				t.Fatal("registered schema mutation changed a frozen preparation")
			}
			runtime.KeepAlive(first)
		})
	}
}

func TestPreparedSchemaSearchOutputsCannotMutateOtherAgents(t *testing.T) {
	catalogs := schemaBenchmarkCatalogs(t, 2, 1)
	pool := &toolSearchPreparationPool{}
	first, second := &toolSearchCache{preparations: pool}, &toolSearchCache{preparations: pool}
	a, err := first.snapshotCatalog(catalogs[0])
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.snapshotCatalog(catalogs[1])
	if err != nil {
		t.Fatal(err)
	}
	matches := a.search("stock query", 1)["matches"].([]map[string]any)
	matches[0]["parameters"].(json.RawMessage)[0] = '!'
	matches[0]["source"] = toolSearchSource{Connection: "caller mutation"}
	for _, index := range []*toolSearchIndex{a, b} {
		result := index.search("stock query", 1)["matches"].([]map[string]any)[0]
		if !json.Valid(result["parameters"].(json.RawMessage)) || result["source"].(toolSearchSource).Connection == "caller mutation" {
			t.Fatal("result mutation escaped into a shared definition")
		}
	}
}

func TestPreparedSchemasDoNotShareVisibilityOrReview(t *testing.T) {
	parameters := map[string]any{"type": "object"}
	stores := []*MCPStore{NewMCPStore(), NewMCPStore()}
	clients := []*discoveryMCPClient{{}, {}}
	cores := []*agentcore.Agent{agentcore.New(agentcore.Config{}), agentcore.New(agentcore.Config{})}
	for _, core := range cores {
		t.Cleanup(core.Close)
	}
	var catalogs [2][]toolSearchDefinition
	caches := []*toolSearchCache{{}, {}}
	for i, store := range stores {
		store.servers["inventory"] = &mcpServer{
			config: mcpServerConfig{Name: "inventory", Timeout: 1}, connected: true,
			client: clients[i], closeConn: clients[i].Close,
			tools: []mcpToolDef{{Name: "lookup", Description: "Read inventory", InputSchema: parameters}},
		}
		cores[i].RegisterTools(buildMCPTool(store))
		var err error
		catalogs[i], err = store.discoveryCatalog()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := caches[i].snapshotCatalog(catalogs[i]); err != nil {
			t.Fatal(err)
		}
	}
	const name = "mcp__inventory__lookup"
	if caches[0].documents[name].prepared != caches[1].documents[name].prepared {
		t.Fatal("equivalent metadata from independent connections was not shared")
	}
	reviews := []*toolSchemaReview{{}, {}}
	retainDiscoveryResult(t, cores[0], "tool_search", caches[0].index.search("select:"+name, 1))
	reviews[0].replace(cores[0].State().Messages())
	reviews[1].replace(cores[1].State().Messages())
	getCatalog := func(context.Context) ([]toolSearchDefinition, error) { return stores[1].discoveryCatalog() }
	bridge := buildToolCallToolWithCatalog(cores[1], reviews[1].check, getCatalog, reviews[1])
	call := func(want string) {
		t.Helper()
		result, err := bridge.Func(context.Background(), json.RawMessage(`{"name":"mcp__inventory__lookup","arguments":{}}`))
		if err != nil || result.(map[string]any)["status"] != want {
			t.Fatalf("want %s, got %+v err=%v", want, result, err)
		}
	}
	call("schema_required")
	reviews[1].replace(cores[0].State().Messages())
	call("schema_changed")
	if clients[1].calls != 0 {
		t.Fatal("unreviewed or foreign-reviewed schema executed")
	}
	retainDiscoveryResult(t, cores[1], "tool_search", caches[1].index.search("select:"+name, 1))
	reviews[1].replace(cores[1].State().Messages())
	call("ok")
	if clients[1].calls != 1 || clients[0].calls != 0 {
		t.Fatal("shared definition redirected a call to another connection")
	}
	visible := false
	search := buildToolSearchToolWithCatalog(getCatalog,
		func(context.Context, string) bool { return visible })
	result, err := search.Func(context.Background(), json.RawMessage(`{"query":"inventory"}`))
	if err != nil || len(result.(map[string]any)["matches"].([]map[string]any)) != 0 {
		t.Fatalf("sharing bypassed per-agent visibility: %+v err=%v", result, err)
	}
	visible = true
	result, err = search.Func(context.Background(), json.RawMessage(`{"query":"inventory"}`))
	if err != nil || len(result.(map[string]any)["matches"].([]map[string]any)) != 1 {
		t.Fatalf("visibility update did not take effect: %+v err=%v", result, err)
	}
}

func expiredPreparationPool(t *testing.T) (*toolSearchPreparationPool, weak.Pointer[toolSearchPreparedDocument]) {
	t.Helper()
	pool := &toolSearchPreparationPool{}
	prepared, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{Name: "ephemeral"}})
	if err != nil {
		t.Fatal(err)
	}
	return pool, weak.Make(prepared)
}

func TestPreparedSchemaPoolDoesNotKeepCompletedAgentsAlive(t *testing.T) {
	pool, pointer := expiredPreparationPool(t)
	for range 10 {
		runtime.GC()
		if pointer.Value() == nil {
			break
		}
	}
	if pointer.Value() != nil {
		t.Fatal("shared index kept a source-free preparation strongly reachable")
	}
	prepared, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{Name: "next"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.entries) != 1 {
		t.Fatalf("cache miss did not prune expired entries: %d", len(pool.entries))
	}
	runtime.KeepAlive(prepared)
}

func TestPreparedSchemaPoolBoundDoesNotEvictLiveDefinitions(t *testing.T) {
	pool := &toolSearchPreparationPool{entries: make(map[[32]byte]weak.Pointer[toolSearchPreparedDocument])}
	held := &toolSearchPreparedDocument{}
	for i := range maxToolSearchPreparations {
		var key [32]byte
		binary.LittleEndian.PutUint64(key[:], uint64(i))
		pool.entries[key] = weak.Make(held)
	}
	prepared, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{Name: "over capacity"}})
	if err != nil || prepared.definition.Name != "over capacity" {
		t.Fatalf("full index changed preparation behavior: %+v err=%v", prepared, err)
	}
	if len(pool.entries) != maxToolSearchPreparations {
		t.Fatal("weak index exceeded its entry bound or evicted live entries")
	}
	runtime.KeepAlive(held)
}

func TestPreparedSchemaConcurrentPublication(t *testing.T) {
	catalogs := schemaBenchmarkCatalogs(t, 8, 10)
	pool := &toolSearchPreparationPool{}
	caches := make([]toolSearchCache, len(catalogs))
	var workers sync.WaitGroup
	for i := range caches {
		caches[i].preparations = pool
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := caches[i].snapshotCatalog(catalogs[i]); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	for i := 1; i < len(caches); i++ {
		for name, first := range caches[0].documents {
			if caches[i].documents[name].prepared != first.prepared {
				t.Fatal("concurrent publication retained duplicate live preparations")
			}
		}
	}
	runtime.KeepAlive(caches)
}

type blockedSchemaValue struct {
	started chan struct{}
	release chan struct{}
}

func (value blockedSchemaValue) MarshalJSON() ([]byte, error) {
	close(value.started)
	<-value.release
	return []byte(`"released"`), nil
}

func TestPreparedSchemaConstructionDoesNotHoldSharedLock(t *testing.T) {
	pool := &toolSearchPreparationPool{}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{Name: "blocked", Parameters: map[string]any{
			"const": blockedSchemaValue{started: started, release: release},
		}}})
		done <- err
	}()
	<-started
	other := make(chan error, 1)
	go func() {
		_, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{Name: "unrelated"}})
		other <- err
	}()
	select {
	case err := <-other:
		if err != nil {
			close(release)
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(release)
		<-done
		t.Fatal("schema construction blocked an unrelated cache entry")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPreparedSchemaErrorsAreNotCached(t *testing.T) {
	pool := &toolSearchPreparationPool{}
	_, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{
		Name: "invalid", Parameters: map[string]any{"const": make(chan int)},
	}})
	if err == nil || len(pool.entries) != 0 {
		t.Fatalf("invalid input was cached or swallowed: err=%v entries=%d", err, len(pool.entries))
	}
	if _, err := pool.acquire(toolSearchDefinition{ToolDefinition: agentcore.ToolDefinition{Name: "valid"}}); err != nil {
		t.Fatal(err)
	}
}
