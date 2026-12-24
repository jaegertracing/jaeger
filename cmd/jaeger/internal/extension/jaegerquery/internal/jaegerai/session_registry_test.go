// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package jaegerai

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/auth/bearertoken"
	"github.com/jaegertracing/jaeger/internal/headerforwarding"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// fakeClock is a hand-driven clock so expiry tests never depend on how long the
// test goroutine takes to reach the next line. It is safe for concurrent use,
// because a prompt gate may advance it while a handler reads it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newClockControlledRegistry returns a registry whose expiry is driven by the
// returned clock instead of wall-clock time.
func newClockControlledRegistry(ttl time.Duration) (*sessionRegistry, *fakeClock) {
	clock := newFakeClock()
	reg := newSessionRegistry(ttl)
	reg.now = clock.now
	reg.lastSweep = clock.now()
	return reg, clock
}

func TestSessionRegistrySweepIntervalHasOneSecondMinimum(t *testing.T) {
	reg := newSessionRegistry(time.Nanosecond)
	assert.Equal(t, minSweepInterval, reg.sweepEvery,
		"the sweep interval must not shrink below the one-second minimum")
}

// lockTurnForTest takes the conversation lock with no deadline and fails the
// test when admission is refused.
func lockTurnForTest(t *testing.T, reg *sessionRegistry, caller, threadID string) func() {
	t.Helper()
	unlock, err := reg.lockTurn(context.Background(), caller, threadID)
	require.NoError(t, err)
	return unlock
}

func TestSessionRegistry_BasicLifecycle(t *testing.T) {
	reg := newSessionRegistry(5 * time.Minute)
	assert.Equal(t, 0, reg.count())

	// Empty lookups
	sid, ok := reg.get("", "")
	assert.False(t, ok)
	assert.Empty(t, sid)

	sid, ok = reg.get("", "non-existent")
	assert.False(t, ok)
	assert.Empty(t, sid)

	// Set and get
	reg.set("", "thread-1", acp.SessionId("sess-1"))
	assert.Equal(t, 1, reg.count())

	sid, ok = reg.get("", "thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-1"), sid)

	// Update existing
	reg.set("", "thread-1", acp.SessionId("sess-2"))
	sid, ok = reg.get("", "thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-2"), sid)

	// Delete
	reg.delete("", "thread-1")
	assert.Equal(t, 0, reg.count())
	sid, ok = reg.get("", "thread-1")
	assert.False(t, ok)
	assert.Empty(t, sid)

	// Empty set / delete no-ops
	reg.set("", "", acp.SessionId("sess-x"))
	reg.set("", "thread-x", "")
	assert.Equal(t, 0, reg.count())
	reg.delete("", "")
}

// One caller must never pick up another caller's session by presenting the same
// thread id.
func TestSessionRegistry_SessionsAreScopedToCaller(t *testing.T) {
	reg := newSessionRegistry(time.Minute)

	reg.set("caller-a", "thread-1", acp.SessionId("sess-a"))

	sid, ok := reg.get("caller-b", "thread-1")
	assert.False(t, ok, "another caller must not see this thread's session")
	assert.Empty(t, sid)

	// Caller B's turn stores its own session without disturbing caller A's.
	reg.set("caller-b", "thread-1", acp.SessionId("sess-b"))
	assert.Equal(t, 2, reg.count())

	sid, ok = reg.get("caller-a", "thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-a"), sid)

	sid, ok = reg.get("caller-b", "thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-b"), sid)

	// A failure in one caller's turn cannot delete the other's mapping.
	assert.True(t, reg.deleteIfMatch("caller-b", "thread-1", acp.SessionId("sess-b")))
	assert.False(t, reg.deleteIfMatch("caller-b", "thread-1", acp.SessionId("sess-a")))
	sid, ok = reg.get("caller-a", "thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-a"), sid)
}

func TestSessionRegistry_TTLExpiration(t *testing.T) {
	ttl := 10 * time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("", "thread-short", acp.SessionId("sess-short"))
	sid, ok := reg.get("", "thread-short")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-short"), sid)

	// Still inside the TTL: the entry is served.
	clock.advance(ttl)
	sid, ok = reg.get("", "thread-short")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-short"), sid)

	// Past the TTL with no refresh in between. Model a recent unrelated sweep,
	// so this lookup itself must drop the expired mapping.
	clock.advance(ttl + time.Millisecond)
	reg.lastSweep = clock.now()
	sid, ok = reg.get("", "thread-short")
	assert.False(t, ok)
	assert.Empty(t, sid)
	assert.Equal(t, 0, reg.count())
}

