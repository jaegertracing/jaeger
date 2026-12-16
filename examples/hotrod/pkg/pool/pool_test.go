// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package pool

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestPoolExecuteAndStop(t *testing.T) {
	p := New(2)
	defer p.Stop()

	var count atomic.Int32
	done := make(chan struct{}, 4)
	for range 4 {
		p.Execute(func() {
			count.Add(1)
			done <- struct{}{}
		})
	}
	for range 4 {
		<-done
	}
	assert.Equal(t, int32(4), count.Load())
}

func TestPoolStopWaitsForActiveWorkers(t *testing.T) {
	p := New(1)

	started := make(chan struct{})
	release := make(chan struct{})
	p.Execute(func() {
		close(started)
		<-release
	})
	<-started

	stopped := make(chan struct{})
	go func() {
		p.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		close(release)
		t.Fatal("Stop returned before active worker finished")
	case <-time.After(20 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return after active worker finished")
	}
}
