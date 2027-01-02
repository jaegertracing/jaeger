// Copyright (c) 2018 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package leaderelection

import (
	"io"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	dl "github.com/jaegertracing/jaeger/internal/distributedlock"
)

const (
	acquireLockErrMsg  = "Failed to acquire lock"
	forfeitLockErrMsg  = "Failed to forfeit lock"
	forfeitLockWarnMsg = "Lock was not forfeited"
)

// ElectionParticipant partakes in leader election to become leader.
type ElectionParticipant interface {
	io.Closer

	IsLeader() bool
	// Leadership returns whether this participant currently holds valid confirmed
	// leadership and a monotonic term counter incremented whenever leadership is
	// acquired or renewed after exceeding the lease TTL.
	Leadership() (isLeader bool, term uint64)
	Start() error
}

// DistributedElectionParticipant implements ElectionParticipant on top of a distributed lock.
type DistributedElectionParticipant struct {
	ElectionParticipantOptions
	lock                dl.Lock
	mu                  sync.RWMutex
	isLeader            bool
	term                uint64
	lastLeaseAcquiredAt time.Time
	mayHoldLease        atomic.Bool
	now                 func() time.Time
	resourceName        string
	closeChan           chan struct{}
	closeOnce           sync.Once
	wg                  sync.WaitGroup
}

// ElectionParticipantOptions control behavior of the election participant. TODO func applyDefaults(), parameter error checking, etc.
type ElectionParticipantOptions struct {
	LeaderLeaseRefreshInterval   time.Duration
	FollowerLeaseRefreshInterval time.Duration
	Logger                       *zap.Logger
}

// NewElectionParticipant returns a ElectionParticipant which attempts to become leader.
func NewElectionParticipant(lock dl.Lock, resourceName string, options ElectionParticipantOptions) *DistributedElectionParticipant {
	return &DistributedElectionParticipant{
		ElectionParticipantOptions: options,
		lock:                       lock,
		now:                        time.Now,
		resourceName:               resourceName,
		closeChan:                  make(chan struct{}),
	}
}

// Start runs a background thread which attempts to acquire the leader lock.
func (p *DistributedElectionParticipant) Start() error {
	p.wg.Add(1)
	go p.runAcquireLockLoop()
	return nil
}

// Close implements io.Closer and is safe to call multiple times.
func (p *DistributedElectionParticipant) Close() error {
	p.closeOnce.Do(func() {
		close(p.closeChan)

		p.wg.Wait()

		shouldForfeit := p.mayHoldLease.Swap(false)
		p.setLeader(false)

		if shouldForfeit {
			forfeited, err := p.lock.Forfeit(p.resourceName)
			if err != nil {
				p.Logger.Error(
					forfeitLockErrMsg,
					zap.String("resource", p.resourceName),
					zap.Error(err),
				)
			} else if !forfeited {
				p.Logger.Warn(
					forfeitLockWarnMsg,
					zap.String("resource", p.resourceName),
				)
			}
		}
	})

	return nil
}

// Leadership returns whether this participant currently holds leadership and a
// monotonic term counter incremented whenever leadership is acquired or renewed
// after exceeding the lease TTL. If the local lease age has reached the effective
// lease TTL before the next Acquire completes, Leadership reports false while
// keeping the current term intact.
func (p *DistributedElectionParticipant) Leadership() (isLeader bool, term uint64) {
	p.mu.RLock()
	confirmed := p.isLeader
	term = p.term
	acquiredAt := p.lastLeaseAcquiredAt
	now := p.currentTime()
	p.mu.RUnlock()

	if !confirmed {
		return false, term
	}
	effectiveTTL := p.effectiveLeaseTTL()
	if !acquiredAt.IsZero() && effectiveTTL > 0 && now.Sub(acquiredAt) >= effectiveTTL {
		return false, term
	}
	return true, term
}

// IsLeader returns true if this process is the leader.
func (p *DistributedElectionParticipant) IsLeader() bool {
	isLeader, _ := p.Leadership()
	return isLeader
}