// An abandoned thread must not survive because nobody asks for it again: the
// next turn on any other thread sweeps it.
func TestSessionRegistry_SweepsAbandonedThreadsOnOtherTraffic(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("", "abandoned-1", acp.SessionId("sess-1"))
	reg.set("", "abandoned-2", acp.SessionId("sess-2"))
	assert.Equal(t, 2, reg.count())

	clock.advance(2 * ttl)

	// A different thread arrives; its set must sweep the idle entries.
	reg.set("", "fresh", acp.SessionId("sess-3"))
	assert.Equal(t, 1, reg.count(), "abandoned mappings are evicted without being looked up")

	sid, ok := reg.get("", "abandoned-1")
	assert.False(t, ok)
	assert.Empty(t, sid)
}

func TestSessionRegistry_GetSweepsOtherThreads(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("", "abandoned", acp.SessionId("sess-1"))
	clock.advance(2 * ttl)

	// A miss on an unrelated thread still evicts the expired entry.
	sid, ok := reg.get("", "never-seen")
	assert.False(t, ok)
	assert.Empty(t, sid)
	assert.Equal(t, 0, reg.count())
}

// The sweep is throttled, so a burst of turns does not walk the map each time.
func TestSessionRegistry_SweepIsThrottled(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)
	// Widen the interval so the throttle is observable in a unit test: with the
	// production interval the entry cannot expire before the next sweep is due.
	reg.sweepEvery = 10 * ttl

	reg.set("", "expired", acp.SessionId("sess-1"))
	clock.advance(ttl + time.Millisecond)

	// Inside the sweep interval nothing is swept, even though the entry is idle.
	reg.set("", "fresh", acp.SessionId("sess-2"))
	assert.Equal(t, 2, reg.count(), "the sweep must not run inside its interval")

	// Past the interval, the next set sweeps the expired entry.
	clock.advance(10 * ttl)
	reg.set("", "fresh-2", acp.SessionId("sess-3"))
	assert.Equal(t, 1, reg.count(), "past the interval the sweep removes the expired entry")
}

// A conversation with a turn in flight must not be swept by traffic on other
// threads: its own success touch refreshes it when the turn ends.
func TestSessionRegistry_SweepSparesAnActiveConversation(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("", "busy", acp.SessionId("sess-busy"))
	unlock := lockTurnForTest(t, reg, "", "busy")

	clock.advance(2 * ttl)
	reg.set("", "other", acp.SessionId("sess-other"))
	assert.Equal(t, 2, reg.count(), "a conversation with a turn in flight must not be swept")

	// Once the turn is over, ordinary traffic sweeps it.
	unlock()
	clock.advance(ttl/2 + time.Millisecond)
	reg.set("", "third", acp.SessionId("sess-3"))
	assert.Equal(t, 2, reg.count(), "the idle conversation is swept once no turn holds it")
	if _, ok := reg.get("", "busy"); ok {
		t.Fatal("an idle conversation must be swept once no turn holds it")
	}
}

func TestSessionRegistry_TouchKeepsSessionAlive(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("", "thread", acp.SessionId("sess-1"))
	clock.advance(ttl)

	// A turn that ran for a whole TTL refreshes the mapping when it finishes.
	reg.touch("", "thread", acp.SessionId("sess-1"))
	clock.advance(ttl - time.Millisecond)

	sid, ok := reg.get("", "thread")
	assert.True(t, ok, "a finished prompt must keep its session inside the TTL")
	assert.Equal(t, acp.SessionId("sess-1"), sid)
}

func TestSessionRegistry_TouchIgnoresEmptyIdentifiers(t *testing.T) {
	reg := newSessionRegistry(time.Minute)
	reg.set("caller-a", "thread-1", acp.SessionId("sess-1"))

	reg.touch("caller-a", "", acp.SessionId("sess-1"))
	reg.touch("caller-a", "thread-1", "")

	assert.Equal(t, 1, reg.count(), "empty identifiers must leave the existing mapping unchanged")
	sid, ok := reg.get("caller-a", "thread-1")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-1"), sid)
}

