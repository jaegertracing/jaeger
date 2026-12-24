// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/coder/acp-go-sdk"

	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

const (
	// defaultSessionTTL is the idle time after which a thread's ACP session
	// mapping is dropped when the caller does not configure one.
	defaultSessionTTL = 30 * time.Minute
	// minSweepInterval bounds how often a request pays for a full sweep of the
	// registry, so a burst of turns on other threads cannot turn every request
	// into a map walk.
	minSweepInterval = time.Second
	// maxTurnsPerConversation bounds how many turns of one conversation the
	// gateway holds at once: the running turn plus the requests queued behind
	// it. Every waiter keeps its HTTP handler and parsed request in memory, so
	// an unbounded queue would let one conversation consume gateway capacity.
	// The turn after this many is refused rather than queued.
	maxTurnsPerConversation = 8
)

// errTurnQueueFull reports that a conversation already holds
// maxTurnsPerConversation turns, so the request was refused instead of queued.
var errTurnQueueFull = errors.New("too many turns are queued for this conversation")

// sessionKey identifies one conversation by its opaque principal+tenant identity
// and the AG-UI threadId the browser chose. The threadId alone is client-supplied,
// so keying on it by itself would let one caller resume another caller's session.
type sessionKey struct {
	caller   string
	threadID string
}

type sessionEntry struct {
	sessionID  acp.SessionId
	lastActive time.Time
}

// turnLock serialises turns of one conversation. refs counts the holder and
// waiters; permit is a one-token semaphore so waiters can leave on cancellation.
type turnLock struct {
	permit chan struct{}
	refs   int
}

// sessionRegistry maps a conversation (scoped caller identity + AG-UI threadId) to
// its active ACP sessionId. The scoped caller identity hashes the forwarded
// principal and validated tenant so a session cannot cross storage tenants.
// It serialises turns so two requests on one conversation never drive the same
// ACP session at once.
//
// Like turnRegistry, the registry is in-memory and tied to the process lifetime.
// It evicts sessions after an idle TTL. Every get and set also sweeps expired
// entries of other conversations, at most once per sweepEvery.
//
// The registry holds no ACP connection, so a sweep drops local mappings only.
// It sends no session/close and makes no guarantee about sidecar resources.
// Because it only runs when there is traffic, sidecar resources can accumulate
// in opt-in reuse mode. A failed prompt closes the session it still owns.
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

// sessionIdentity combines the forwarded principal with the validated tenant
// scope. When tenancy is required but absent from the request context, the scope
// is unknown and reuse must be disabled. With tenancy disabled, an empty tenant
// represents the known global storage scope.
func sessionIdentity(ctx context.Context, principal string, tenantRequired bool) (string, bool) {
	if principal == "" {
		return "", false
	}
	tenant := tenancy.GetTenant(ctx)
	if tenantRequired && tenant == "" {
		return "", false
	}
	key := make([]byte, 0, len(principal)+1+len(tenant))
	key = append(key, principal...)
	key = append(key, 0)
	key = append(key, tenant...)
	digest := sha256.Sum256(key)
	return hex.EncodeToString(digest[:]), true
}

// lockTurn serialises turns for a conversation and returns nil if the request
// context is cancelled while waiting. A cancelled waiter drops its reference
// without releasing the current holder's permit. It returns errTurnQueueFull
// when the conversation already holds maxTurnsPerConversation turns, so a burst
// on one thread cannot pin an unbounded number of waiting handlers.
func (r *sessionRegistry) lockTurn(ctx context.Context, caller, threadID string) (func(), error) {
	if threadID == "" {
		return func() {}, nil
	}
	key := sessionKey{caller: caller, threadID: threadID}

	r.mu.Lock()
	lock := r.locks[key]
	if lock == nil {
		lock = &turnLock{permit: make(chan struct{}, 1)}
		lock.permit <- struct{}{}
		r.locks[key] = lock
	}
	if lock.refs >= maxTurnsPerConversation {
		r.mu.Unlock()
		return nil, errTurnQueueFull
	}
	lock.refs++
	r.mu.Unlock()

	select {
	case <-ctx.Done():
		r.releaseTurnRef(key, lock)
		return nil, nil
	case <-lock.permit:
		// If both the permit and cancellation became ready together, select may
		// choose the permit. Return it before leaving so the holder stays intact.
		if ctx.Err() != nil {
			lock.permit <- struct{}{}
			r.releaseTurnRef(key, lock)
			// The caller's own cancellation is not a lock failure: the handler
			// exits without writing a response rather than answering 503.
			return nil, nil //nolint:nilerr // ctx.Err() is the caller's cancellation, not an error to report
		}
	}

	return func() {
		lock.permit <- struct{}{}
		r.releaseTurnRef(key, lock)
	}, nil
}

func (r *sessionRegistry) releaseTurnRef(key sessionKey, lock *turnLock) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lock.refs--
	if lock.refs == 0 {
		delete(r.locks, key)
	}
}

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
