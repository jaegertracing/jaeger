// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package leaderelection

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	lmocks "github.com/jaegertracing/jaeger/internal/distributedlock/mocks"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

var errTestLock = errors.New("lock error")

var _ io.Closer = new(DistributedElectionParticipant)

func TestAcquireLock(t *testing.T) {
	const (
		leaderInterval   = time.Millisecond
		followerInterval = 5 * time.Millisecond
	)
	tests := []struct {
		name             string
		isLeader         bool
		mayHoldLease     bool
		acquiredLock     bool
		err              error
		expectedInterval time.Duration
		expectedIsLeader bool
		expectedMayHold  bool
		expectedError    bool
	}{
		{
			name:             "leader renewal success",
			isLeader:         true,
			mayHoldLease:     true,
			acquiredLock:     true,
			err:              nil,
			expectedInterval: leaderInterval,
			expectedIsLeader: true,
			expectedMayHold:  true,
			expectedError:    false,
		},
		{
			name:             "leader renewal error keeps leader retry interval while clearing IsLeader",
			isLeader:         true,
			mayHoldLease:     true,
			acquiredLock:     false,
			err:              errTestLock,
			expectedInterval: leaderInterval,
			expectedIsLeader: false,
			expectedMayHold:  true,
			expectedError:    true,
		},
		{
			name:             "unconfirmed former leader error keeps leader retry interval",
			isLeader:         false,
			mayHoldLease:     true,
			acquiredLock:     false,
			err:              errTestLock,
			expectedInterval: leaderInterval,
			expectedIsLeader: false,
			expectedMayHold:  true,
			expectedError:    true,
		},
		{
			name:             "leader lost lock switches to follower retry interval",
			isLeader:         true,
			mayHoldLease:     true,
			acquiredLock:     false,
			err:              nil,
			expectedInterval: followerInterval,
			expectedIsLeader: false,
			expectedMayHold:  false,
			expectedError:    false,
		},
		{
			name:             "follower stays follower",
			isLeader:         false,
			mayHoldLease:     false,
			acquiredLock:     false,
			err:              nil,
			expectedInterval: followerInterval,
			expectedIsLeader: false,
			expectedMayHold:  false,
			expectedError:    false,
		},
		{
			name:             "follower acquisition error uses follower retry interval",
			isLeader:         false,
			mayHoldLease:     false,
			acquiredLock:     false,
			err:              errTestLock,
			expectedInterval: followerInterval,
			expectedIsLeader: false,
			expectedMayHold:  false,
			expectedError:    true,
		},
		{
			name:             "follower acquires lock",
			isLeader:         false,
			mayHoldLease:     false,
			acquiredLock:     true,
			err:              nil,
			expectedInterval: leaderInterval,
			expectedIsLeader: true,
			expectedMayHold:  true,
			expectedError:    false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			logger, logBuffer := testutils.NewLogger()
			mockLock := &lmocks.Lock{}
			mockLock.On("Acquire", "sampling_lock", followerInterval).Return(test.acquiredLock, test.err)

			p := &DistributedElectionParticipant{
				ElectionParticipantOptions: ElectionParticipantOptions{
					LeaderLeaseRefreshInterval:   leaderInterval,
					FollowerLeaseRefreshInterval: followerInterval,
					Logger:                       logger,
				},
				lock:         mockLock,
				resourceName: "sampling_lock",
			}

			p.setLeader(test.isLeader)
			p.mayHoldLease.Store(test.mayHoldLease)
			assert.Equal(t, test.expectedInterval, p.acquireLock())
			assert.Equal(t, test.expectedIsLeader, p.IsLeader())
			assert.Equal(t, test.expectedMayHold, p.mayHoldLease.Load())
			match, errMsg := testutils.LogMatcher(1, acquireLockErrMsg, logBuffer.Lines())
			assert.Equal(t, test.expectedError, match, errMsg)
		})
	}
}

