// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package pool

import "sync"

// Pool is a simple worker pool
type Pool struct {
	jobs chan func()
	stop chan struct{}
	wg   sync.WaitGroup
}

// New creates a new pool with the given number of workers
func New(workers int) *Pool {
	p := &Pool{
		jobs: make(chan func()),
		stop: make(chan struct{}),
	}
	for range workers {
		p.wg.Go(func() {
			for {
				select {
				case job := <-p.jobs:
					job()
				case <-p.stop:
					return
				}
			}
		})
	}
	return p
}

// Execute enqueues the job to be executed by one of the workers in the pool
func (p *Pool) Execute(job func()) {
	p.jobs <- job
}

// Stop shuts down all workers in the pool and waits for them to exit.
func (p *Pool) Stop() {
	close(p.stop)
	p.wg.Wait()
}
