// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package adaptive

import (
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	spanmodel "github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/distributedlock"
	"github.com/jaegertracing/jaeger/internal/hostname"
	"github.com/jaegertracing/jaeger/internal/leaderelection"
	epmocks "github.com/jaegertracing/jaeger/internal/leaderelection/mocks"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/sampling/samplingstrategy"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore"
	smocks "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/storage/v2/memory"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type testLockRegistry struct {
	mu    sync.Mutex
	owner string
}

type testParticipantLock struct {
	reg    *testLockRegistry
	id     string
	fenced bool
}

func (l *testParticipantLock) setFenced(fenced bool) {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	l.fenced = fenced
	if fenced && l.reg.owner == l.id {
		l.reg.owner = ""
	}
}

func (l *testParticipantLock) Acquire(string, time.Duration) (bool, error) {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.fenced {
		return false, nil
	}
	if l.reg.owner == "" || l.reg.owner == l.id {
		l.reg.owner = l.id
		return true, nil
	}
	return false, nil
}

func (l *testParticipantLock) Forfeit(string) (bool, error) {
	l.reg.mu.Lock()
	defer l.reg.mu.Unlock()
	if l.reg.owner != l.id {
		return false, nil
	}
	l.reg.owner = ""
	return true, nil
}

type writeRecord struct {
	hostname      string
	probabilities model.ServiceOperationProbabilities
}

type writeNotifyStore struct {
	samplingstore.Store
	mu     sync.Mutex
	writes []writeRecord
	read   int
	notify chan struct{}
}

func newWriteNotifyStore(store samplingstore.Store) *writeNotifyStore {
	return &writeNotifyStore{
		Store:  store,
		notify: make(chan struct{}, 1),
	}
}

func cloneProbabilities(in model.ServiceOperationProbabilities) model.ServiceOperationProbabilities {
	out := make(model.ServiceOperationProbabilities, len(in))
	for svc, ops := range in {
		opCopy := make(map[string]float64, len(ops))
		for op, prob := range ops {
			opCopy[op] = prob
		}
		out[svc] = opCopy
	}
	return out
}

func (s *writeNotifyStore) InsertProbabilitiesAndQPS(
	host string,
	probabilities model.ServiceOperationProbabilities,
	qps model.ServiceOperationQPS,
) error {
	err := s.Store.InsertProbabilitiesAndQPS(host, probabilities, qps)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.writes = append(s.writes, writeRecord{
		hostname:      host,
		probabilities: cloneProbabilities(probabilities),
	})
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

func (s *writeNotifyStore) tryNextWrite() (writeRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.read >= len(s.writes) {
		return writeRecord{}, false
	}
	rec := s.writes[s.read]
	s.read++
	return rec, true
}

func (s *writeNotifyStore) awaitWrite(t *testing.T, timeout time.Duration) writeRecord {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if rec, ok := s.tryNextWrite(); ok {
			return rec
		}
		select {
		case <-s.notify:
		case <-timer.C:
			t.Fatal("timed out waiting for successful InsertProbabilitiesAndQPS")
			return writeRecord{}
		}
	}
}

func (s *writeNotifyStore) requireNoPendingWrites(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	pending := len(s.writes) - s.read
	s.mu.Unlock()
	require.Zero(t, pending, "unexpected pending InsertProbabilitiesAndQPS notifications")
}

func makeProbabilisticRootSpan(service, operation string, prob float64) *spanmodel.Span {
	return &spanmodel.Span{
		Process:       &spanmodel.Process{ServiceName: service},
		OperationName: operation,
		Tags: spanmodel.KeyValues{
			spanmodel.String("sampler.type", "probabilistic"),
			spanmodel.String("sampler.param", strconv.FormatFloat(prob, 'g', -1, 64)),
		},
	}
}

func newTestAdaptiveOpts(interval time.Duration, targetSPS, initialProb float64) Options {
	return Options{
		TargetSamplesPerSecond:       targetSPS,
		DeltaTolerance:               0.3,
		CalculationInterval:          interval,
		AggregationBuckets:           3,
		BucketsForCalculation:        1,
		InitialSamplingProbability:   initialProb,
		MinSamplingProbability:       1e-5,
		MinSamplesPerSecond:          1.0 / 60.0,
		LeaderLeaseRefreshInterval:   100 * time.Millisecond,
		FollowerLeaseRefreshInterval: 200 * time.Millisecond,
	}
}

func startTestElection(t *testing.T, lock distributedlock.Lock, opts Options) (*leaderelection.DistributedElectionParticipant, func()) {
	t.Helper()
	ep := leaderelection.NewElectionParticipant(lock, "sampling_store_leader", leaderelection.ElectionParticipantOptions{
		LeaderLeaseRefreshInterval:   opts.LeaderLeaseRefreshInterval,
		FollowerLeaseRefreshInterval: opts.FollowerLeaseRefreshInterval,
		Logger:                       zap.NewNop(),
	})
	require.NoError(t, ep.Start())
	var once sync.Once
	closeFn := func() { once.Do(func() { require.NoError(t, ep.Close()) }) }
	t.Cleanup(closeFn)
	return ep, closeFn
}

func startTestAggregator(t *testing.T, opts Options, ep leaderelection.ElectionParticipant, store samplingstore.Store) (samplingstrategy.Aggregator, func()) {
	t.Helper()
	agg, err := NewAggregator(opts, zap.NewNop(), metrics.NullFactory, ep, store)
	require.NoError(t, err)
	agg.Start()
	var once sync.Once
	closeFn := func() { once.Do(func() { require.NoError(t, agg.Close()) }) }
	t.Cleanup(closeFn)
	return agg, closeFn
}

func openPersistentBadger(t *testing.T, dir string) (*badger.Factory, samplingstore.Store, distributedlock.Lock) {
	t.Helper()
	f := badger.NewFactory()
	f.Config.Ephemeral = false
	f.Config.Directories.Keys = dir
	f.Config.Directories.Values = dir
	require.NoError(t, f.Initialize(metrics.NullFactory, zap.NewNop()))
	store, err := f.CreateSamplingStore(10)
	require.NoError(t, err)
	lock, err := f.CreateLock()
	require.NoError(t, err)
	return f, store, lock
}

func TestPostAggregatorRestoresPersistedProbabilitiesOnRestart(t *testing.T) {
	dir := t.TempDir()
	opts := newTestAdaptiveOpts(50*time.Millisecond, 20.0, 0.1)
	opts.DeltaTolerance = 0.4
	opts.LeaderLeaseRefreshInterval = 5 * time.Millisecond
	opts.FollowerLeaseRefreshInterval = 50 * time.Millisecond

	// Phase 1: Initial collector converges rate from 0.1 down below 0.01 on persistent disk storage.
	f1, raw1, lock1 := openPersistentBadger(t, dir)
	store1 := newWriteNotifyStore(raw1)
	ep1, closeEP1 := startTestElection(t, lock1, opts)
	require.Eventually(t, ep1.IsLeader, 2*time.Second, time.Millisecond)

	agg1, closeAgg1 := startTestAggregator(t, opts, ep1, store1)
	for range 200 {
		agg1.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.1))
	}

	var convergedProb float64
	require.Eventually(t, func() bool {
		if rec, ok := store1.tryNextWrite(); ok {
			if p, ok := rec.probabilities["svcA"][http.MethodGet]; ok && p < 0.01 {
				convergedProb = p
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)

	closeAgg1()
	closeEP1()
	require.NoError(t, f1.Close())

	// Phase 2: Collector restarts against the same Badger directory and sees ~target QPS at convergedProb.
	expectedHost, err := hostname.AsIdentifier()
	require.NoError(t, err)
	f2, raw2, lock2 := openPersistentBadger(t, dir)
	defer func() { require.NoError(t, f2.Close()) }()
	store2 := newWriteNotifyStore(raw2)
	ep2, closeEP2 := startTestElection(t, lock2, opts)
	defer closeEP2()
	require.Eventually(t, ep2.IsLeader, 2*time.Second, time.Millisecond)

	agg2, closeAgg2 := startTestAggregator(t, opts, ep2, store2)
	defer closeAgg2()
	agg2.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, convergedProb))

	rec := store2.awaitWrite(t, 2*time.Second)
	assert.Equal(t, expectedHost, rec.hostname)
	assert.InDelta(t, convergedProb, rec.probabilities["svcA"][http.MethodGet], 1e-6)

	persistedAfterTick, err := store2.GetLatestProbabilities()
	require.NoError(t, err)
	assert.InDelta(t, convergedProb, persistedAfterTick["svcA"][http.MethodGet], 1e-6)
}

