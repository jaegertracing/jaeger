// Copyright (c) 2021 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package adaptive

import (
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	epmocks "github.com/jaegertracing/jaeger/internal/leaderelection/mocks"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/mocks"
	samplingmodel "github.com/jaegertracing/jaeger/internal/storage/v1/api/samplingstore/model"
)

func TestAggregator(t *testing.T) {
	// synctest gives the aggregation loop a fake clock, so the tick is triggered
	// deterministically instead of waiting for one and hoping it landed.
	synctest.Test(t, func(t *testing.T) {
		metricsFactory := metricstest.NewFactory(0)

		mockStorage := &mocks.Store{}
		mockStorage.On("InsertThroughput", mock.AnythingOfType("[]*model.Throughput")).Return(nil)
		// Start() initializes the post-aggregator's throughput buckets, and its
		// calculation loop saves probabilities back once this host is leader. Both
		// read through the store, so both need stubbing or the mock panics.
		mockStorage.On("GetThroughput", mock.Anything, mock.Anything).Return(nil, nil)
		mockStorage.On("GetLatestProbabilities").Return(nil, nil)
		mockStorage.On("InsertProbabilitiesAndQPS", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		mockEP := &epmocks.ElectionParticipant{}
		mockEP.On("Start").Return(nil)
		mockEP.On("Close").Return(nil)
		mockEP.On("Leadership").Return(true, uint64(1))
		testOpts := Options{
			TargetSamplesPerSecond: 1.0,
			CalculationInterval:    1 * time.Second,
			AggregationBuckets:     1,
			BucketsForCalculation:  1,
		}
		logger := zap.NewNop()

		a, err := NewAggregator(testOpts, logger, metricsFactory, mockEP, mockStorage)
		require.NoError(t, err)
		a.RecordThroughput("A", http.MethodGet, model.SamplerTypeProbabilistic, 0.001)
		a.RecordThroughput("B", http.MethodPost, model.SamplerTypeProbabilistic, 0.001)
		a.RecordThroughput("C", http.MethodGet, model.SamplerTypeProbabilistic, 0.001)
		a.RecordThroughput("A", http.MethodPost, model.SamplerTypeProbabilistic, 0.001)
		a.RecordThroughput("A", http.MethodGet, model.SamplerTypeProbabilistic, 0.001)
		a.RecordThroughput("A", http.MethodGet, model.SamplerTypeLowerBound, 0.001)

		a.Start()
		defer a.Close()

		// Advance past exactly one aggregation tick. Inside the bubble this is
		// instant, and synctest.Wait blocks until the loop goroutine has finished
		// handling the tick, so the counters below cannot be read mid-update.
		time.Sleep(testOpts.CalculationInterval + time.Millisecond)
		synctest.Wait()

		metricsFactory.AssertCounterMetrics(t, []metricstest.ExpectedMetric{
			{Name: "sampling_operations", Value: 4},
			{Name: "sampling_services", Value: 3},
		}...)
	})
}

func TestIncrementThroughput(t *testing.T) {
	metricsFactory := metricstest.NewFactory(0)
	mockStorage := &mocks.Store{}
	mockEP := &epmocks.ElectionParticipant{}
	testOpts := Options{
		TargetSamplesPerSecond: 1.0,
		CalculationInterval:    1 * time.Second,
		AggregationBuckets:     1,
		BucketsForCalculation:  1,
	}
	logger := zap.NewNop()
	a, err := NewAggregator(testOpts, logger, metricsFactory, mockEP, mockStorage)
	require.NoError(t, err)
	// 20 different probabilities
	for i := range 20 {
		a.RecordThroughput("A", http.MethodGet, model.SamplerTypeProbabilistic, 0.001*float64(i))
	}
	assert.Len(t, a.(*aggregator).currentThroughput["A"][http.MethodGet].Probabilities, 10)

	a, err = NewAggregator(testOpts, logger, metricsFactory, mockEP, mockStorage)
	require.NoError(t, err)
	// 20 of the same probabilities
	for range 20 {
		a.RecordThroughput("A", http.MethodGet, model.SamplerTypeProbabilistic, 0.001)
	}
	assert.Len(t, a.(*aggregator).currentThroughput["A"][http.MethodGet].Probabilities, 1)
}

func TestLowerboundThroughput(t *testing.T) {
	metricsFactory := metricstest.NewFactory(0)
	mockStorage := &mocks.Store{}
	mockEP := &epmocks.ElectionParticipant{}
	testOpts := Options{
		TargetSamplesPerSecond: 1.0,
		CalculationInterval:    1 * time.Second,
		AggregationBuckets:     1,
		BucketsForCalculation:  1,
	}
	logger := zap.NewNop()

	a, err := NewAggregator(testOpts, logger, metricsFactory, mockEP, mockStorage)
	require.NoError(t, err)
	a.RecordThroughput("A", http.MethodGet, model.SamplerTypeLowerBound, 0.001)
	assert.EqualValues(t, 0, a.(*aggregator).currentThroughput["A"][http.MethodGet].Count)
	assert.Empty(t, a.(*aggregator).currentThroughput["A"][http.MethodGet].Probabilities["0.001000"])
}

func TestRecordThroughput(t *testing.T) {
	metricsFactory := metricstest.NewFactory(0)
	mockStorage := &mocks.Store{}
	mockEP := &epmocks.ElectionParticipant{}
	testOpts := Options{
		TargetSamplesPerSecond: 1.0,
		CalculationInterval:    1 * time.Second,
		AggregationBuckets:     1,
		BucketsForCalculation:  1,
	}
	logger := zap.NewNop()
	a, err := NewAggregator(testOpts, logger, metricsFactory, mockEP, mockStorage)
	require.NoError(t, err)

	// Testing non-root span
	span := &model.Span{References: []model.SpanRef{{SpanID: model.NewSpanID(1), RefType: model.ChildOf}}}
	a.HandleRootSpan(span)
	require.Empty(t, a.(*aggregator).currentThroughput)

	// Testing span with service name but no operation
	span.References = []model.SpanRef{}
	span.Process = &model.Process{
		ServiceName: "A",
	}
	a.HandleRootSpan(span)
	require.Empty(t, a.(*aggregator).currentThroughput)

	// Testing span with service name and operation but no probabilistic sampling tags
	span.OperationName = http.MethodGet
	a.HandleRootSpan(span)
	require.Empty(t, a.(*aggregator).currentThroughput)

	// Testing span with service name, operation, and probabilistic sampling tags
	span.Tags = model.KeyValues{
		model.String("sampler.type", "probabilistic"),
		model.String("sampler.param", "0.001"),
	}
	a.HandleRootSpan(span)
	assert.EqualValues(t, 1, a.(*aggregator).currentThroughput["A"][http.MethodGet].Count)
}

func TestRecordThroughputFunc(t *testing.T) {
	metricsFactory := metricstest.NewFactory(0)
	mockStorage := &mocks.Store{}
	mockEP := &epmocks.ElectionParticipant{}
	logger := zap.NewNop()
	testOpts := Options{
		TargetSamplesPerSecond: 1.0,
		CalculationInterval:    1 * time.Second,
		AggregationBuckets:     1,
		BucketsForCalculation:  1,
	}

	a, err := NewAggregator(testOpts, logger, metricsFactory, mockEP, mockStorage)
	require.NoError(t, err)

	// Testing non-root span
	span := &model.Span{References: []model.SpanRef{{SpanID: model.NewSpanID(1), RefType: model.ChildOf}}}
	a.HandleRootSpan(span)
	require.Empty(t, a.(*aggregator).currentThroughput)

	// Testing span with service name but no operation
	span.References = []model.SpanRef{}
	span.Process = &model.Process{
		ServiceName: "A",
	}
	a.HandleRootSpan(span)
	require.Empty(t, a.(*aggregator).currentThroughput)

	// Testing span with service name and operation but no probabilistic sampling tags
	span.OperationName = http.MethodGet
	a.HandleRootSpan(span)
	require.Empty(t, a.(*aggregator).currentThroughput)

	// Testing span with service name, operation, and probabilistic sampling tags
	span.Tags = model.KeyValues{
		model.String("sampler.type", "probabilistic"),
		model.String("sampler.param", "0.001"),
	}
	a.HandleRootSpan(span)
	assert.EqualValues(t, 1, a.(*aggregator).currentThroughput["A"][http.MethodGet].Count)
}

func TestGetSamplerParams(t *testing.T) {
	logger := zap.NewNop()

	tests := []struct {
		tags          model.KeyValues
		expectedType  model.SamplerType
		expectedParam float64
	}{
		{
			tags: model.KeyValues{
				model.String("sampler.type", "probabilistic"),
				model.String("sampler.param", "1e-05"),
			},
			expectedType:  model.SamplerTypeProbabilistic,
			expectedParam: 0.00001,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "probabilistic"),
				model.Float64("sampler.param", 0.10404450002098709),
			},
			expectedType:  model.SamplerTypeProbabilistic,
			expectedParam: 0.10404450002098709,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "probabilistic"),
				model.String("sampler.param", "0.10404450002098709"),
			},
			expectedType:  model.SamplerTypeProbabilistic,
			expectedParam: 0.10404450002098709,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "probabilistic"),
				model.Int64("sampler.param", 1),
			},
			expectedType:  model.SamplerTypeProbabilistic,
			expectedParam: 1.0,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "ratelimiting"),
				model.String("sampler.param", "1"),
			},
			expectedType:  model.SamplerTypeRateLimiting,
			expectedParam: 1,
		},
		{
			tags: model.KeyValues{
				model.Float64("sampler.type", 1.5),
			},
			expectedType:  model.SamplerTypeUnrecognized,
			expectedParam: 0,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "probabilistic"),
			},
			expectedType:  model.SamplerTypeUnrecognized,
			expectedParam: 0,
		},
		{
			tags:          model.KeyValues{},
			expectedType:  model.SamplerTypeUnrecognized,
			expectedParam: 0,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "lowerbound"),
				model.String("sampler.param", "1"),
			},
			expectedType:  model.SamplerTypeLowerBound,
			expectedParam: 1,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "lowerbound"),
				model.Int64("sampler.param", 1),
			},
			expectedType:  model.SamplerTypeLowerBound,
			expectedParam: 1,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "lowerbound"),
				model.Float64("sampler.param", 0.5),
			},
			expectedType:  model.SamplerTypeLowerBound,
			expectedParam: 0.5,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "lowerbound"),
				model.String("sampler.param", "not_a_number"),
			},
			expectedType:  model.SamplerTypeUnrecognized,
			expectedParam: 0,
		},
		{
			tags: model.KeyValues{
				model.String("sampler.type", "not_a_type"),
				model.String("sampler.param", "not_a_number"),
			},
			expectedType:  model.SamplerTypeUnrecognized,
			expectedParam: 0,
		},
	}

	for i, test := range tests {
		tt := test
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			span := &model.Span{}
			span.Tags = tt.tags
			actualType, actualParam := getSamplerParams(span, logger)
			assert.Equal(t, tt.expectedType, actualType)
			assert.InDelta(t, tt.expectedParam, actualParam, 0.01)
		})
	}
}

