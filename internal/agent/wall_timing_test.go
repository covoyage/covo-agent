package agent

import (
	"testing"
	"time"
)

func TestWallTimingExclusiveOverlapAccounting(t *testing.T) {
	start := time.Now()
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	clock := newWallClock(start)
	tools := clock.enter(wallTools, at(2))
	model := clock.enter(wallModel, at(4))
	auxiliary := clock.enter(wallAuxiliary, at(6))
	approval := clock.enter(wallApproval, at(8))
	approval(at(10))
	auxiliary(at(12))
	model(at(14))
	tools(at(16))
	event := clock.finish(at(20))
	if event.Total != 20*time.Second || event.Overhead != 6*time.Second ||
		event.Tools != 4*time.Second || event.Model != 4*time.Second ||
		event.Auxiliary != 4*time.Second || event.Approval != 2*time.Second {
		t.Fatalf("incorrect exclusive attribution: %+v", event)
	}
	if event.Model+event.Auxiliary+event.Approval+event.Tools+event.Overhead != event.Total {
		t.Fatal("exclusive durations do not sum exactly to wall time")
	}
}

func TestWallTimingParallelToolsCountOnceAndSealLateWork(t *testing.T) {
	start := time.Now()
	clock := newWallClock(start)
	first := clock.enter(wallTools, start)
	second := clock.enter(wallTools, start.Add(5*time.Second))
	first(start.Add(10 * time.Second))
	// Scope ends before the second worker, clipping its contribution.
	event := clock.finish(start.Add(12 * time.Second))
	second(start.Add(20 * time.Second))
	first(start.Add(30 * time.Second))
	clock.enter(wallModel, start.Add(40*time.Second))(start.Add(50 * time.Second))
	if event.Tools != 12*time.Second || clock.finish(start.Add(60*time.Second)) != event {
		t.Fatalf("parallel/late activity duplicated or extended time: %+v", event)
	}
}

func TestWallTimingDoesNotRetainCompletedIntervals(t *testing.T) {
	start := time.Now()
	clock := newWallClock(start)
	for i := range 10000 {
		at := start.Add(time.Duration(i) * time.Nanosecond)
		clock.enter(wallModel, at)(at.Add(time.Nanosecond))
	}
	event := clock.finish(start.Add(10000 * time.Nanosecond))
	if event.Model != 10000*time.Nanosecond || event.Total != event.Model || clock.active != [wallCategoryCount]int{} {
		t.Fatalf("completed intervals left active state or lost time: %+v", event)
	}
}
