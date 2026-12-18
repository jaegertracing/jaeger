// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"sync"
	"time"

	"github.com/coder/acp-go-sdk"
)

const (
	// defaultSessionTTL is the idle time after which a thread's ACP session
	// mapping is dropped when the caller does not configure one.
	defaultSessionTTL = 30 * time.Minute
	// minSweepInterval bounds how often a request pays for a full sweep of the
	// registry, so a burst of turns on other threads cannot turn every request
	// into a map walk.
	minSweepInterval = time.Second
)

type sessionEntry struct {
	sessionID  acp.SessionId
	lastActive time.Time
}

// sessionRegistry maps an AG-UI threadId to its active ACP sessionId.
// This allows subsequent chat turns on the same thread to resume the
// warm ACP session rather than creating a fresh session on every request.
//
// Like turnRegistry, the registry is in-memory and tied to the process
// lifetime. It evicts sessions after an idle TTL. Eviction does not wait for
// the abandoned thread to be looked up again: every get and set also sweeps
// the expired entries of every other thread, at most once per sweepEvery.
type sessionRegistry struct {
	mu         sync.RWMutex
	sessions   map[string]sessionEntry
	ttl        time.Duration
	sweepEvery time.Duration
	// now is time.Now in production. Tests replace it to control expiry
	// without sleeping.
	now       func() time.Time
	lastSweep time.Time
}

// newSessionRegistry constructs a session registry with the given idle TTL.
// A non-positive TTL defaults to defaultSessionTTL.
func newSessionRegistry(ttl time.Duration) *sessionRegistry {
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	sweepEvery := ttl / 2
	if sweepEvery < minSweepInterval {
		sweepEvery = minSweepInterval
	}
	now := time.Now
	return &sessionRegistry{
		sessions:   make(map[string]sessionEntry),
		ttl:        ttl,
		sweepEvery: sweepEvery,
		now:        now,
		lastSweep:  now(),
	}
}

// get returns the active ACP session id for threadID, refreshing its idle TTL.
// Returns "", false if threadID is empty, not found, or expired.
func (r *sessionRegistry) get(threadID string) (acp.SessionId, bool) {
	if threadID == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.sweepLocked(now)

	entry, ok := r.sessions[threadID]
	if !ok {
		return "", false
	}
	if now.Sub(entry.lastActive) > r.ttl {
		delete(r.sessions, threadID)
		return "", false
	}
	entry.lastActive = now
	r.sessions[threadID] = entry
	return entry.sessionID, true
}

// set records the session id for threadID with the current timestamp.
func (r *sessionRegistry) set(threadID string, sessionID acp.SessionId) {
	if threadID == "" || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.sweepLocked(now)
	r.sessions[threadID] = sessionEntry{
		sessionID:  sessionID,
		lastActive: now,
	}
}

// touch refreshes the idle timer of threadID after a turn on it completes, so a
// prompt that runs longer than the TTL cannot expire the mapping it is using.
// It does nothing when threadID now maps to a different session, which is what
// keeps a delayed turn from extending another turn's session.
func (r *sessionRegistry) touch(threadID string, sessionID acp.SessionId) {
	if threadID == "" || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[threadID]
	if !ok || entry.sessionID != sessionID {
		return
	}
	entry.lastActive = r.now()
	r.sessions[threadID] = entry
}

// delete removes the session entry for threadID.
func (r *sessionRegistry) delete(threadID string) {
	if threadID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessions, threadID)
}

// deleteIfMatch removes the session entry for threadID only when it still maps
// to sessionID. A failed turn uses it so a delayed failure cannot drop a newer
// mapping that another turn of the same thread has already stored.
func (r *sessionRegistry) deleteIfMatch(threadID string, sessionID acp.SessionId) {
	if threadID == "" || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[threadID]
	if !ok || entry.sessionID != sessionID {
		return
	}
	delete(r.sessions, threadID)
}

// sweepLocked drops every entry that has been idle for longer than the TTL. It
// runs at most once per sweepEvery so the cost stays bounded; callers hold r.mu.
func (r *sessionRegistry) sweepLocked(now time.Time) {
	if now.Sub(r.lastSweep) < r.sweepEvery {
		return
	}
	r.lastSweep = now
	for threadID, entry := range r.sessions {
		if now.Sub(entry.lastActive) > r.ttl {
			delete(r.sessions, threadID)
		}
	}
}

// count returns the active number of tracked thread sessions.
func (r *sessionRegistry) count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.sessions)
}
