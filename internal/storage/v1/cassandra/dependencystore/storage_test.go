// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package dependencystore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/metricstest"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra"
	casmetrics "github.com/jaegertracing/jaeger/internal/storage/cassandra/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	"github.com/jaegertracing/jaeger/internal/storage/v1/api/dependencystore"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

type depStorageTest struct {
	session   *mocks.Session
	logger    *zap.Logger
	logBuffer *testutils.Buffer
	storage   *DependencyStore
}

func withDepStore(version Version, fn func(s *depStorageTest)) {
	session := &mocks.Session{}
	logger, logBuffer := testutils.NewLogger()
	metricsFactory := metricstest.NewFactory(time.Second)
	defer metricsFactory.Stop()
	store, _ := NewDependencyStore(session, metricsFactory, logger, version)
	s := &depStorageTest{
		session:   session,
		logger:    logger,
		logBuffer: logBuffer,
		storage:   store,
	}
	fn(s)
}

var (
	_ dependencystore.Reader = &DependencyStore{} // check API conformance
	_ dependencystore.Writer = &DependencyStore{} // check API conformance
)

func TestVersionIsValid(t *testing.T) {
	assert.True(t, V1.IsValid())
	assert.True(t, V2.IsValid())
	assert.False(t, versionEnumEnd.IsValid())
}

func TestInvalidVersion(t *testing.T) {
	_, err := NewDependencyStore(&mocks.Session{}, metrics.NullFactory, zap.NewNop(), versionEnumEnd)
	require.Error(t, err)
}

func TestDependencyStoreWrite(t *testing.T) {
	testCases := []struct {
		caption string
		version Version
	}{
		{
			caption: "V1",
			version: V1,
		},
		{
			caption: "V2",
			version: V2,
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			withDepStore(testCase.version, func(s *depStorageTest) {
				query := &mocks.Query{}
				query.On("Exec").Return(nil)

				var args []any
				captureArgs := mock.MatchedBy(func(v []any) bool {
					args = v
					return true
				})

				s.session.On("Query", mock.AnythingOfType("string"), captureArgs).Return(query)

				ts := time.Date(2017, time.January, 24, 11, 15, 17, 12345, time.UTC)
				dependencies := []model.DependencyLink{
					{
						Parent:    "a",
						Child:     "b",
						CallCount: 42,
						Source:    model.JaegerDependencyLinkSource,
					},
				}
				err := s.storage.WriteDependencies(ts, dependencies)
				require.NoError(t, err)

				assert.Len(t, args, 3)
				if d, ok := args[0].(time.Time); ok {
					assert.Equal(t, ts, d)
				} else {
					assert.Fail(t, "expecting first arg as time.Time", "received: %+v", args)
				}
				if testCase.version == V2 {
					if d, ok := args[1].(time.Time); ok {
						assert.Equal(t, time.Date(2017, time.January, 24, 0, 0, 0, 0, time.UTC), d)
					} else {
						assert.Fail(t, "expecting second arg as time", "received: %+v", args)
					}
				} else {
					if d, ok := args[1].(time.Time); ok {
						assert.Equal(t, ts, d)
					} else {
						assert.Fail(t, "expecting second arg as time.Time", "received: %+v", args)
					}
				}
				if d, ok := args[2].([]Dependency); ok {
					assert.Equal(t, []Dependency{
						{
							Parent:    "a",
							Child:     "b",
							CallCount: 42,
							Source:    "jaeger",
						},
					}, d)
				} else {
					assert.Fail(t, "expecting third arg as []Dependency", "received: %+v", args)
				}
			})
		})
	}
}

func TestDependencyStoreGetDependencies(t *testing.T) {
	testCases := []struct {
		caption       string
		queryError    error
		expectedError string
		expectedLogs  []string
		version       Version
	}{
		{
			caption: "success V1",
			version: V1,
		},
		{
			caption: "success V2",
			version: V2,
		},
		{
			caption:       "failure V1",
			queryError:    errors.New("query error"),
			expectedError: "error reading dependencies from storage: query error",
			expectedLogs: []string{
				"Failure to read Dependencies",
			},
			version: V1,
		},
		{
			caption:       "failure V2",
			queryError:    errors.New("query error"),
			expectedError: "error reading dependencies from storage: query error",
			expectedLogs: []string{
				"Failure to read Dependencies",
			},
			version: V2,
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			withDepStore(testCase.version, func(s *depStorageTest) {
				scanMatcher := func() any {
					deps := [][]Dependency{
						{
							{Parent: "a", Child: "b", CallCount: 1},
							{Parent: "b", Child: "c", CallCount: 1},
						},
						{
							{Parent: "a", Child: "b", CallCount: 1},
							{Parent: "b", Child: "c", CallCount: 1},
						},
					}
					scanFunc := func(args []any) bool {
						if len(deps) == 0 {
							return false
						}
						for _, arg := range args {
							if ptr, ok := arg.(*[]Dependency); ok {
								*ptr = deps[0]
								break
							}
						}
						deps = deps[1:]
						return true
					}
					return mock.MatchedBy(scanFunc)
				}

				iter := &mocks.Iterator{}
				iter.On("Scan", scanMatcher()).Return(true)
				iter.On("Scan", matchEverything()).Return(false)
				iter.On("Close").Return(testCase.queryError)

				query := &mocks.Query{}
				query.On("Exec").Return(nil)
				query.On("Consistency", cassandra.One).Return(query)
				query.On("Iter").Return(iter)

				s.session.On("Query", mock.AnythingOfType("string"), matchEverything()).Return(query)

				deps, err := s.storage.GetDependencies(context.Background(), time.Now(), 48*time.Hour)

				if testCase.expectedError == "" {
					require.NoError(t, err)
					expected := []model.DependencyLink{
						{Parent: "a", Child: "b", CallCount: 1, Source: model.JaegerDependencyLinkSource},
						{Parent: "b", Child: "c", CallCount: 1, Source: model.JaegerDependencyLinkSource},
						{Parent: "a", Child: "b", CallCount: 1, Source: model.JaegerDependencyLinkSource},
						{Parent: "b", Child: "c", CallCount: 1, Source: model.JaegerDependencyLinkSource},
					}
					assert.Equal(t, expected, deps)
				} else {
					require.EqualError(t, err, testCase.expectedError)
				}
				for _, expectedLog := range testCase.expectedLogs {
					assert.Contains(t, s.logBuffer.String(), expectedLog, "Log must contain %s, but was %s", expectedLog, s.logBuffer.String())
				}
				if len(testCase.expectedLogs) == 0 {
					assert.Empty(t, s.logBuffer.String())
				}
			})
		})
	}
}