func TestPostAggregatorFollowerPromotionPreservesProbabilities(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sharedStore := memory.NewSamplingStore(10)
		reg := &testLockRegistry{}
		opts := newTestAdaptiveOpts(time.Second, 1.0, 0.1)

		ep1, closeEP1 := startTestElection(t, &testParticipantLock{reg: reg, id: "node-1"}, opts)
		synctest.Wait()
		require.True(t, ep1.IsLeader())

		ep2, closeEP2 := startTestElection(t, &testParticipantLock{reg: reg, id: "node-2"}, opts)
		synctest.Wait()
		require.False(t, ep2.IsLeader())

		expectedHost, err := hostname.AsIdentifier()
		require.NoError(t, err)
		store1 := newWriteNotifyStore(sharedStore)
		store2 := newWriteNotifyStore(sharedStore)
		agg1, closeAgg1 := startTestAggregator(t, opts, ep1, store1)
		agg2, closeAgg2 := startTestAggregator(t, opts, ep2, store2)
		defer func() {
			closeAgg2()
			closeEP2()
			closeEP1()
		}()

		// Leader node-1 converges (svcA, GET) from 0.1 to 0.0001.
		for range 1000 {
			agg1.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.1))
		}
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()

		rec1 := store1.awaitWrite(t, 2*time.Second)
		store1.requireNoPendingWrites(t)
		require.Equal(t, expectedHost, rec1.hostname)
		require.InDelta(t, 0.0001, rec1.probabilities["svcA"][http.MethodGet], 1e-9)
		probs, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		require.InDelta(t, 0.0001, probs["svcA"][http.MethodGet], 1e-9)

		// Advance a follower tick, then hand over leadership cleanly to node-2.
		time.Sleep(time.Second)
		synctest.Wait()
		store2.requireNoPendingWrites(t)
		closeAgg1()
		closeEP1()
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		require.True(t, ep2.IsLeader())

		// New leader sees 1.0 QPS already matching target at 0.0001 and must not reset to 0.1.
		agg2.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.0001))
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()

		rec2 := store2.awaitWrite(t, 2*time.Second)
		store2.requireNoPendingWrites(t)
		assert.Equal(t, expectedHost, rec2.hostname)
		assert.InDelta(t, 0.0001, rec2.probabilities["svcA"][http.MethodGet], 1e-9)
		afterFailover, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		assert.InDelta(t, 0.0001, afterFailover["svcA"][http.MethodGet], 1e-9)
	})
}

