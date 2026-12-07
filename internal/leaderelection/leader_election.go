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
	// monotonic term counter incremented whenever leadership is newly acquired.
	Leadership() (isLeader bool, term uint64)
	Start() error
}

// DistributedElectionParticipant implements ElectionParticipant on top of a distributed lock.
type DistributedElectionParticipant struct {
	ElectionParticipantOptions
	lock            dl.Lock
	leadershipState atomic.Uint64
	mayHoldLease    atomic.Bool
	resourceName    string
	closeChan       chan struct{}
	closeOnce       sync.Once
	wg              sync.WaitGroup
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
// monotonic term counter incremented whenever leadership is newly acquired.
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

// acquireLock attempts to acquire the lock and returns the interval to sleep before the next retry.
func (p *DistributedElectionParticipant) acquireLock() time.Duration {
	if acquiredLeaderLock, err := p.lock.Acquire(p.resourceName, p.FollowerLeaseRefreshInterval); err == nil {
		p.mayHoldLease.Store(acquiredLeaderLock)
		p.setLeader(acquiredLeaderLock)
	} else {
		// Preserve mayHoldLease because an Acquire/renewal error does not prove the lease expired,
		// while clearing confirmed leadership so callers do not publish unconfirmed state.
		p.setLeader(false)
		p.Logger.Error(acquireLockErrMsg, zap.Error(err))
	}
	if p.IsLeader() {
		// If this process holds the leader lock, retry with a shorter cadence
		// to retain the leader lease.
		return p.LeaderLeaseRefreshInterval
	}
	// If this process failed to acquire the leader lock, retry with a longer cadence
	return p.FollowerLeaseRefreshInterval
}

func (p *DistributedElectionParticipant) setLeader(isLeader bool) {
	for {
		cur := p.leadershipState.Load()
		wasLeader := (cur & 1) == 1
		if wasLeader == isLeader {
			return
		}
		term := cur >> 1
		var next uint64
		if isLeader {
			next = ((term + 1) << 1) | 1
		} else {
			next = term << 1
		}
		if p.leadershipState.CompareAndSwap(cur, next) {
			return
		}
	}
}