func TestDependencyStoreGetDependenciesTimeRange(t *testing.T) {
	const lookback = time.Hour
	day := time.Date(2017, time.January, 25, 0, 0, 0, 0, time.UTC)
	testCases := []struct {
		name     string
		endTs    time.Time
		expected time.Time
		buckets  []time.Time
	}{
		{
			name:     "a whole millisecond is unchanged",
			endTs:    day,
			expected: day,
			buckets:  []time.Time{day.Add(-tsBucket)},
		},
		{
			name:     "one nanosecond into a millisecond",
			endTs:    day.Add(time.Nanosecond),
			expected: day.Add(time.Millisecond),
			buckets:  []time.Time{day.Add(-tsBucket), day},
		},
		{
			name:     "the last nanosecond of a day",
			endTs:    day.Add(-time.Nanosecond),
			expected: day,
			buckets:  []time.Time{day.Add(-tsBucket)},
		},
	}
	for _, version := range []Version{V1, V2} {
		for _, tc := range testCases {
			t.Run(fmt.Sprintf("V%d/%s", version+1, tc.name), func(t *testing.T) {
				withDepStore(version, func(s *depStorageTest) {
					iter := &mocks.Iterator{}
					iter.On("Scan", matchEverything()).Return(false)
					iter.On("Close").Return(nil)
					query := &mocks.Query{}
					query.On("Consistency", cassandra.One).Return(query)
					query.On("Iter").Return(iter)
					statement := "SELECT ts, dependencies FROM dependencies WHERE ts_index >= ? AND ts_index < ?"
					if version == V2 {
						statement = "SELECT ts, dependencies FROM dependencies_v2 WHERE ts_bucket IN ? AND ts >= ? AND ts < ?"
					}
					var args []any
					s.session.On("Query", statement, mock.MatchedBy(func(v []any) bool {
						args = v
						return true
					})).Return(query)

					_, err := s.storage.GetDependencies(context.Background(), tc.endTs, lookback)
					require.NoError(t, err)

					expected := []any{tc.endTs.Add(-lookback), tc.expected}
					if version == V2 {
						expected = append([]any{tc.buckets}, expected...)
					}
					assert.Equal(t, expected, args)
				})
			})
		}
	}
}

func TestDependencyStoreGetDependenciesEmptyTimeRange(t *testing.T) {
	// Rounding would turn each of these ranges into the millisecond that contains the instant.
	endTs := time.Date(2017, time.January, 25, 0, 0, 0, 1, time.UTC)
	for _, version := range []Version{V1, V2} {
		for _, lookback := range []time.Duration{0, -time.Nanosecond} {
			t.Run(fmt.Sprintf("V%d/%s", version+1, lookback), func(t *testing.T) {
				withDepStore(version, func(s *depStorageTest) {
					deps, err := s.storage.GetDependencies(context.Background(), endTs, lookback)
					require.NoError(t, err)
					assert.Empty(t, deps)
					s.session.AssertNotCalled(t, "Query", mock.Anything, mock.Anything)
				})
			})
		}
	}
}

func TestGetBuckets(t *testing.T) {
	var (
		start    = time.Date(2017, time.January, 24, 11, 15, 17, 12345, time.UTC)
		end      = time.Date(2017, time.January, 26, 11, 15, 17, 12345, time.UTC)
		expected = []time.Time{
			time.Date(2017, time.January, 24, 0, 0, 0, 0, time.UTC),
			time.Date(2017, time.January, 25, 0, 0, 0, 0, time.UTC),
			time.Date(2017, time.January, 26, 0, 0, 0, 0, time.UTC),
		}
	)
	assert.Equal(t, expected, getBuckets(start, end))
}

func matchEverything() any {
	return mock.MatchedBy(func([]any) bool { return true })
}

func TestDependencyStore_UnsupportedVersion(t *testing.T) {
	logger := zap.NewNop()
	metricsFactory := metrics.NullFactory
	session := &mocks.Session{}

	store := &DependencyStore{
		session:                  session,
		dependenciesTableMetrics: casmetrics.NewTable(metricsFactory, "dependencies"),
		logger:                   logger,
		version:                  Version(999),
	}

	deps := []model.DependencyLink{
		{Parent: "parent", Child: "child", CallCount: 1},
	}

	err := store.WriteDependencies(time.Now(), deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported schema version")

	_, err = store.GetDependencies(context.Background(), time.Now(), time.Hour)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported schema version")
}