func TestRunAcquireLockLoopFollowerOnly(t *testing.T) {
	logger, logBuffer := testutils.NewLogger()
	mockLock := &lmocks.Lock{}
	mockLock.On("Acquire", "sampling_lock", time.Duration(5*time.Millisecond)).Return(false, errTestLock)

	p := NewElectionParticipant(
		mockLock, "sampling_lock", ElectionParticipantOptions{
			LeaderLeaseRefreshInterval:   time.Millisecond,
			FollowerLeaseRefreshInterval: 5 * time.Millisecond,
			Logger:                       logger,
		},
	)

	defer func() {
		require.NoError(t, p.Close())
	}()
	go p.Start()

	expectedErrorMsg := "Failed to acquire lock"
	for range 1000 {
		// match logs specific to acquireLockErrMsg.
		if match, _ := testutils.LogMatcher(2, expectedErrorMsg, logBuffer.Lines()); match {
			break
		}
		time.Sleep(time.Millisecond)
	}
	match, errMsg := testutils.LogMatcher(2, expectedErrorMsg, logBuffer.Lines())
	assert.True(t, match, errMsg)
	assert.False(t, p.IsLeader())
}

type closeTestSetup struct {
	mockLock  *lmocks.Lock
	logger    *zap.Logger
	logBuffer *testutils.Buffer
	p         *DistributedElectionParticipant
}

func newCloseTestSetup(t *testing.T) *closeTestSetup {
	t.Helper()
	const (
		leaderInterval   = time.Millisecond
		followerInterval = 5 * time.Millisecond
	)
	mockLock := lmocks.NewLock(t)
	logger, logBuffer := testutils.NewLogger()
	p := NewElectionParticipant(
		mockLock, "sampling_lock", ElectionParticipantOptions{
			LeaderLeaseRefreshInterval:   leaderInterval,
			FollowerLeaseRefreshInterval: followerInterval,
			Logger:                       logger,
		},
	)
	return &closeTestSetup{
		mockLock:  mockLock,
		logger:    logger,
		logBuffer: logBuffer,
		p:         p,
	}
}

func TestCloseForfeitsLeaderLock(t *testing.T) {
	s := newCloseTestSetup(t)
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil)
	s.mockLock.On("Forfeit", "sampling_lock").Return(true, nil)

	require.NoError(t, s.p.Start())
	require.Eventually(t, s.p.IsLeader, time.Second, time.Millisecond,
		"participant should become leader")

	require.NoError(t, s.p.Close())
	s.mockLock.AssertCalled(t, "Forfeit", "sampling_lock")
}

func TestCloseDoesNotForfeitIfFollower(t *testing.T) {
	s := newCloseTestSetup(t)
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(false, nil)

	require.NoError(t, s.p.Start())
	require.Eventually(t, func() bool {
		return !s.p.IsLeader()
	}, time.Second, time.Millisecond, "participant should remain follower")

	require.NoError(t, s.p.Close())
	s.mockLock.AssertNotCalled(t, "Forfeit", "sampling_lock")
}

func TestCloseForfeitError(t *testing.T) {
	s := newCloseTestSetup(t)
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil)
	s.mockLock.On("Forfeit", "sampling_lock").Return(false, errTestLock)

	require.NoError(t, s.p.Start())
	require.Eventually(t, s.p.IsLeader, time.Second, time.Millisecond,
		"participant should become leader")

	// Close should not return an error even if Forfeit fails.
	require.NoError(t, s.p.Close())
	s.mockLock.AssertCalled(t, "Forfeit", "sampling_lock")

	match, errMsg := testutils.LogMatcher(1, forfeitLockErrMsg, s.logBuffer.Lines())
	assert.True(t, match, errMsg)
}

func TestCloseForfeitNotForfeited(t *testing.T) {
	s := newCloseTestSetup(t)
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil)
	s.mockLock.On("Forfeit", "sampling_lock").Return(false, nil)

	require.NoError(t, s.p.Start())
	require.Eventually(t, s.p.IsLeader, time.Second, time.Millisecond,
		"participant should become leader")

	require.NoError(t, s.p.Close())
	s.mockLock.AssertCalled(t, "Forfeit", "sampling_lock")

	match, errMsg := testutils.LogMatcher(1, forfeitLockWarnMsg, s.logBuffer.Lines())
	assert.True(t, match, errMsg)
}