func TestPostAggregatorReElectedLeaderRefreshesStaleProbabilities(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sharedStore := memory.NewSamplingStore(10)
		reg := &testLockRegistry{}
		lock1 := &testParticipantLock{reg: reg, id: "node-1"}
		opts := newTestAdaptiveOpts(time.Second, 1.0, 0.1)

		ep1, closeEP1 := startTestElection(t, lock1, opts)
		synctest.Wait()
		require.True(t, ep1.IsLeader())

		agg1, closeAgg1 := startTestAggregator(t, opts, ep1, sharedStore)
		defer func() {
			closeAgg1()
			closeEP1()
		}()

		// Term 1 (node-1): 2 QPS at 0.1 -> writes 0.05 to storage and node-1 memory.
		for range 2 {
			agg1.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.1))
		}
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()

		term1, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		require.InDelta(t, 0.05, term1["svcA"][http.MethodGet], 1e-9)

		// Sub-interval failback: node-1 loses lock, node-2 writes 0.0005, node-1 regains lock before ticking.
		lock1.setFenced(true)
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		require.False(t, ep1.IsLeader())

		ep2, closeEP2 := startTestElection(t, &testParticipantLock{reg: reg, id: "node-2"}, opts)
		synctest.Wait()
		require.True(t, ep2.IsLeader())
		require.NoError(t, sharedStore.InsertProbabilitiesAndQPS(
			"node-2",
			model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.0005}},
			model.ServiceOperationQPS{"svcA": {http.MethodGet: 1.0}},
		))
		closeEP2()

		lock1.setFenced(false)
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		require.True(t, ep1.IsLeader())

		// Re-elected node-1 sees 5 QPS at 0.0005 and must scale down to 0.0001 rather than revert to stale 0.05.
		for range 5 {
			agg1.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.0005))
		}
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()

		afterFailback, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		assert.InDelta(t, 0.0001, afterFailback["svcA"][http.MethodGet], 1e-9)
	})
}

func TestPostAggregatorSubIntervalFailbackInvalidatesServiceCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sharedStore := memory.NewSamplingStore(10)
		reg := &testLockRegistry{}
		lock1 := &testParticipantLock{reg: reg, id: "node-1"}
		opts := newTestAdaptiveOpts(time.Second, 1.0, 0.1)

		ep1, closeEP1 := startTestElection(t, lock1, opts)
		synctest.Wait()
		require.True(t, ep1.IsLeader())

		expectedHost, err := hostname.AsIdentifier()
		require.NoError(t, err)
		store1 := newWriteNotifyStore(sharedStore)
		agg1, closeAgg1 := startTestAggregator(t, opts, ep1, store1)
		defer func() {
			closeAgg1()
			closeEP1()
		}()

		// Tick 1: converge (svcA, GET) from 0.1 to 0.05.
		for range 2 {
			agg1.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.1))
		}
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()

		tick1Rec := store1.awaitWrite(t, 2*time.Second)
		store1.requireNoPendingWrites(t)
		require.Equal(t, expectedHost, tick1Rec.hostname)
		require.InDelta(t, 0.05, tick1Rec.probabilities["svcA"][http.MethodGet], 1e-9)

		// Tick 2: observe 2 QPS at 0.05 (non-initial) so serviceCache records UsingAdaptive=true for 0.05 and writes 0.025.
		for range 2 {
			agg1.HandleRootSpan(makeProbabilisticRootSpan("svcA", http.MethodGet, 0.05))
		}
		time.Sleep(time.Second)
		synctest.Wait()

		tick2Rec := store1.awaitWrite(t, 2*time.Second)
		store1.requireNoPendingWrites(t)
		require.Equal(t, expectedHost, tick2Rec.hostname)
		require.InDelta(t, 0.025, tick2Rec.probabilities["svcA"][http.MethodGet], 1e-9)
		term1, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		require.InDelta(t, 0.025, term1["svcA"][http.MethodGet], 1e-9)

		// Sub-interval failback: node-1 loses lock, node-2 persists 0.002, node-1 regains lock before Tick 3.
		lock1.setFenced(true)
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		require.False(t, ep1.IsLeader())

		ep2, closeEP2 := startTestElection(t, &testParticipantLock{reg: reg, id: "node-2"}, opts)
		synctest.Wait()
		require.True(t, ep2.IsLeader())
		require.NoError(t, sharedStore.InsertProbabilitiesAndQPS(
			"node-2",
			model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.002}},
			model.ServiceOperationQPS{"svcA": {http.MethodGet: 1.0}},
		))
		closeEP2()

		lock1.setFenced(false)
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		require.True(t, ep1.IsLeader())
		store1.requireNoPendingWrites(t)

		// Tick 3 fires with zero spans in the latest bucket while Tick 2's bucket remains in throughputs[1].
		// Re-elected node-1 must not use its stale pre-failover serviceCache entry to scale node-2's 0.002.
		time.Sleep(650 * time.Millisecond)
		synctest.Wait()

		tick3Rec := store1.awaitWrite(t, 2*time.Second)
		store1.requireNoPendingWrites(t)
		assert.Equal(t, expectedHost, tick3Rec.hostname)
		assert.InDelta(t, 0.002, tick3Rec.probabilities["svcA"][http.MethodGet], 1e-9)
		afterFailback, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		assert.InDelta(t, 0.002, afterFailback["svcA"][http.MethodGet], 1e-9)
	})
}