// runAcquireLockLoop attempts to acquire the leader lock. If it succeeds, it will attempt to retain it,
// otherwise it sleeps and attempts to gain the lock again.
func (p *DistributedElectionParticipant) runAcquireLockLoop() {
	defer p.wg.Done()
	ticker := time.NewTicker(p.acquireLock())
	for {
		select {
		case <-ticker.C:
			ticker.Stop()
			ticker = time.NewTicker(p.acquireLock())
		case <-p.closeChan:
			ticker.Stop()
			return
		}
	}
}

func (p *DistributedElectionParticipant) currentTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// EffectiveLeaseTTL returns the conservative local lease TTL corresponding to a configured
// follower lease refresh interval. For intervals >= 2s, it truncates to whole seconds and
// subtracts a 1s safety margin so local expiry tracking does not outlive distributed backends
// (such as Cassandra) that truncate TTLs via int(ttl.Seconds()) and compute localDeletionTime
// in whole seconds. For intervals in [1s, 2s), it clamps to 1s to keep local expiry tracking
// enabled (without guaranteeing detection before Cassandra's actual expiry), and sub-second
// durations are returned unchanged.
func EffectiveLeaseTTL(leaseTTL time.Duration) time.Duration {
	if leaseTTL >= time.Second {
		effective := leaseTTL.Truncate(time.Second)
		if effective > time.Second {
			return effective - time.Second
		}
		return effective
	}
	return leaseTTL
}

func (p *DistributedElectionParticipant) effectiveLeaseTTL() time.Duration {
	return EffectiveLeaseTTL(p.FollowerLeaseRefreshInterval)
}

// acquireLock attempts to acquire the lock and returns the interval to sleep before the next retry.
func (p *DistributedElectionParticipant) acquireLock() time.Duration {
	leaseTTL := p.FollowerLeaseRefreshInterval
	effectiveLeaseTTL := p.effectiveLeaseTTL()
	acquireStart := p.currentTime()
	if acquiredLeaderLock, err := p.lock.Acquire(p.resourceName, leaseTTL); err == nil {
		p.mayHoldLease.Store(acquiredLeaderLock)
		if acquiredLeaderLock {
			acquireEnd := p.currentTime()
			p.confirmLease(acquireStart, acquireEnd, effectiveLeaseTTL)
		} else {
			p.setLeader(false)
		}
	} else {
		// Preserve mayHoldLease because an Acquire/renewal error does not prove the lease expired,
		// while clearing confirmed leadership so callers do not publish unconfirmed state.
		p.setLeader(false)
		p.Logger.Error(acquireLockErrMsg, zap.Error(err))
	}
	if p.mayHoldLease.Load() {
		// If this process may still hold the leader lock, retry with a shorter cadence
		// to retain the leader lease rather than waiting the full lease TTL.
		return p.LeaderLeaseRefreshInterval
	}
	// If this process failed to acquire the leader lock, retry with a longer cadence
	return p.FollowerLeaseRefreshInterval
}

func (p *DistributedElectionParticipant) confirmLease(acquireStart, acquireEnd time.Time, effectiveLeaseTTL time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	leaseExpired := !p.lastLeaseAcquiredAt.IsZero() && effectiveLeaseTTL > 0 && acquireEnd.Sub(p.lastLeaseAcquiredAt) >= effectiveLeaseTTL
	p.applyLeadershipLocked(true, leaseExpired)
	p.lastLeaseAcquiredAt = acquireStart
}

func (p *DistributedElectionParticipant) setLeader(isLeader bool) {
	p.updateLeadership(isLeader, false)
}

func (p *DistributedElectionParticipant) updateLeadership(isLeader, advanceTermIfLeader bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applyLeadershipLocked(isLeader, advanceTermIfLeader)
}

func (p *DistributedElectionParticipant) applyLeadershipLocked(isLeader, advanceTermIfLeader bool) {
	if isLeader {
		if !p.isLeader || advanceTermIfLeader {
			p.term++
		}
		p.isLeader = true
	} else {
		p.isLeader = false
		p.lastLeaseAcquiredAt = time.Time{}
	}
}
