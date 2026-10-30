package sandbox

import (
	"sync"
	"testing"
)

func TestConcurrentProcessKillAndDrainFinalizesOnce(t *testing.T) {
	store, session := outputProcessFixture(t, "hold")
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			result := store.Kill(session.ID)
			if result["status"] != "killed" && result["status"] != "already_exited" {
				t.Errorf("concurrent kill failed: %+v", result)
			}
		}()
	}
	workers.Wait()
	if result := store.Wait(session.ID, 5); result["status"] != "exited" || result["output_complete"] != true {
		t.Fatalf("kill/drain lifecycle did not finalize: %+v", result)
	}
}
