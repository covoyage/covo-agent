package agent

import (
	"sync"
	"time"

	"github.com/covoyage/covo-agent/internal/lifecycle"
)

type wallCategory int

// Highest active category wins. Parallel tools count once, not once per tool.
const (
	wallTools wallCategory = iota
	wallModel
	wallAuxiliary
	wallApproval
	wallCategoryCount
)

type wallClock struct {
	mu       sync.Mutex
	start    time.Time
	last     time.Time
	active   [wallCategoryCount]int
	elapsed  [wallCategoryCount]time.Duration
	overhead time.Duration
	closed   bool
}

func newWallClock(at time.Time) *wallClock {
	return &wallClock{start: at, last: at}
}

func (c *wallClock) advance(at time.Time) {
	if at.Before(c.last) {
		at = c.last
	}
	duration := at.Sub(c.last)
	c.last = at
	for category := wallCategoryCount - 1; category >= 0; category-- {
		if c.active[category] > 0 {
			c.elapsed[category] += duration
			return
		}
	}
	c.overhead += duration
}

func (c *wallClock) enter(category wallCategory, at time.Time) func(time.Time) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return func(time.Time) {}
	}
	c.advance(at)
	c.active[category]++
	c.mu.Unlock()
	var once sync.Once
	return func(at time.Time) {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.closed {
				c.advance(at)
				c.active[category]--
			}
		})
	}
}

func (c *wallClock) finish(at time.Time) lifecycle.TimingEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.advance(at)
		c.closed = true
	}
	return lifecycle.TimingEvent{
		Total: c.last.Sub(c.start),
		Model: c.elapsed[wallModel], Auxiliary: c.elapsed[wallAuxiliary],
		Approval: c.elapsed[wallApproval], Tools: c.elapsed[wallTools], Overhead: c.overhead,
	}
}