func TestPostAggregatorNearTargetPreservesConvergedDirection(t *testing.T) {
	tests := []struct {
		name            string
		initialProb     float64
		convergedStored float64
	}{
		{name: "converged_below_initial", initialProb: 0.1, convergedStored: 0.0001},
		{name: "converged_above_initial", initialProb: 0.001, convergedStored: 0.2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := memory.NewSamplingStore(10)
				require.NoError(t, store.InsertProbabilitiesAndQPS(
					"prev-leader",
					model.ServiceOperationProbabilities{"svcA": {http.MethodGet: tt.convergedStored}},
					model.ServiceOperationQPS{"svcA": {http.MethodGet: 1.0}},
				))

				opts := newTestAdaptiveOpts(time.Second, 1.0, tt.initialProb)
				opts.LeaderLeaseRefreshInterval = 50 * time.Millisecond
				ep, closeEP := startTestElection(t, &testParticipantLock{reg: &testLockRegistry{}, id: "leader"}, opts)
				defer closeEP()
				synctest.Wait()
				require.True(t, ep.IsLeader())

				notifyStore := newWriteNotifyStore(store)
				pa, err := newPostAggregator(opts, "leader", notifyStore, ep, metrics.NullFactory, zap.NewNop())
				require.NoError(t, err)
				pa.Start()

				time.Sleep(time.Second)
				require.NoError(t, store.InsertThroughput([]*model.Throughput{
					{
						Service:       "svcA",
						Operation:     http.MethodGet,
						Count:         1,
						Probabilities: map[string]struct{}{TruncateFloat(tt.convergedStored): {}},
					},
				}))
				synctest.Wait()
				pa.runCalculation()

				rec := notifyStore.awaitWrite(t, 2*time.Second)
				notifyStore.requireNoPendingWrites(t)
				assert.Equal(t, "leader", rec.hostname)
				assert.InDelta(t, tt.convergedStored, rec.probabilities["svcA"][http.MethodGet], 1e-9)

				got, err := store.GetLatestProbabilities()
				require.NoError(t, err)
				assert.InDelta(t, tt.convergedStored, got["svcA"][http.MethodGet], 1e-9)
			})
		})
	}
}

func TestPostAggregatorNilProbabilitiesOnStartup(t *testing.T) {
	mockStorage := &smocks.Store{}
	mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return(nil, nil)
	mockStorage.On("GetLatestProbabilities").Return(nil, nil).Once()

	mockEP := &epmocks.ElectionParticipant{}
	mockEP.On("Leadership").Return(false, uint64(0))

	pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	pa.Start()

	pa.mu.RLock()
	probs := pa.probabilities
	pa.mu.RUnlock()
	require.NotNil(t, probs)
	assert.Empty(t, probs)
	mockStorage.AssertExpectations(t)
}

func TestPostAggregatorGetLatestProbabilitiesErrorRetriesOnNextTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, logBuffer := testutils.NewLogger()
		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         1,
				Probabilities: map[string]struct{}{"0.000100": {}},
			},
		}, nil)
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities(nil), errors.New("storage down")).Once()
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.0001}}, nil).Once()
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).Return(nil)

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(false, uint64(0)).Once()
		mockEP.On("Leadership").Return(true, uint64(1))

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, logger)
		require.NoError(t, err)

		pa.Start()
		match, errMsg := testutils.LogMatcher(1, "failed to initialize probabilities", logBuffer.Lines())
		assert.True(t, match, errMsg)

		// On the next tick as newly elected leader, it retries GetLatestProbabilities() and restores 0.0001.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		pa.mu.RLock()
		got := pa.probabilities["svcA"][http.MethodGet]
		pa.mu.RUnlock()
		assert.InDelta(t, 0.0001, got, 1e-9)
		mockStorage.AssertExpectations(t)
	})
}

