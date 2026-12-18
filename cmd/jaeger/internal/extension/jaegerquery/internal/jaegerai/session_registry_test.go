// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
)

// fakeClock is a hand-driven clock so expiry tests never depend on how long the
// test goroutine takes to reach the next line.
type fakeClock struct {
	t time.Time
}

func (c *fakeClock) now() time.Time { return c.t }

func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// newClockControlledRegistry returns a registry whose expiry is driven by the
// returned clock instead of wall-clock time.
func newClockControlledRegistry(ttl time.Duration) (*sessionRegistry, *fakeClock) {
	clock := &fakeClock{t: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)}
	reg := newSessionRegistry(ttl)
	reg.now = clock.now
	reg.lastSweep = clock.t
	return reg, clock
}

func TestSessionRegistry_BasicLifecycle(t *testing.T) {
	reg := newSessionRegistry(5 * time.Minute)
	assert.Equal(t, 0, reg.count())

	// Empty lookups
	sid, ok := reg.get("")
	assert.False(t, ok)
	assert.Empty(t, sid)

	sid, ok = reg.get("non-existent")
	assert.False(t, ok)
	assert.Empty(t, sid)

	// Set and get
	reg.set("thread-1", acp.SessionId("sess-1"))
	assert.Equal(t, 1, reg.count())

	sid, ok = reg.get("thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-1"), sid)

	// Update existing
	reg.set("thread-1", acp.SessionId("sess-2"))
	sid, ok = reg.get("thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-2"), sid)

	// Delete
	reg.delete("thread-1")
	assert.Equal(t, 0, reg.count())
	sid, ok = reg.get("thread-1")
	assert.False(t, ok)
	assert.Empty(t, sid)

	// Empty set / delete no-ops
	reg.set("", acp.SessionId("sess-x"))
	reg.set("thread-x", "")
	assert.Equal(t, 0, reg.count())
	reg.delete("")
}

func TestSessionRegistry_TTLExpiration(t *testing.T) {
	ttl := 10 * time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("thread-short", acp.SessionId("sess-short"))
	sid, ok := reg.get("thread-short")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-short"), sid)

	// Still inside the TTL: the entry is served.
	clock.advance(ttl)
	sid, ok = reg.get("thread-short")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-short"), sid)

	// Past the TTL with no refresh in between: the entry is gone.
	clock.advance(ttl + time.Millisecond)
	sid, ok = reg.get("thread-short")
	assert.False(t, ok)
	assert.Empty(t, sid)
	assert.Equal(t, 0, reg.count())
}

// An abandoned thread must not survive because nobody asks for it again: the
// next turn on any other thread sweeps it.
func TestSessionRegistry_SweepsAbandonedThreadsOnOtherTraffic(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("abandoned-1", acp.SessionId("sess-1"))
	reg.set("abandoned-2", acp.SessionId("sess-2"))
	assert.Equal(t, 2, reg.count())

	clock.advance(2 * ttl)

	// A different thread arrives; its set must sweep the idle entries.
	reg.set("fresh", acp.SessionId("sess-3"))
	assert.Equal(t, 1, reg.count(), "abandoned mappings are evicted without being looked up")

	sid, ok := reg.get("abandoned-1")
	assert.False(t, ok)
	assert.Empty(t, sid)
}

func TestSessionRegistry_GetSweepsOtherThreads(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("abandoned", acp.SessionId("sess-1"))
	clock.advance(2 * ttl)

	// A miss on an unrelated thread still evicts the expired entry.
	sid, ok := reg.get("never-seen")
	assert.False(t, ok)
	assert.Empty(t, sid)
	assert.Equal(t, 0, reg.count())
}

// The sweep is throttled, so a burst of turns does not walk the map each time.
func TestSessionRegistry_SweepIsThrottled(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("abandoned", acp.SessionId("sess-1"))
	clock.advance(2 * ttl)

	// First set after the sweep interval sweeps.
	reg.set("fresh", acp.SessionId("sess-2"))
	assert.Equal(t, 1, reg.count())

	// A second set inside the same interval does not sweep again.
	reg.set("fresh-2", acp.SessionId("sess-3"))
	assert.Equal(t, 2, reg.count())
}

func TestSessionRegistry_TouchKeepsSessionAlive(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("thread", acp.SessionId("sess-1"))
	clock.advance(ttl)

	// A turn that ran for a whole TTL refreshes the mapping when it finishes.
	reg.touch("thread", acp.SessionId("sess-1"))
	clock.advance(ttl - time.Millisecond)

	sid, ok := reg.get("thread")
	assert.True(t, ok, "a finished prompt must keep its session inside the TTL")
	assert.Equal(t, acp.SessionId("sess-1"), sid)
}

func TestSessionRegistry_TouchIgnoresForeignSession(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("thread", acp.SessionId("sess-1"))
	clock.advance(ttl)

	// A delayed turn for a session that no longer owns the thread must not
	// extend the current mapping.
	reg.touch("thread", acp.SessionId("sess-other"))
	clock.advance(time.Millisecond)

	sid, ok := reg.get("thread")
	assert.False(t, ok, "a foreign touch must not refresh the mapping")
	assert.Empty(t, sid)
}

func TestSessionRegistry_DeleteIfMatch(t *testing.T) {
	reg, _ := newClockControlledRegistry(time.Minute)

	reg.set("thread", acp.SessionId("sess-1"))

	// A delayed failure for an older session must leave the current one alone.
	reg.deleteIfMatch("thread", acp.SessionId("sess-0"))
	assert.Equal(t, 1, reg.count())

	sid, ok := reg.get("thread")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-1"), sid)

	// The owning session's failure drops it.
	reg.deleteIfMatch("thread", acp.SessionId("sess-1"))
	assert.Equal(t, 0, reg.count())

	// No-ops.
	reg.deleteIfMatch("", acp.SessionId("sess-1"))
	reg.deleteIfMatch("thread", "")
	assert.Equal(t, 0, reg.count())
}