func TestSessionRegistry_TouchIgnoresForeignSession(t *testing.T) {
	ttl := time.Minute
	reg, clock := newClockControlledRegistry(ttl)

	reg.set("", "thread", acp.SessionId("sess-1"))
	clock.advance(ttl)

	// A delayed turn for a session that no longer owns the thread must not
	// extend the current mapping.
	reg.touch("", "thread", acp.SessionId("sess-other"))
	clock.advance(time.Millisecond)

	sid, ok := reg.get("", "thread")
	assert.False(t, ok, "a foreign touch must not refresh the mapping")
	assert.Empty(t, sid)
}

func TestSessionRegistry_DeleteIfMatch(t *testing.T) {
	reg, _ := newClockControlledRegistry(time.Minute)

	reg.set("", "thread", acp.SessionId("sess-1"))

	// A delayed failure for an older session must leave the current one alone.
	assert.False(t, reg.deleteIfMatch("", "thread", acp.SessionId("sess-0")))
	assert.Equal(t, 1, reg.count())

	sid, ok := reg.get("", "thread")
	assert.True(t, ok)
	assert.Equal(t, acp.SessionId("sess-1"), sid)

	// The owning session's failure drops it.
	assert.True(t, reg.deleteIfMatch("", "thread", acp.SessionId("sess-1")))
	assert.Equal(t, 0, reg.count())

	// No-ops.
	assert.False(t, reg.deleteIfMatch("", "", acp.SessionId("sess-1")))
	assert.False(t, reg.deleteIfMatch("", "thread", ""))
	assert.Equal(t, 0, reg.count())
}

// Turns of one conversation are serialised, and turns of different
// conversations are not.
func TestSessionRegistry_LockTurnSerialisesOneConversation(t *testing.T) {
	reg := newSessionRegistry(time.Minute)

	var inCritical, peak int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			unlock, err := reg.lockTurn(context.Background(), "caller-a", "thread-1")
			if err != nil {
				t.Errorf("lockTurn: %v", err)
				return
			}
			defer unlock()
			mu.Lock()
			inCritical++
			if inCritical > peak {
				peak = inCritical
			}
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			inCritical--
			mu.Unlock()
		})
	}
	wg.Wait()
	assert.Equal(t, 1, peak, "two turns of one conversation must never overlap")

	// Different conversations run in parallel: the second lock is taken while
	// the first is held.
	unlockA := lockTurnForTest(t, reg, "caller-a", "thread-1")
	done := make(chan struct{})
	go func() {
		unlockB, err := reg.lockTurn(context.Background(), "caller-b", "thread-1")
		if err != nil {
			t.Errorf("lockTurn: %v", err)
			close(done)
			return
		}
		unlockB()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a turn on another conversation was blocked")
	}
	unlockA()
}

// An empty thread id has no shared session to protect, so it never blocks.
func TestSessionRegistry_LockTurnIgnoresEmptyThread(t *testing.T) {
	reg := newSessionRegistry(time.Minute)
	unlock := lockTurnForTest(t, reg, "caller-a", "")
	done := make(chan struct{})
	go func() {
		unlock, err := reg.lockTurn(context.Background(), "caller-a", "")
		if err != nil {
			t.Errorf("lockTurn: %v", err)
		} else {
			unlock()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a turn without a thread id must not block")
	}
	unlock()
}

// The lock table is not a leak: entries disappear once nobody holds them.
func TestSessionRegistry_LockTurnReleasesEntries(t *testing.T) {
	reg := newSessionRegistry(time.Minute)
	unlock := lockTurnForTest(t, reg, "caller-a", "thread-1")
	unlock()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	assert.Empty(t, reg.locks)
}

func TestSessionIdentityIncludesValidatedTenant(t *testing.T) {
	principalCtx := headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: &headerforwarding.ForwardedHeader{HTTPName: "X-User"}, Values: []string{"alice"}},
	})
	principal := callerIdentity(principalCtx)
	require.NotEmpty(t, principal)

	tenantA := tenancy.WithTenant(principalCtx, "tenant-a")
	tenantAAgain := tenancy.WithTenant(principalCtx, "tenant-a")
	tenantB := tenancy.WithTenant(principalCtx, "tenant-b")
	identityA, ok := sessionIdentity(tenantA, principal, true)
	require.True(t, ok)
	identityAAgain, ok := sessionIdentity(tenantAAgain, principal, true)
	require.True(t, ok)
	identityB, ok := sessionIdentity(tenantB, principal, true)
	require.True(t, ok)
	assert.Equal(t, identityA, identityAAgain, "same principal and tenant should key identically")
	assert.NotEqual(t, identityA, identityB, "a tenant change must produce a different session identity")

	if _, ok := sessionIdentity(principalCtx, principal, true); ok {
		t.Fatal("missing required tenant must make session scope unknown")
	}
	global, ok := sessionIdentity(principalCtx, principal, false)
	require.True(t, ok, "with tenancy disabled, the empty tenant is the known global scope")
	assert.NotEqual(t, identityA, global)
}

