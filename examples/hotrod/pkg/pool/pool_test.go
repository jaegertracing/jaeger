// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package pool

import (
	"sync/atomic"
	"testing"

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
