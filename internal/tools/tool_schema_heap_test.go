package tools

import (
	"runtime"
	"testing"
)

func schemaRetainedHeap(tb testing.TB, catalogs [][]toolSearchDefinition, shared bool) int64 {
	tb.Helper()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pool := &toolSearchPreparationPool{}
	caches := make([]toolSearchCache, len(catalogs))
	for i := range caches {
		caches[i].preparations = pool
		if !shared {
			caches[i].preparations = &toolSearchPreparationPool{}
		}
		if _, err := caches[i].snapshotCatalog(catalogs[i]); err != nil {
			tb.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(caches)
	runtime.KeepAlive(catalogs)
	return int64(after.HeapAlloc) - int64(before.HeapAlloc)
}

func TestToolSchemaRetainedHeapMeasurement(t *testing.T) {
	catalogs := schemaBenchmarkCatalogs(t, 8, 100)
	// Diagnostic samples, not a timing/heap CI threshold: GC and unrelated
	// process allocations vary. Pointer-count tests enforce exact deduplication.
	for sample := 0; sample < 3; sample++ {
		independent := schemaRetainedHeap(t, catalogs, false)
		shared := schemaRetainedHeap(t, catalogs, true)
		t.Logf("sample=%d agents=8 tools=100 independent_retained_heap_bytes=%d shared_retained_heap_bytes=%d (input catalogs excluded; sampled GC heap, not whole-agent RSS)", sample+1, independent, shared)
	}
}