// cancelAfterPermitCheckContext makes cancellation land after lockTurn takes
// the permit but before it checks ctx.Err. This exercises the branch that must
// put the permit back rather than accidentally unlocking the current holder.
type cancelAfterPermitCheckContext struct {
	context.Context
	errCheckStarted  chan struct{}
	continueErrCheck chan struct{}
	startedOnce      sync.Once
}

func (c *cancelAfterPermitCheckContext) Err() error {
	c.startedOnce.Do(func() {
		close(c.errCheckStarted)
		<-c.continueErrCheck
	})
	return c.Context.Err()
}

func TestSessionRegistryCancelledAfterPermitAcquisitionReturnsPermit(t *testing.T) {
	reg := newSessionRegistry(time.Minute)
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &cancelAfterPermitCheckContext{
		Context:          baseCtx,
		errCheckStarted:  make(chan struct{}),
		continueErrCheck: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseErrCheck := func() {
		releaseOnce.Do(func() { close(ctx.continueErrCheck) })
	}
	defer releaseErrCheck()

	result := make(chan func(), 1)
	go func() {
		unlock, err := reg.lockTurn(ctx, "caller-a", "thread-race")
		if err != nil {
			t.Errorf("lockTurn: %v", err)
		}
		result <- unlock
	}()
	select {
	case <-ctx.errCheckStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("lock acquisition did not reach its cancellation check")
	}

	// Queue a second turn on the same conversation while the first still holds
	// the permit. The cancelled request has to hand that permit back: a fresh
	// lock would hand out a new permit, but this waiter is already queued on the
	// existing one and would wait forever without the return.
	key := sessionKey{caller: "caller-a", threadID: "thread-race"}
	waiterResult := make(chan func(), 1)
	go func() {
		unlock, err := reg.lockTurn(context.Background(), "caller-a", "thread-race")
		if err != nil {
			t.Errorf("lockTurn: %v", err)
		}
		waiterResult <- unlock
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		reg.mu.RLock()
		lock := reg.locks[key]
		refs := 0
		if lock != nil {
			refs = lock.refs
		}
		reg.mu.RUnlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			releaseErrCheck()
			t.Fatal("the second waiter did not join the conversation lock")
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	releaseErrCheck()
	select {
	case unlock := <-result:
		assert.Nil(t, unlock, "a cancellation racing with acquisition must not enter ACP work")
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation check did not return")
	}

	select {
	case waiterUnlock := <-waiterResult:
		require.NotNil(t, waiterUnlock, "the queued waiter must be handed the permit")
		waiterUnlock()
	case <-time.After(2 * time.Second):
		t.Fatal("the queued waiter never received the permit the cancelled request must return")
	}

	reg.mu.RLock()
	_, lockRemains := reg.locks[key]
	reg.mu.RUnlock()
	assert.False(t, lockRemains, "the cancelled waiter must drop its reference")

	unlock := lockTurnForTest(t, reg, "caller-a", "thread-race")
	require.NotNil(t, unlock, "the permit must be available to the next turn")
	unlock()
}

// A conversation at its limit refuses the next turn instead of queueing it, so a
// burst on one thread cannot pin unbounded handler state.
func TestSessionRegistry_RefusesTurnAboveQueueLimit(t *testing.T) {
	reg := newSessionRegistry(time.Minute)
	key := sessionKey{caller: "caller-a", threadID: "thread-full"}

	holderUnlock := lockTurnForTest(t, reg, "caller-a", "thread-full")
	var releaseOnce sync.Once
	releaseHolder := func() { releaseOnce.Do(holderUnlock) }
	// Every waiter waits with this context, so cleanup can always join them:
	// release the holder, cancel the waiters, then wait for them to return.
	waiterCtx, cancelWaiters := context.WithCancel(context.Background())

	var wg sync.WaitGroup
	t.Cleanup(func() {
		releaseHolder()
		cancelWaiters()
		wg.Wait()
	})

	for range maxTurnsPerConversation - 1 {
		wg.Go(func() {
			unlock, err := reg.lockTurn(waiterCtx, "caller-a", "thread-full")
			if err != nil {
				t.Errorf("waiter admission: %v", err)
				return
			}
			if unlock != nil {
				unlock()
			}
		})
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		reg.mu.RLock()
		refs := 0
		if lock := reg.locks[key]; lock != nil {
			refs = lock.refs
		}
		reg.mu.RUnlock()
		if refs == maxTurnsPerConversation {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue reached %d turns, want %d", refs, maxTurnsPerConversation)
		}
		time.Sleep(time.Millisecond)
	}

	refusedCtx, cancelRefused := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancelRefused()
	unlock, err := reg.lockTurn(refusedCtx, "caller-a", "thread-full")
	require.ErrorIs(t, err, errTurnQueueFull, "a conversation at its limit must refuse another turn")
	assert.Nil(t, unlock, "a refused turn must not hold the lock")

	releaseHolder()
	wg.Wait()

	reg.mu.RLock()
	remaining := len(reg.locks)
	reg.mu.RUnlock()
	assert.Zero(t, remaining, "the lock table must drain once the turns finish")
}

func TestSessionRegistry_CancelledWaiterLeavesHolderLocked(t *testing.T) {
	reg := newSessionRegistry(time.Minute)
	holderUnlock := lockTurnForTest(t, reg, "caller-a", "thread-1")
	key := sessionKey{caller: "caller-a", threadID: "thread-1"}

	ctx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan struct{})
	go func() {
		unlock, err := reg.lockTurn(ctx, "caller-a", "thread-1")
		if err != nil {
			t.Errorf("lockTurn: %v", err)
		}
		if unlock != nil {
			unlock()
		}
		close(waiterDone)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		reg.mu.RLock()
		lock := reg.locks[key]
		refs := 0
		if lock != nil {
			refs = lock.refs
		}
		reg.mu.RUnlock()
		if refs == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			holderUnlock()
			t.Fatal("waiter did not join the conversation lock")
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case <-waiterDone:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not return while the holder was still active")
	}

	reg.mu.RLock()
	lock := reg.locks[key]
	refs := 0
	if lock != nil {
		refs = lock.refs
	}
	reg.mu.RUnlock()
	assert.Equal(t, 1, refs, "the cancelled waiter must drop only its own reference")

	holderUnlock()
	reg.mu.RLock()
	locks := len(reg.locks)
	reg.mu.RUnlock()
	assert.Zero(t, locks, "the lock entry should be removed after the holder releases it")
}

func TestCallerIdentity(t *testing.T) {
	// Nothing captured: no principal, so nothing to reuse a session for.
	assert.Empty(t, callerIdentity(context.Background()))

	// A bearer token is a credential, not a principal: on its own it identifies
	// nobody, so two holders of different tokens are both unidentified.
	assert.Empty(t, callerIdentity(bearertoken.ContextWithBearerToken(context.Background(), "token-a")))
	assert.Empty(t, callerIdentity(bearertoken.ContextWithBearerToken(context.Background(), "token-b")))

	header := &headerforwarding.ForwardedHeader{HTTPName: "X-User"}
	alice := headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: header, Values: []string{"alice"}},
	})
	bob := headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: header, Values: []string{"bob"}},
	})
	require.NotEmpty(t, callerIdentity(alice))
	assert.NotEqual(t, callerIdentity(alice), callerIdentity(bob), "different callers must key differently")
	aliceAgain := headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: header, Values: []string{"alice"}},
	})
	assert.Equal(t, callerIdentity(alice), callerIdentity(aliceAgain), "the key is stable across requests")
	assert.NotContains(t, callerIdentity(alice), "alice", "the key never carries the header value")
	withNilHeader := headerforwarding.ContextWithCaptured(context.Background(), []headerforwarding.CapturedHeader{
		{Header: nil, Values: []string{"ignored"}},
		{Header: header, Values: []string{"alice"}},
	})
	assert.Equal(t, callerIdentity(alice), callerIdentity(withNilHeader),
		"a malformed capture with no header must be ignored")

	// A bearer token alongside a captured header does not change the key: the
	// principal is the header, and the token may be rotated at any time.
	withToken := headerforwarding.ContextWithCaptured(
		bearertoken.ContextWithBearerToken(context.Background(), "token-a"),
		[]headerforwarding.CapturedHeader{{Header: header, Values: []string{"alice"}}},
	)
	assert.Equal(t, callerIdentity(alice), callerIdentity(withToken))
}