type blockingSamplingStore struct {
	blockOp string
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu       sync.Mutex
	inserted [][]*samplingmodel.Throughput
}

func (s *blockingSamplingStore) maybeBlock(op string) {
	if s.blockOp != op || !s.armed.Load() {
		return
	}
	s.once.Do(func() { close(s.entered) })
	<-s.release
}

func (s *blockingSamplingStore) InsertThroughput(throughput []*samplingmodel.Throughput) error {
	s.maybeBlock("InsertThroughput")
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]*samplingmodel.Throughput, len(throughput))
	copy(copied, throughput)
	s.inserted = append(s.inserted, copied)
	return nil
}

func (s *blockingSamplingStore) GetThroughput(_, _ time.Time) ([]*samplingmodel.Throughput, error) {
	s.maybeBlock("GetThroughput")
	return nil, nil
}

func (s *blockingSamplingStore) InsertProbabilitiesAndQPS(string, samplingmodel.ServiceOperationProbabilities, samplingmodel.ServiceOperationQPS) error {
	s.maybeBlock("InsertProbabilitiesAndQPS")
	return nil
}

func (*blockingSamplingStore) GetLatestProbabilities() (samplingmodel.ServiceOperationProbabilities, error) {
	return nil, nil
}

func TestRecordThroughputDoesNotBlockDuringStorageIO(t *testing.T) {
	for _, blockOp := range []string{"InsertThroughput", "GetThroughput", "InsertProbabilitiesAndQPS"} {
		t.Run(blockOp, func(t *testing.T) {
			store := &blockingSamplingStore{
				blockOp: blockOp,
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			var releaseOnce sync.Once
			releaseStorage := func() {
				releaseOnce.Do(func() { close(store.release) })
			}

			mockEP := &epmocks.ElectionParticipant{}
			mockEP.On("Leadership").Return(true, uint64(1))

			opts := Options{
				TargetSamplesPerSecond: 1.0,
				CalculationInterval:    10 * time.Millisecond,
				AggregationBuckets:     1,
				BucketsForCalculation:  1,
			}
			agg, err := NewAggregator(opts, zap.NewNop(), metricstest.NewFactory(0), mockEP, store)
			require.NoError(t, err)

			agg.RecordThroughput("svc-before", http.MethodGet, model.SamplerTypeProbabilistic, 0.5)
			agg.Start()
			// Register Close before releaseStorage so LIFO cleanup unblocks storage I/O first.
			t.Cleanup(func() { require.NoError(t, agg.Close()) })
			t.Cleanup(releaseStorage)
			store.armed.Store(true)

			select {
			case <-store.entered:
			case <-time.After(time.Second):
				t.Fatalf("timed out waiting for %s to start", blockOp)
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				agg.RecordThroughput("svc-during", http.MethodPost, model.SamplerTypeProbabilistic, 0.5)
			}()
			t.Cleanup(func() {
				releaseStorage()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("timed out waiting for RecordThroughput goroutine to exit")
				}
			})

			select {
			case <-done:
			case <-time.After(100 * time.Millisecond):
				t.Fatalf("RecordThroughput blocked waiting on aggregator.Mutex while %s is in flight", blockOp)
			}

			releaseStorage()

			// Verify svc-before is persisted in an earlier batch than svc-during,
			// with each record appearing exactly once and Count == 1.
			require.Eventually(t, func() bool {
				store.mu.Lock()
				defer store.mu.Unlock()
				for _, batch := range store.inserted {
					for _, tp := range batch {
						if tp.Service == "svc-during" {
							return true
						}
					}
				}
				return false
			}, time.Second, 5*time.Millisecond)

			store.mu.Lock()
			var (
				beforeBatchIdx, duringBatchIdx       = -1, -1
				beforeOccurrences, duringOccurrences int
				beforeCount, duringCount             int64
			)
			for batchIdx, batch := range store.inserted {
				for _, tp := range batch {
					switch tp.Service {
					case "svc-before":
						if beforeBatchIdx == -1 {
							beforeBatchIdx = batchIdx
						}
						beforeOccurrences++
						beforeCount += tp.Count
					case "svc-during":
						if duringBatchIdx == -1 {
							duringBatchIdx = batchIdx
						}
						duringOccurrences++
						duringCount += tp.Count
					default:
						t.Fatalf("unexpected service %q", tp.Service)
					}
				}
			}
			store.mu.Unlock()

			require.Equal(t, 0, beforeBatchIdx)
			require.Greater(t, duringBatchIdx, beforeBatchIdx)
			require.Equal(t, 1, beforeOccurrences)
			require.Equal(t, 1, duringOccurrences)
			require.EqualValues(t, 1, beforeCount)
			require.EqualValues(t, 1, duringCount)
		})
	}
}
