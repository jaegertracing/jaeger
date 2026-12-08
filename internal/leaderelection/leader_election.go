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
	// Leadership returns whether this participant currently holds leadership and a
	// monotonic term counter incremented whenever leadership is acquired or renewed
	// after exceeding the lease TTL.
	Leadership() (isLeader bool, term uint64)
	Start() error
}

// DistributedElectionParticipant implements ElectionParticipant on top of a distributed lock.
type DistributedElectionParticipant struct {
	ElectionParticipantOptions
	lock                dl.Lock
	leadershipState     atomic.Uint64
	mayHoldLease        atomic.Bool
	lastLeaseAcquiredAt time.Time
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
// after exceeding the lease TTL.
func (p *DistributedElectionParticipant) Leadership() (isLeader bool, term uint64) {
	state := p.leadershipState.Load()
	return (state & 1) == 1, state >> 1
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

// acquireLock attempts to acquire the lock and returns the interval to sleep before the next retry.
func (p *DistributedElectionParticipant) acquireLock() time.Duration {
	leaseTTL := p.FollowerLeaseRefreshInterval
	effectiveLeaseTTL := leaseTTL
	if effectiveLeaseTTL >= time.Second {
		// Distributed backends like Cassandra truncate lease TTLs to whole seconds via int(ttl.Seconds()),
		// so expire local lease tracking no later than the truncated server-side TTL.
		effectiveLeaseTTL = effectiveLeaseTTL.Truncate(time.Second)
	}
	acquireStart := p.currentTime()
	if acquiredLeaderLock, err := p.lock.Acquire(p.resourceName, leaseTTL); err == nil {
		p.mayHoldLease.Store(acquiredLeaderLock)
		if acquiredLeaderLock {
			acquireEnd := p.currentTime()
			leaseExpired := !p.lastLeaseAcquiredAt.IsZero() && effectiveLeaseTTL > 0 && acquireEnd.Sub(p.lastLeaseAcquiredAt) >= effectiveLeaseTTL
			p.updateLeadership(true, leaseExpired)
			p.lastLeaseAcquiredAt = acquireStart
		} else {
			p.setLeader(false)
			p.lastLeaseAcquiredAt = time.Time{}
		}
	} else {
		// Preserve mayHoldLease because an Acquire/renewal error does not prove the lease expired,
		// while clearing confirmed leadership so callers do not publish unconfirmed state.
		p.setLeader(false)
		p.lastLeaseAcquiredAt = time.Time{}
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

func (p *DistributedElectionParticipant) setLeader(isLeader bool) {
	p.updateLeadership(isLeader, false)
}

func (p *DistributedElectionParticipant) updateLeadership(isLeader, advanceTermIfLeader bool) {
	for {
		cur := p.leadershipState.Load()
		wasLeader := (cur & 1) == 1
		term := cur >> 1
		var next uint64
		if isLeader {
			if wasLeader && !advanceTermIfLeader {
				return
			}
			next = ((term + 1) << 1) | 1
		} else {
			if !wasLeader {
				return
			}
			next = term << 1
		}
		if p.leadershipState.CompareAndSwap(cur, next) {
			return
		}
	}
}