func TestPostAggregatorSteadyLeaderBoundedStorageReads(t *testing.T) {
	mockStorage := &smocks.Store{}
	mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
		{Service: "svcA", Operation: http.MethodGet, Count: 10},
		{Service: "svcA", Operation: http.MethodPost, Count: 20},
		{Service: "svcB", Operation: http.MethodGet, Count: 30},
	}, nil)
	mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.02}}, nil).Once()
	mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).Return(nil)

	mockEP := &epmocks.ElectionParticipant{}
	mockEP.On("Leadership").Return(true, uint64(1))

	pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
	require.NoError(t, err)
	pa.Start()

	// Start() reads persisted probabilities once; three steady-leader ticks perform zero additional reloads.
	pa.runCalculation()
	pa.runCalculation()
	pa.runCalculation()

	mockStorage.AssertExpectations(t)
	mockStorage.AssertNumberOfCalls(t, "GetLatestProbabilities", 1)
}

func TestPostAggregatorContinuingLeaderIgnoresStaleRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{}, nil).Once()
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         2,
				Probabilities: map[string]struct{}{"0.050000": {}},
			},
		}, nil).Once()
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         2,
				Probabilities: map[string]struct{}{"0.025000": {}},
			},
		}, nil).Once()

		// Initial Start() loads 0.05 once; continuing-leader ticks must never call GetLatestProbabilities again
		// (so a lagging Cassandra LOCAL_ONE replica returning stale 0.1 cannot roll back progress).
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}}, nil).Once()
		var saved []float64
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				probs := args.Get(1).(model.ServiceOperationProbabilities)
				saved = append(saved, probs["svcA"][http.MethodGet])
			}).
			Return(nil).
			Times(2)

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(true, uint64(1))

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()

		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		require.Len(t, saved, 2)
		assert.InDelta(t, 0.025, saved[0], 1e-9)
		assert.InDelta(t, 0.0125, saved[1], 1e-9)
		mockStorage.AssertNumberOfCalls(t, "GetLatestProbabilities", 1)
		mockStorage.AssertExpectations(t)
	})
}

func TestPostAggregatorFollowerTicksDoNotReadProbabilities(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{}, nil)
		// Only Start() reads persisted probabilities; follower ticks must not touch GetLatestProbabilities().
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}}, nil).Once()

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(false, uint64(0))

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()

		for range 3 {
			time.Sleep(time.Second)
			synctest.Wait()
			pa.runCalculation()
		}

		mockStorage.AssertNumberOfCalls(t, "GetLatestProbabilities", 1)
		mockStorage.AssertNotCalled(t, "InsertProbabilitiesAndQPS", mock.Anything, mock.Anything, mock.Anything)
		pa.mu.RLock()
		assert.InDelta(t, 0.05, pa.probabilities["svcA"][http.MethodGet], 1e-9)
		pa.mu.RUnlock()
		mockStorage.AssertExpectations(t)
	})
}

func TestPostAggregatorStartupReadFailureDefersUntilRetrySucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, logBuffer := testutils.NewLogger()
		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         1,
				Probabilities: map[string]struct{}{"0.000100": {}},
			},
		}, nil)
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities(nil), errors.New("storage down")).Twice()
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.0001}}, nil).Once()

		var saved model.ServiceOperationProbabilities
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				saved = args.Get(1).(model.ServiceOperationProbabilities)
			}).
			Return(nil).
			Once()

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(true, uint64(1))

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, logger)
		require.NoError(t, err)

		// Initial Start() read fails; leader must defer calculation and publication on tick 1 while read fails.
		pa.Start()
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		match, errMsg := testutils.LogMatcher(2, "failed to initialize probabilities", logBuffer.Lines())
		assert.True(t, match, errMsg)
		mockStorage.AssertNotCalled(t, "InsertProbabilitiesAndQPS", mock.Anything, mock.Anything, mock.Anything)
		pa.mu.RLock()
		assert.Empty(t, pa.probabilities)
		pa.mu.RUnlock()

		// Retry tick succeeds: restores 0.0001 and computes/saves 0.0001 rather than InitialSamplingProbability (0.1).
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		require.InDelta(t, 0.0001, saved["svcA"][http.MethodGet], 1e-9)
		pa.mu.RLock()
		got := pa.probabilities["svcA"][http.MethodGet]
		pa.mu.RUnlock()
		assert.InDelta(t, 0.0001, got, 1e-9)
		mockStorage.AssertExpectations(t)
	})
}