func TestCloseIsIdempotent(t *testing.T) {
	s := newCloseTestSetup(t)
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil)
	s.mockLock.On("Forfeit", "sampling_lock").Return(true, nil)

	require.NoError(t, s.p.Start())
	require.Eventually(t, s.p.IsLeader, time.Second, time.Millisecond,
		"participant should become leader")

	require.NoError(t, s.p.Close())
	// Second close must not panic.
	require.NoError(t, s.p.Close())
}

func TestCloseConcurrentIsIdempotent(t *testing.T) {
	s := newCloseTestSetup(t)

	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).
		Return(true, nil)

	s.mockLock.On("Forfeit", "sampling_lock").
		Return(true, nil).
		Once()

	require.NoError(t, s.p.Start())

	require.Eventually(
		t, s.p.IsLeader,
		time.Second,
		time.Millisecond,
		"participant should become leader",
	)

	var wg sync.WaitGroup

	wg.Go(func() {
		assert.NoError(t, s.p.Close())
	})

	wg.Go(func() {
		assert.NoError(t, s.p.Close())
	})

	wg.Wait()

	s.mockLock.AssertNumberOfCalls(t, "Forfeit", 1)
}

func TestDistributedElectionParticipantLeadershipTerm(t *testing.T) {
	s := newCloseTestSetup(t)
	fakeNow := time.Unix(1000, 0)
	s.p.now = func() time.Time { return fakeNow }
	s.mockLock.On("Forfeit", "sampling_lock").Return(true, nil)

	// Starts as follower in term 0.
	leader, term := s.p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(0), term)

	// First acquisition moves to (true, 1).
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil).Twice()
	assert.Equal(t, time.Millisecond, s.p.acquireLock())
	leader, term = s.p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Steady retention keeps term at 1.
	assert.Equal(t, time.Millisecond, s.p.acquireLock())
	leader, term = s.p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Sub-interval loss and reacquisition bumps term 1 -> 2 before next consumer read.
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(false, nil).Once()
	assert.Equal(t, 5*time.Millisecond, s.p.acquireLock())
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil).Once()
	assert.Equal(t, time.Millisecond, s.p.acquireLock())
	leader, term = s.p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(2), term)

	// Acquisition error clears confirmed leadership while keeping leader retry interval
	// via mayHoldLease; subsequent recovery enters term 3.
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(false, errTestLock).Once()
	assert.Equal(t, time.Millisecond, s.p.acquireLock())
	leader, term = s.p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(2), term)
	require.True(t, s.p.mayHoldLease.Load())

	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(true, nil).Once()
	assert.Equal(t, time.Millisecond, s.p.acquireLock())
	leader, term = s.p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(3), term)

	// Concurrent reads and writes remain atomic and monotonic.
	done := make(chan struct{})
	var readerWG sync.WaitGroup
	readerWG.Go(func() {
		var maxTerm uint64
		for {
			select {
			case <-done:
				return
			default:
				isL, curTerm := s.p.Leadership()
				if isL {
					assert.Positive(t, curTerm)
				}
				assert.GreaterOrEqual(t, curTerm, maxTerm)
				maxTerm = curTerm
			}
		}
	})
	for i := range 50 {
		s.p.setLeader(i%2 == 0)
	}
	close(done)
	readerWG.Wait()

	// Ensure Close resets leader bit while preserving monotonic term.
	s.p.setLeader(true)
	_, beforeCloseTerm := s.p.Leadership()
	require.NoError(t, s.p.Close())
	leader, term = s.p.Leadership()
	require.False(t, leader)
	assert.Equal(t, beforeCloseTerm, term)
}

