package testkit

import (
	"sync"
	"time"

	"github.com/Gwakko/ticket-triage/internal/usecase/port"
)

// FakeClock is a manually advanced port.Clock for tests.
type FakeClock struct {
	mu  sync.Mutex
	now time.Time
}

var _ port.Clock = (*FakeClock)(nil)

// NewFakeClock starts the clock at start (converted to UTC).
func NewFakeClock(start time.Time) *FakeClock { return &FakeClock{now: start.UTC()} }

// Now returns the current fake time.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}