func TestPostAggregatorPromotionRefreshFailureDefersUntilRetrySucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         1,
				Probabilities: map[string]struct{}{"0.000100": {}},
			},
		}, nil)
		// Start() as follower reads stale 0.05; promotion refresh fails once, then retry succeeds with 0.0001.
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}}, nil).Once()
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities(nil), errors.New("storage down")).Once()
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.0001}}, nil).Once()

		var saved model.ServiceOperationProbabilities
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				saved = args.Get(1).(model.ServiceOperationProbabilities)
			}).
			Return(nil).
			Once()

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(false, uint64(0)).Once()
		mockEP.On("Leadership").Return(true, uint64(1))

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()

		// First leader tick after promotion fails refresh: must preserve 0.05 in memory and publish nothing.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		mockStorage.AssertNotCalled(t, "InsertProbabilitiesAndQPS", mock.Anything, mock.Anything, mock.Anything)
		pa.mu.RLock()
		preserved := pa.probabilities["svcA"][http.MethodGet]
		pa.mu.RUnlock()
		assert.InDelta(t, 0.05, preserved, 1e-9)

		// Second tick retry succeeds with 0.0001 and publishes 0.0001 rather than stale 0.05.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		require.InDelta(t, 0.0001, saved["svcA"][http.MethodGet], 1e-9)
		mockStorage.AssertExpectations(t)
	})
}

func TestPostAggregatorLeadershipChangeBeforeCheckUsesPostPromotionRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sharedStore := memory.NewSamplingStore(10)
		require.NoError(t, sharedStore.InsertProbabilitiesAndQPS(
			"node-1",
			model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}},
			model.ServiceOperationQPS{"svcA": {http.MethodGet: 1.0}},
		))

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(false, uint64(0)).Once()
		// Simulate previous leader persisting newer 0.0001 right before this node observes promotion.
		mockEP.On("Leadership").
			Run(func(mock.Arguments) {
				require.NoError(t, sharedStore.InsertProbabilitiesAndQPS(
					"node-1",
					model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.0001}},
					model.ServiceOperationQPS{"svcA": {http.MethodGet: 1.0}},
				))
			}).
			Return(true, uint64(1)).
			Once()
		mockEP.On("Leadership").Return(true, uint64(1)).Once()

		node2Store := newWriteNotifyStore(sharedStore)
		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "node-2", node2Store, mockEP, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()

		time.Sleep(time.Second)
		require.NoError(t, sharedStore.InsertThroughput([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         1,
				Probabilities: map[string]struct{}{"0.000100": {}},
			},
		}))
		synctest.Wait()
		pa.runCalculation()

		rec := node2Store.awaitWrite(t, 2*time.Second)
		node2Store.requireNoPendingWrites(t)
		assert.Equal(t, "node-2", rec.hostname)
		assert.InDelta(t, 0.0001, rec.probabilities["svcA"][http.MethodGet], 1e-9)

		got, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		assert.InDelta(t, 0.0001, got["svcA"][http.MethodGet], 1e-9)
		mockEP.AssertExpectations(t)
	})
}

func TestPostAggregatorInsertFailurePreservesInMemoryProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         2,
				Probabilities: map[string]struct{}{"0.100000": {}, "0.050000": {}},
			},
		}, nil)
		// Persisted rate remains 0.1; continuing leader loads once at Start() and preserves 0.05 across Tick 1 failure.
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.1}}, nil).Once()
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).Return(errors.New("write failed")).Once()

		var tick2Saved model.ServiceOperationProbabilities
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				tick2Saved = args.Get(1).(model.ServiceOperationProbabilities)
			}).
			Return(nil).
			Once()

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(true, uint64(1))

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()

		// Tick 1: 2 QPS at 0.1 -> computes 0.05 in memory, write fails so storage keeps 0.1.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		pa.mu.RLock()
		assert.InDelta(t, 0.05, pa.probabilities["svcA"][http.MethodGet], 1e-9)
		pa.mu.RUnlock()

		// Tick 2: continuing leader refreshes storage (still 0.1), must not roll back 0.05 -> scales 0.05 to 0.025.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		require.InDelta(t, 0.025, tick2Saved["svcA"][http.MethodGet], 1e-9)
		mockStorage.AssertExpectations(t)
	})
}