func TestCloseForfeitsAfterRenewalError(t *testing.T) {
	s := newCloseTestSetup(t)
	var failRenewal atomic.Bool
	s.mockLock.EXPECT().
		Acquire("sampling_lock", 5*time.Millisecond).
		RunAndReturn(func(string, time.Duration) (bool, error) {
			if failRenewal.Load() {
				return false, errTestLock
			}
			return true, nil
		})
	s.mockLock.On("Forfeit", "sampling_lock").Return(true, nil).Once()

	require.NoError(t, s.p.Start())
	require.Eventually(t, s.p.IsLeader, time.Second, time.Millisecond,
		"participant should acquire leadership before renewal failure")

	failRenewal.Store(true)
	require.Eventually(t, func() bool {
		return !s.p.IsLeader()
	}, time.Second, time.Millisecond, "renewal error must clear confirmed leadership")

	require.NoError(t, s.p.Close())
	s.mockLock.AssertNumberOfCalls(t, "Forfeit", 1)
}

func TestCloseDoesNotForfeitAfterFollowerAcquisitionError(t *testing.T) {
	s := newCloseTestSetup(t)
	s.mockLock.On("Acquire", "sampling_lock", 5*time.Millisecond).Return(false, errTestLock)

	require.NoError(t, s.p.Start())
	require.Eventually(t, func() bool {
		match, _ := testutils.LogMatcher(1, acquireLockErrMsg, s.logBuffer.Lines())
		return match
	}, time.Second, time.Millisecond, "follower should observe acquisition error")
	assert.False(t, s.p.IsLeader())

	require.NoError(t, s.p.Close())
	s.mockLock.AssertNotCalled(t, "Forfeit", "sampling_lock")
}

func TestDistributedElectionParticipantLeaseTTLGapAdvancesTerm(t *testing.T) {
	const (
		leaderInterval   = 5 * time.Second
		followerInterval = 60 * time.Second
	)
	var currentUnixNano atomic.Int64
	currentUnixNano.Store(time.Unix(1000, 0).UnixNano())
	advanceTime := func(d time.Duration) {
		currentUnixNano.Add(int64(d))
	}

	mockLock := lmocks.NewLock(t)
	logger, _ := testutils.NewLogger()
	p := NewElectionParticipant(
		mockLock, "sampling_lock", ElectionParticipantOptions{
			LeaderLeaseRefreshInterval:   leaderInterval,
			FollowerLeaseRefreshInterval: followerInterval,
			Logger:                       logger,
		},
	)
	p.now = func() time.Time {
		return time.Unix(0, currentUnixNano.Load())
	}

	// First successful acquisition establishes term 1.
	mockLock.On("Acquire", "sampling_lock", followerInterval).Return(true, nil).Times(3)
	mockLock.On("Forfeit", "sampling_lock").Return(true, nil).Once()
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term := p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Ordinary renewal within the TTL preserves term 1.
	advanceTime(leaderInterval)
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Renewal just inside the effective TTL boundary (60s - 1s margin = 59s) preserves term 1.
	advanceTime(followerInterval - time.Second - time.Millisecond)
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Once local lease age reaches the effective TTL (59s) before the next Acquire completes,
	// Leadership() reports not-leader while preserving the current term and mayHoldLease.
	advanceTime(followerInterval - time.Second)
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(1), term)
	require.True(t, p.mayHoldLease.Load())

	// After that stall, a successful Acquire advances the term atomically to 2 without
	// passing through a transient false transition on the state update itself.
	mockLock.On("Acquire", "sampling_lock", followerInterval).Return(true, nil).Once()
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(2), term)

	// Cover a cumulative gap exceeding the effective TTL when a slow Acquire finishes within it.
	advanceTime(leaderInterval)
	mockLock.EXPECT().
		Acquire("sampling_lock", followerInterval).
		RunAndReturn(func(string, time.Duration) (bool, error) {
			advanceTime(followerInterval - time.Second - leaderInterval + time.Second)
			return true, nil
		}).
		Once()
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(3), term)

	// If a single Acquire RPC itself spans >= effectiveTTL, term advances safely to 4, while
	// Leadership() conservatively reports false until a timely renewal completes.
	mockLock.EXPECT().
		Acquire("sampling_lock", followerInterval).
		RunAndReturn(func(string, time.Duration) (bool, error) {
			advanceTime(followerInterval)
			return true, nil
		}).
		Once()
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(4), term)
	require.True(t, p.mayHoldLease.Load())

	mockLock.On("Acquire", "sampling_lock", followerInterval).Return(true, nil).Once()
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(5), term)

	// Verify concurrent readers never observe transient false state across updateLeadership(true, true).
	stopReaders := make(chan struct{})
	var sawFalse atomic.Bool
	var readerWG sync.WaitGroup
	readerWG.Go(func() {
		for {
			select {
			case <-stopReaders:
				return
			default:
				if isLeader, _ := p.Leadership(); !isLeader {
					sawFalse.Store(true)
				}
			}
		}
	})
	for range 20 {
		p.updateLeadership(true, true)
	}
	close(stopReaders)
	readerWG.Wait()
	assert.False(t, sawFalse.Load(), "advancing term directly on leader must never expose transient false leadership")

	require.NoError(t, p.Close())
	mockLock.AssertCalled(t, "Forfeit", "sampling_lock")
}

