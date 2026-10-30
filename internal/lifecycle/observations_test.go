package lifecycle

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestObservationsAreValuesAndPanicsDoNotAffectOtherObservers(t *testing.T) {
	registry := NewRegistry()
	registry.RegisterObserver(Observer{Name: "mutate", ModelRequest: func(event ModelRequestEvent) {
		event.Model = "replacement"
		event.Status = "deny"
	}, Timing: func(event TimingEvent) { event.Total = 0 }})
	registry.RegisterObserver(Observer{Name: "panic", ModelRequest: func(ModelRequestEvent) { panic("diagnostic failed") },
		Timing: func(TimingEvent) { panic("diagnostic failed") }})
	var request ModelRequestEvent
	var timing TimingEvent
	registry.RegisterObserver(Observer{Name: "capture", ModelRequest: func(event ModelRequestEvent) { request = event },
		Timing: func(event TimingEvent) { timing = event }})
	registry.ObserveModelRequest(ModelRequestEvent{Model: "original", Status: "completed"})
	registry.ObserveTiming(TimingEvent{Total: 5})
	if request.Model != "original" || request.Status != "completed" || timing.Total != 5 {
		t.Fatal("observer mutation escaped its value copy")
	}
}

func TestObserversCanUnregisterAndRunConcurrently(t *testing.T) {
	registry := NewRegistry()
	var count atomic.Int64
	registry.RegisterObserver(Observer{Name: "capture", ModelRequest: func(ModelRequestEvent) { count.Add(1) }})
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 100 {
				registry.ObserveModelRequest(ModelRequestEvent{})
			}
		}()
	}
	workers.Wait()
	if count.Load() != 800 {
		t.Fatalf("observations lost: %d", count.Load())
	}
	registry.UnregisterObserver("capture")
	registry.ObserveModelRequest(ModelRequestEvent{})
	if count.Load() != 800 {
		t.Fatal("unregistered observer still ran")
	}
	registry.RegisterObserver(Observer{Name: "self-remove", ModelRequest: func(ModelRequestEvent) {
		registry.UnregisterObserver("self-remove")
	}})
	registry.ObserveModelRequest(ModelRequestEvent{})
}
