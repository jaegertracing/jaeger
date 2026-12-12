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

	// Renewal just inside the TTL boundary also preserves term 1.
	advanceTime(followerInterval - time.Millisecond)
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Once local lease age reaches the effective TTL before the next Acquire completes,
	// Leadership() reports not-leader while preserving the current term and mayHoldLease.
	advanceTime(followerInterval + time.Second)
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

	// Cover a cumulative gap exceeding the TTL when a slow Acquire finishes within TTL.
	advanceTime(leaderInterval)
	mockLock.EXPECT().
		Acquire("sampling_lock", followerInterval).
		RunAndReturn(func(string, time.Duration) (bool, error) {
			advanceTime(followerInterval - leaderInterval + time.Second)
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

	// Preserve original fractional TTL when calling lock.Acquire.
	mockLock.On("Acquire", "sampling_lock", followerInterval).Return(true, nil).Times(3)
	mockLock.On("Forfeit", "sampling_lock").Return(true, nil).Once()

	// First acquisition establishes term 1.
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term := p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Renewal strictly below the truncated 5s effective TTL preserves term 1.
	advanceTime(5*time.Second - time.Millisecond)
	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(1), term)

	// Gap of 5.2s is below raw 5.5s but exceeds Cassandra's truncated 5s TTL:
	// Leadership() reports not-leader even before the next Acquire completes,
	// while preserving mayHoldLease so Close() still forfeits and next Acquire bumps term.
	advanceTime(5200 * time.Millisecond)
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(1), term)
	require.True(t, p.mayHoldLease.Load())

	assert.Equal(t, leaderInterval, p.acquireLock())
	leader, term = p.Leadership()
	require.True(t, leader)
	require.Equal(t, uint64(2), term)

	// Close() still forfeits after the lease expires locally before the next Acquire.
	advanceTime(5200 * time.Millisecond)
	leader, term = p.Leadership()
	require.False(t, leader)
	require.Equal(t, uint64(2), term)
	require.True(t, p.mayHoldLease.Load())

	require.NoError(t, p.Close())
	mockLock.AssertCalled(t, "Forfeit", "sampling_lock")
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