func TestDistributedElectionParticipantFractionalLeaseTTLGapAdvancesTerm(t *testing.T) {
	const (
		leaderInterval   = time.Second
		followerInterval = 5500 * time.Millisecond
	)
	var currentUnixNano atomic.Int64
	currentUnixNano.Store(time.Unix(1000, 0).UnixNano())
	advanceTime := func(d time.Duration) {
		currentUnixNano.Add(int64(d))
	}

	mockLock := lmocks.NewLock(t)
	logger, _ := testutils.NewLogger()
	p := NewElectionParticipant(
		mockLock, "sampling_lock", ElectionParticipantOptions{
			LeaderLeaseRefreshInterval:   leaderInterval,
			FollowerLeaseRefreshInterval: followerInterval,
			Logger:                       logger,
		},
	)
	p.now = func() time.Time {
		return time.Unix(0, currentUnixNano.Load())
	}

	// Preserve original fractional TTL (5500ms) when calling lock.Acquire;
	// effectiveLeaseTTL is 4s (5s truncated - 1s Cassandra whole-second expiry margin).
	mockLock.On("Acquire", "sampling_lock", followerInterval).Return(true, nil).Times(3)
	mockLock.On("Forfeit", "sampling_lock").Return(true, nil).Once()

	// First acquisition establishes term 1.
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term := p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Renewal strictly below the 4s effective TTL preserves term 1.
	advanceTime(4*time.Second - time.Millisecond)
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Gap of 4.2s is below raw 5.5s and truncated 5s, but exceeds the 4s effective TTL
	// covering Cassandra whole-second rounding: Leadership() reports not-leader before the next
	// Acquire completes, while preserving mayHoldLease so Close() still forfeits and next Acquire bumps term.
	advanceTime(4200 * time.Millisecond)
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(1), term)
	require.True(t, p.mayHoldLease.Load())

	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(2), term)

	// Close() still forfeits after the lease expires locally before the next Acquire.
	advanceTime(4200 * time.Millisecond)
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(2), term)
	require.True(t, p.mayHoldLease.Load())

	require.NoError(t, p.Close())
	mockLock.AssertCalled(t, "Forfeit", "sampling_lock")

	// Also verify a 1.5s interval (truncated == 1s): clamping to 1s preserves local expiry at 1s
	// (rather than disabling it at 0), though it cannot guarantee catching sub-second Cassandra
	// whole-second rounding (e.g. a write at .9s expiring after ~100ms still sees true at 200ms).
	shortLock := lmocks.NewLock(t)
	shortParticipant := NewElectionParticipant(
		shortLock, "sampling_lock", ElectionParticipantOptions{
			LeaderLeaseRefreshInterval:   200 * time.Millisecond,
			FollowerLeaseRefreshInterval: 1500 * time.Millisecond,
			Logger:                       logger,
		},
	)
	shortParticipant.now = func() time.Time {
		return time.Unix(0, currentUnixNano.Load())
	}
	shortLock.On("Acquire", "sampling_lock", 1500*time.Millisecond).Return(true, nil).Once()
	shortLock.On("Forfeit", "sampling_lock").Return(true, nil).Once()
	assert.Equal(t, 200*time.Millisecond, shortParticipant.acquireLock())
	advanceTime(200 * time.Millisecond)
	leader, term = shortParticipant.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)
	advanceTime(800 * time.Millisecond)
	leader, term = shortParticipant.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(1), term)
	require.NoError(t, shortParticipant.Close())
	shortLock.AssertCalled(t, "Forfeit", "sampling_lock")
}