func TestPostAggregatorRefreshErrorClearsStaleServiceCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockStorage := &smocks.Store{}
		// Start() initializeThroughput stops when first GetThroughput is empty.
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{}, nil).Once()
		// Tick 1: adaptive throughput matching persisted 0.05 -> populates serviceCache[0] (UsingAdaptive: true).
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         2,
				Probabilities: map[string]struct{}{"0.050000": {}},
			},
		}, nil).Once()
		// Tick 2: non-adaptive throughput (0.500000 != 0.025000), but refresh fails below.
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{
				Service:       "svcA",
				Operation:     http.MethodGet,
				Count:         100,
				Probabilities: map[string]struct{}{"0.500000": {}},
			},
		}, nil).Once()
		// Tick 3: no throughput in latest bucket; previous bucket comes from Tick 2.
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{}, nil).Once()

		// Start() sees 0.05; Tick 1 continues in term 1 and caches svcA/GET as adaptive while writing 0.025.
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}}, nil).Once()
		// Tick 2 re-enters as leader (term 2) and fails to refresh persisted probabilities after prependThroughputBucket().
		mockStorage.On("GetLatestProbabilities").Return(nil, errors.New("storage down")).Once()
		// Tick 3 retries term 2 refresh, succeeds, and sees Tick 1's persisted 0.025.
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.025}}, nil).Once()

		var tick1Saved, tick3Saved model.ServiceOperationProbabilities
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				tick1Saved = args.Get(1).(model.ServiceOperationProbabilities)
			}).
			Return(nil).
			Once()
		mockStorage.On("InsertProbabilitiesAndQPS", "host", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) {
				tick3Saved = args.Get(1).(model.ServiceOperationProbabilities)
			}).
			Return(nil).
			Once()

		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Leadership").Return(true, uint64(1)).Times(3)
		mockEP.On("Leadership").Return(true, uint64(2)).Times(3)

		pa, err := newPostAggregator(newTestAdaptiveOpts(time.Second, 1.0, 0.1), "host", mockStorage, mockEP, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()

		// Tick 1: 2 QPS at 0.05 -> persists 0.025 and caches svcA/GET as adaptive.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()
		require.InDelta(t, 0.025, tick1Saved["svcA"][http.MethodGet], 1e-9)
		require.NotEmpty(t, pa.serviceCache)

		// Tick 2: refresh fails after advancing throughput buckets; must invalidate stale serviceCache.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()
		require.Empty(t, pa.serviceCache)

		// Tick 3: empty current bucket + Tick 2's skipped bucket must not reuse Tick 1's cached adaptive state.
		time.Sleep(time.Second)
		synctest.Wait()
		pa.runCalculation()

		require.InDelta(t, 0.025, tick3Saved["svcA"][http.MethodGet], 1e-9)
		mockStorage.AssertExpectations(t)
	})
}

type pausingParticipantLock struct {
	testParticipantLock
	pauseMu sync.Mutex
	arm     bool
	paused  chan struct{}
	resume  chan struct{}
}

func (l *pausingParticipantLock) armNextAcquirePause() (paused, resume chan struct{}) {
	l.pauseMu.Lock()
	defer l.pauseMu.Unlock()
	l.paused = make(chan struct{})
	l.resume = make(chan struct{})
	l.arm = true
	return l.paused, l.resume
}

func (l *pausingParticipantLock) Acquire(resource string, ttl time.Duration) (bool, error) {
	l.pauseMu.Lock()
	shouldPause := l.arm
	paused := l.paused
	resume := l.resume
	if shouldPause {
		l.arm = false
	}
	l.pauseMu.Unlock()

	if shouldPause {
		close(paused)
		<-resume
	}
	return l.testParticipantLock.Acquire(resource, ttl)
}

func TestPostAggregatorExpiredLeaseDoesNotPublishBeforeNextAcquire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sharedStore := memory.NewSamplingStore(10)
		node1Store := newWriteNotifyStore(sharedStore)
		reg := &testLockRegistry{}
		lockA := &pausingParticipantLock{
			testParticipantLock: testParticipantLock{reg: reg, id: "node-1"},
		}
		lockB := &testParticipantLock{reg: reg, id: "node-2"}

		opts := newTestAdaptiveOpts(time.Second, 1.0, 0.1)
		opts.LeaderLeaseRefreshInterval = 5 * time.Second
		opts.FollowerLeaseRefreshInterval = 60 * time.Second

		epA, closeEPA := startTestElection(t, lockA, opts)
		synctest.Wait()
		leaderA, termA := epA.Leadership()
		require.True(t, leaderA)
		require.Equal(t, uint64(1), termA)

		paA, err := newPostAggregator(opts, "node-1", node1Store, epA, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		paA.Start()

		// Tick 1: Collector A publishes initial probability (2 spans/s against target 1.0 -> 0.05).
		time.Sleep(time.Second)
		require.NoError(t, sharedStore.InsertThroughput([]*model.Throughput{
			{Service: "svcA", Operation: http.MethodGet, Count: 2, Probabilities: map[string]struct{}{"0.100000": {}}},
		}))
		synctest.Wait()
		paA.runCalculation()

		recA1 := node1Store.awaitWrite(t, 2*time.Second)
		require.Equal(t, "node-1", recA1.hostname)
		require.InDelta(t, 0.05, recA1.probabilities["svcA"][http.MethodGet], 1e-9)
		node1Store.requireNoPendingWrites(t)

		// Pause A's next renewal Acquire at t=5s, then advance virtual clock past the 60s TTL.
		paused, resume := lockA.armNextAcquirePause()
		t.Cleanup(func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
		})
		time.Sleep(opts.LeaderLeaseRefreshInterval)
		synctest.Wait()
		<-paused

		// Simulate lease TTL expiring while A is stalled, allowing Collector B to take over and publish 0.025.
		time.Sleep(opts.FollowerLeaseRefreshInterval)
		lockA.setFenced(true)

		epB, closeEPB := startTestElection(t, lockB, opts)
		synctest.Wait()
		leaderB, termB := epB.Leadership()
		require.True(t, leaderB)
		require.Equal(t, uint64(1), termB)

		node2Store := newWriteNotifyStore(sharedStore)
		paB, err := newPostAggregator(opts, "node-2", node2Store, epB, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		paB.Start()

		time.Sleep(time.Second)
		require.NoError(t, sharedStore.InsertThroughput([]*model.Throughput{
			{Service: "svcA", Operation: http.MethodGet, Count: 2, Probabilities: map[string]struct{}{"0.050000": {}}},
		}))
		synctest.Wait()
		paB.runCalculation()

		recB := node2Store.awaitWrite(t, 2*time.Second)
		require.Equal(t, "node-2", recB.hostname)
		require.InDelta(t, 0.025, recB.probabilities["svcA"][http.MethodGet], 1e-9)
		closeEPB()

		// Before A's stalled Acquire completes, A runs runCalculation(): Leadership() must already
		// report not-leader so A skips publishing stale state over B's 0.025.
		time.Sleep(time.Second)
		require.NoError(t, sharedStore.InsertThroughput([]*model.Throughput{
			{Service: "svcA", Operation: http.MethodGet, Count: 1, Probabilities: map[string]struct{}{"0.050000": {}}},
		}))
		synctest.Wait()
		paA.runCalculation()

		node1Store.requireNoPendingWrites(t)
		persisted, err := sharedStore.GetLatestProbabilities()
		require.NoError(t, err)
		require.InDelta(t, 0.025, persisted["svcA"][http.MethodGet], 1e-9)

		// Unblock A's stalled Acquire after B released the lock: because that RPC itself took >60s,
		// Leadership() stays false until the next timely renewal establishes confirmed leadership in a newer term.
		lockA.setFenced(false)
		close(resume)
		synctest.Wait()
		leaderA, termA = epA.Leadership()
		require.False(t, leaderA)
		require.Equal(t, uint64(2), termA)

		time.Sleep(opts.LeaderLeaseRefreshInterval)
		synctest.Wait()
		leaderA, termA = epA.Leadership()
		require.True(t, leaderA)
		require.Equal(t, uint64(3), termA)

		time.Sleep(time.Second)
		require.NoError(t, sharedStore.InsertThroughput([]*model.Throughput{
			{Service: "svcA", Operation: http.MethodGet, Count: 12, Probabilities: map[string]struct{}{"0.025000": {}}},
		}))
		synctest.Wait()
		paA.runCalculation()

		recA2 := node1Store.awaitWrite(t, 2*time.Second)
		require.Equal(t, "node-1", recA2.hostname)
		require.InDelta(t, 0.0125, recA2.probabilities["svcA"][http.MethodGet], 1e-9)

		closeEPA()
	})
}

