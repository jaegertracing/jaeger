// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jaegertracing/jaeger/internal/headerforwarding"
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

// sessionKey identifies one conversation: the caller the query server's
// middleware authenticated, plus the AG-UI threadId the browser chose. The
// threadId alone is client-supplied, so keying on it by itself would let one
// caller resume another caller's conversation.
type sessionKey struct {
	caller   string
	threadID string
}

type sessionEntry struct {
	sessionID  acp.SessionId
	lastActive time.Time
}

// turnLock serialises the turns of one conversation. refs counts the turns that
// hold or wait for it, so the registry can drop the lock once nobody needs it.
type turnLock struct {
	mu   sync.Mutex
	refs int
}

// sessionRegistry maps a conversation (caller + AG-UI threadId) to its active
// ACP sessionId, so a later turn on the same thread can resume the warm ACP
// session instead of creating a fresh one, and it serialises those turns so two
// requests on one thread never drive the same session at once.
//
// Like turnRegistry, the registry is in-memory and tied to the process
// lifetime. It evicts sessions after an idle TTL. Eviction does not wait for the
// abandoned thread to be looked up again: every get and set also sweeps the
// expired entries of every other thread, at most once per sweepEvery.
//
// The registry holds no ACP connection, so a sweep drops local mappings only: it
// sends no session/close and makes no guarantee about the sidecar's resources, and
// because it only runs when there is traffic, sidecar resources can accumulate in
// opt-in reuse mode. The paths that still hold a connection (a failed prompt) close
// it explicitly.
type sessionRegistry struct {
	mu         sync.RWMutex
	sessions   map[sessionKey]sessionEntry
	locks      map[sessionKey]*turnLock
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
		sessions:   make(map[sessionKey]sessionEntry),
		locks:      make(map[sessionKey]*turnLock),
		ttl:        ttl,
		sweepEvery: sweepEvery,
		now:        now,
		lastSweep:  now(),
	}
}

// callerIdentity returns a stable, non-reversible key for the principal behind
// this chat request, derived only from the header_forwarding captures. That is
// the one source here that names a principal: a captured header identifies
// whoever the proxy in front of the query server says sent the request.
//
// Two sources deliberately do not count. ai.auth admits a request without naming
// who sent it. The propagated bearer token is a credential rather than a
// principal, so its hash would follow the token: every holder of one shared token
// would be the same caller, and a rotated token would look like a new one.
//
// A captured header is an identity only when a proxy sets it and strips any copy
// the client sent; the gateway cannot check that, which is why reuse is an
// operator opt-in (Config.SessionReuse) rather than something this function
// decides. When no header is captured it returns "", and the endpoint reuses
// nothing.
//
// The key is a hash so the registry never holds the header values themselves.
func callerIdentity(ctx context.Context) string {
	hasher := sha256.New()
	wrote := false

	captured := headerforwarding.CapturedFromContext(ctx)
	byName := make(map[string][]string, len(captured))
	for _, c := range captured {
		if c.Header == nil {
			continue
		}
		byName[c.Header.HTTPName] = append(byName[c.Header.HTTPName], c.Values...)
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		// hash.Hash.Write never returns an error.
		_, _ = hasher.Write([]byte(name))
		_, _ = hasher.Write([]byte{0})
		for _, value := range byName[name] {
			_, _ = hasher.Write([]byte(value))
			_, _ = hasher.Write([]byte{0})
		}
		wrote = true
	}

	if !wrote {
		return ""
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// lockTurn blocks until no other turn of the same conversation is running, and
// returns the function that releases it. Turns without a threadId are not
// serialised: they never share a session.
func (r *sessionRegistry) lockTurn(caller, threadID string) func() {
	if threadID == "" {
		return func() {}
	}
	key := sessionKey{caller: caller, threadID: threadID}

	r.mu.Lock()
	lock, ok := r.locks[key]
	if !ok {
		lock = &turnLock{}
		r.locks[key] = lock
	}
	lock.refs++
	r.mu.Unlock()

	lock.mu.Lock()

	return func() {
		lock.mu.Unlock()
		r.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(r.locks, key)
		}
		r.mu.Unlock()
	}
}

// get returns the active ACP session id for the conversation, refreshing its
// idle TTL. Returns "", false if the threadId is empty, not found, or expired.
func (r *sessionRegistry) get(caller, threadID string) (acp.SessionId, bool) {
	if threadID == "" {
		return "", false
	}
	key := sessionKey{caller: caller, threadID: threadID}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.sweepLocked(now)

	entry, ok := r.sessions[key]
	if !ok {
		return "", false
	}
	if now.Sub(entry.lastActive) > r.ttl {
		delete(r.sessions, key)
		return "", false
	}
	entry.lastActive = now
	r.sessions[key] = entry
	return entry.sessionID, true
}

// set records the session id for the conversation with the current timestamp.
func (r *sessionRegistry) set(caller, threadID string, sessionID acp.SessionId) {
	if threadID == "" || sessionID == "" {
		return
	}
	key := sessionKey{caller: caller, threadID: threadID}

	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.sweepLocked(now)
	r.sessions[key] = sessionEntry{
		sessionID:  sessionID,
		lastActive: now,
	}
}

// touch refreshes the idle timer of a conversation after a turn on it completes,
// so a prompt that runs longer than the TTL cannot expire the mapping it is
// using. It does nothing when the thread now maps to a different session, which
// keeps a delayed turn from extending another turn's session.
func (r *sessionRegistry) touch(caller, threadID string, sessionID acp.SessionId) {
	if threadID == "" || sessionID == "" {
		return
	}
	key := sessionKey{caller: caller, threadID: threadID}

	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[key]
	if !ok || entry.sessionID != sessionID {
		return
	}
	entry.lastActive = r.now()
	r.sessions[key] = entry
}

// delete removes the session entry for the conversation.
func (r *sessionRegistry) delete(caller, threadID string) {
	if threadID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessions, sessionKey{caller: caller, threadID: threadID})
}

// deleteIfMatch removes the session entry only when it still maps to sessionID,
// and reports whether it removed anything. A failed turn uses it so a delayed
// failure cannot drop a newer mapping that another turn has already stored, and
// so only the turn that still owns the session closes it.
func (r *sessionRegistry) deleteIfMatch(caller, threadID string, sessionID acp.SessionId) bool {
	if threadID == "" || sessionID == "" {
		return false
	}
	key := sessionKey{caller: caller, threadID: threadID}

	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.sessions[key]
	if !ok || entry.sessionID != sessionID {
		return false
	}
	delete(r.sessions, key)
	return true
}

// sweepLocked drops every entry that has been idle for longer than the TTL. It
// runs at most once per sweepEvery so the cost stays bounded; callers hold r.mu.
func (r *sessionRegistry) sweepLocked(now time.Time) {
	if now.Sub(r.lastSweep) < r.sweepEvery {
		return
	}
	r.lastSweep = now
	for key, entry := range r.sessions {
		if now.Sub(entry.lastActive) <= r.ttl {
			continue
		}
		// A turn is running on this conversation, so the entry is in use: its
		// own success touch refreshes it, and sweeping it here would drop the
		// mapping a long turn is about to keep.
		if _, busy := r.locks[key]; busy {
			continue
		}
		delete(r.sessions, key)
	}
}

// count returns the number of tracked conversations.
func (r *sessionRegistry) count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.sessions)
}