func TestDistributedElectionParticipantCassandraWholeSecondEarlyExpiry(t *testing.T) {
	const (
		leaderInterval   = 5 * time.Second
		followerInterval = 60 * time.Second
	)
	// Start near the end of Unix second 100 (100.900s): Cassandra stores
	// localDeletionTime = floor(100.900s) + 60 = 160, expiring at 160.000s (59.100s elapsed),
	// 900ms earlier than acquireStart + 60s (160.900s).
	var currentUnixNano atomic.Int64
	currentUnixNano.Store(time.Unix(100, int64(900*time.Millisecond)).UnixNano())
	setTime := func(sec int64, sub time.Duration) {
		currentUnixNano.Store(time.Unix(sec, int64(sub)).UnixNano())
	}

	mockLock := lmocks.NewLock(t)
	logger, _ := testutils.NewLogger()
	p := NewElectionParticipant(
		mockLock, "sampling_lock", ElectionParticipantOptions{
			LeaderLeaseRefreshInterval:   leaderInterval,
			FollowerLeaseRefreshInterval: followerInterval,
			Logger:                       logger,
		},
	)
	p.now = func() time.Time {
		return time.Unix(0, currentUnixNano.Load())
	}

	mockLock.On("Acquire", "sampling_lock", followerInterval).Return(true, nil).Twice()
	mockLock.On("Forfeit", "sampling_lock").Return(true, nil).Once()

	// Initial acquisition at 100.900s establishes term 1.
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term := p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// At 158.900s (58.000s elapsed, Cassandra still live with 158 < 160), leadership stays valid.
	setTime(158, 900*time.Millisecond)
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// At 160.000s (59.100s elapsed < 60s raw TTL), Cassandra's whole-second clock reaches
	// localDeletionTime (160 < 160 is false). With the 1s safety margin (59s effective TTL),
	// Leadership() already reports not-leader while preserving term 1 and mayHoldLease.
	setTime(160, 0)
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(1), term)
	require.True(t, p.mayHoldLease.Load())

	// Subsequent acquisition at 160.100s (59.200s < 60s raw TTL) advances term 1 -> 2.
	setTime(160, 100*time.Millisecond)
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(2), term)

	require.NoError(t, p.Close())
	mockLock.AssertCalled(t, "Forfeit", "sampling_lock")
}

func TestEffectiveLeaseTTL(t *testing.T) {
	tests := []struct {
		name     string
		input    time.Duration
		expected time.Duration
	}{
		{name: "zero", input: 0, expected: 0},
		{name: "sub-second", input: 500 * time.Millisecond, expected: 500 * time.Millisecond},
		{name: "one second clamp", input: time.Second, expected: time.Second},
		{name: "1.5s clamp", input: 1500 * time.Millisecond, expected: time.Second},
		{name: "2s boundary", input: 2 * time.Second, expected: time.Second},
		{name: "2.5s truncates and subtracts 1s", input: 2500 * time.Millisecond, expected: time.Second},
		{name: "5.5s truncates and subtracts 1s", input: 5500 * time.Millisecond, expected: 4 * time.Second},
		{name: "10s", input: 10 * time.Second, expected: 9 * time.Second},
		{name: "60s default", input: 60 * time.Second, expected: 59 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, EffectiveLeaseTTL(tt.input))
		})
	}
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