func TestPostAggregatorLeaseExpiresMidCalculationDoesNotPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &testLockRegistry{}
		lock := &pausingParticipantLock{
			testParticipantLock: testParticipantLock{reg: reg, id: "node-1"},
		}
		opts := newTestAdaptiveOpts(time.Second, 1.0, 0.1)
		opts.LeaderLeaseRefreshInterval = 5 * time.Second
		opts.FollowerLeaseRefreshInterval = 60 * time.Second

		ep, closeEP := startTestElection(t, lock, opts)
		synctest.Wait()
		leader, term := ep.Leadership()
		require.True(t, leader)
		require.Equal(t, uint64(1), term)

		// Park renewal Acquire at t=5s so local lease (59s effective TTL = 60s - 1s Cassandra margin)
		// will expire during runCalculation() between t=58.5s and t=59.5s.
		paused, resume := lock.armNextAcquirePause()
		t.Cleanup(func() {
			select {
			case <-resume:
			default:
				close(resume)
			}
		})
		time.Sleep(opts.LeaderLeaseRefreshInterval)
		synctest.Wait()
		<-paused

		// Advance to t=58.5s (0.5s remaining before 59s effective TTL: Leadership() is still true at entry).
		time.Sleep(opts.FollowerLeaseRefreshInterval - opts.LeaderLeaseRefreshInterval - 1500*time.Millisecond)

		mockStorage := &smocks.Store{}
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return([]*model.Throughput{
			{Service: "svcA", Operation: http.MethodGet, Count: 1, Probabilities: map[string]struct{}{"0.100000": {}}},
		}, nil)
		// First Start() call succeeds while lease is still valid (t=58.5s);
		// second call during runCalculation() crosses t=59.5s so lease expires mid-tick.
		mockStorage.On("GetLatestProbabilities").Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}}, nil).Once()
		mockStorage.On("GetLatestProbabilities").
			Run(func(mock.Arguments) {
				time.Sleep(time.Second)
			}).
			Return(model.ServiceOperationProbabilities{"svcA": {http.MethodGet: 0.05}}, nil).
			Once()

		pa, err := newPostAggregator(opts, "node-1", mockStorage, ep, metrics.NullFactory, zap.NewNop())
		require.NoError(t, err)
		pa.Start()
		// Simulate promotion needing refresh when initial Start() saw non-leader or epoch change.
		pa.leaderSynced = false

		pa.runCalculation()

		mockStorage.AssertNotCalled(t, "InsertProbabilitiesAndQPS", mock.Anything, mock.Anything, mock.Anything)
		mockStorage.AssertExpectations(t)
		close(resume)
		closeEP()
	})
}
