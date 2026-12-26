// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package cassandra

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/jaegertracing/jaeger/internal/storage/cassandra/mocks"
	"github.com/jaegertracing/jaeger/internal/testutils"
)

var (
	localhost    = "localhost"
	samplingLock = "sampling_lock"
)

type cqlLockTest struct {
	session *mocks.Session
	lock    *Lock
}

func withCQLLock(fn func(r *cqlLockTest)) {
	session := &mocks.Session{}
	r := &cqlLockTest{
		session: session,
		lock:    NewLock(session, localhost),
	}
	fn(r)
}

func TestTTLSeconds(t *testing.T) {
	testCases := []struct {
		caption  string
		ttl      time.Duration
		expected int
	}{
		{caption: "zero", ttl: 0, expected: 0},
		{caption: "nanoseconds", ttl: time.Nanosecond, expected: 1},
		{caption: "microseconds", ttl: time.Microsecond, expected: 1},
		{caption: "250ms", ttl: 250 * time.Millisecond, expected: 1},
		{caption: "500ms", ttl: 500 * time.Millisecond, expected: 1},
		{caption: "999ms", ttl: 999 * time.Millisecond, expected: 1},
		{caption: "exactly one second", ttl: time.Second, expected: 1},
		{caption: "1500ms", ttl: 1500 * time.Millisecond, expected: 1},
		{caption: "two seconds", ttl: 2 * time.Second, expected: 2},
		{caption: "2500ms", ttl: 2500 * time.Millisecond, expected: 2},
		{caption: "negative sub-second", ttl: -500 * time.Millisecond, expected: -1},
		{caption: "negative one second", ttl: -time.Second, expected: -1},
		{caption: "negative 1500ms", ttl: -1500 * time.Millisecond, expected: -1},
	}
	for _, tc := range testCases {
		t.Run(tc.caption, func(t *testing.T) {
			assert.Equal(t, tc.expected, ttlSeconds(tc.ttl))
		})
	}
}

func TestExtendLease(t *testing.T) {
	testCases := []struct {
		caption        string
		ttl            time.Duration
		expectedTTLSec int
		applied        bool
		errScan        error
		expectedErrMsg string
	}{
		{
			caption:        "cassandra error",
			ttl:            time.Second * 60,
			expectedTTLSec: 60,
			applied:        false,
			errScan:        errors.New("Failed to update lock"),
			expectedErrMsg: "Failed to update lock",
		},
		{
			caption:        "successfully extended lease",
			ttl:            time.Second * 60,
			expectedTTLSec: 60,
			applied:        true,
			errScan:        nil,
			expectedErrMsg: "",
		},
		{
			caption:        "failed to extend lease",
			ttl:            time.Second * 60,
			expectedTTLSec: 60,
			applied:        false,
			errScan:        nil,
			expectedErrMsg: "this host does not own the resource lock",
		},
		{
			caption:        "positive sub-second ttl is rounded up",
			ttl:            500 * time.Millisecond,
			expectedTTLSec: 1,
			applied:        true,
			errScan:        nil,
			expectedErrMsg: "",
		},
		{
			caption:        "fractional ttl above one second is truncated",
			ttl:            1500 * time.Millisecond,
			expectedTTLSec: 1,
			applied:        true,
			errScan:        nil,
			expectedErrMsg: "",
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			withCQLLock(func(s *cqlLockTest) {
				query := &mocks.Query{}
				query.On("ScanCAS", mock.Anything).Return(testCase.applied, testCase.errScan)

				s.session.On(
					"Query",
					mock.AnythingOfType("string"),
					[]any{
						testCase.expectedTTLSec,
						localhost,
						samplingLock,
						localhost,
					},
				).Return(query)
				err := s.lock.extendLease(samplingLock, testCase.ttl)
				if testCase.expectedErrMsg == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, testCase.expectedErrMsg)
				}
			})
		})
	}
}

func TestAcquire(t *testing.T) {
	testCases := []struct {
		caption           string
		ttl               time.Duration
		expectedTTLSec    int
		insertLockApplied bool
		retVals           []string
		acquired          bool
		updateLockApplied bool
		errScan           error
		expectedErrMsg    string
	}{
		{
			caption:           "cassandra error",
			ttl:               0,
			expectedTTLSec:    60,
			insertLockApplied: false,
			retVals:           []string{"", ""},
			acquired:          false,
			errScan:           errors.New("Failed to create lock"),
			expectedErrMsg:    "failed to acquire resource lock due to cassandra error: Failed to create lock",
		},
		{
			caption:           "successfully created lock",
			ttl:               0,
			expectedTTLSec:    60,
			insertLockApplied: true,
			acquired:          true,
			retVals:           []string{samplingLock, localhost},
			errScan:           nil,
			expectedErrMsg:    "",
		},
		{
			caption:           "lock already exists and belongs to localhost",
			ttl:               0,
			expectedTTLSec:    60,
			insertLockApplied: false,
			acquired:          true,
			retVals:           []string{samplingLock, localhost},
			updateLockApplied: true,
			errScan:           nil,
			expectedErrMsg:    "",
		},
		{
			caption:           "lock already exists and belongs to localhost but is lost",
			ttl:               0,
			expectedTTLSec:    60,
			insertLockApplied: false,
			acquired:          false,
			retVals:           []string{samplingLock, localhost},
			updateLockApplied: false,
			errScan:           nil,
			expectedErrMsg:    "failed to extend lease on resource lock: this host does not own the resource lock",
		},
		{
			caption:           "failed to acquire lock",
			ttl:               0,
			expectedTTLSec:    60,
			insertLockApplied: false,
			acquired:          false,
			retVals:           []string{samplingLock, "otherhost"},
			errScan:           nil,
			expectedErrMsg:    "",
		},
		{
			caption:           "positive sub-second ttl is rounded up",
			ttl:               500 * time.Millisecond,
			expectedTTLSec:    1,
			insertLockApplied: true,
			acquired:          true,
			retVals:           []string{samplingLock, localhost},
			errScan:           nil,
			expectedErrMsg:    "",
		},
		{
			caption:           "fractional ttl above one second is truncated",
			ttl:               1500 * time.Millisecond,
			expectedTTLSec:    1,
			insertLockApplied: true,
			acquired:          true,
			retVals:           []string{samplingLock, localhost},
			errScan:           nil,
			expectedErrMsg:    "",
		},
		{
			caption:           "normal ttl",
			ttl:               30 * time.Second,
			expectedTTLSec:    30,
			insertLockApplied: true,
			acquired:          true,
			retVals:           []string{samplingLock, localhost},
			errScan:           nil,
			expectedErrMsg:    "",
		},
		{
			caption:           "lock already exists with sub-second ttl",
			ttl:               500 * time.Millisecond,
			expectedTTLSec:    1,
			insertLockApplied: false,
			acquired:          true,
			retVals:           []string{samplingLock, localhost},
			updateLockApplied: true,
			errScan:           nil,
			expectedErrMsg:    "",
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			withCQLLock(func(s *cqlLockTest) {
				assignPtr := func(vals ...string) any {
					return mock.MatchedBy(func(args []any) bool {
						if len(args) != len(vals) {
							return false
						}
						for i, arg := range args {
							ptr, ok := arg.(*string)
							if !ok {
								return false
							}
							*ptr = vals[i]
						}
						return true
					})
				}
				firstQuery := &mocks.Query{}
				firstQuery.On("ScanCAS", assignPtr(testCase.retVals...)).
					Return(testCase.insertLockApplied, testCase.errScan)
				secondQuery := &mocks.Query{}
				secondQuery.On("ScanCAS", mock.Anything).Return(testCase.updateLockApplied, nil)

				s.session.On("Query", stringMatcher("INSERT INTO leases"), []any{samplingLock, localhost, testCase.expectedTTLSec}).Return(firstQuery)
				s.session.On("Query", stringMatcher("UPDATE leases"), []any{testCase.expectedTTLSec, localhost, samplingLock, localhost}).Return(secondQuery)
				acquired, err := s.lock.Acquire(samplingLock, testCase.ttl)
				if testCase.expectedErrMsg == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, testCase.expectedErrMsg)
				}

				assert.Equal(t, testCase.acquired, acquired)
			})
		})
	}
}

func TestForfeit(t *testing.T) {
	testCases := []struct {
		caption        string
		applied        bool
		errScan        error
		expectedErrMsg string
	}{
		{
			caption:        "cassandra error",
			applied:        false,
			errScan:        errors.New("Failed to delete lock"),
			expectedErrMsg: "failed to forfeit resource lock due to cassandra error: Failed to delete lock",
		},
		{
			caption:        "successfully forfeited lock",
			applied:        true,
			errScan:        nil,
			expectedErrMsg: "",
		},
		{
			caption:        "failed to delete lock",
			applied:        false,
			errScan:        nil,
			expectedErrMsg: "failed to forfeit resource lock: this host does not own the resource lock",
		},
	}
	for _, tc := range testCases {
		testCase := tc // capture loop var
		t.Run(testCase.caption, func(t *testing.T) {
			withCQLLock(func(s *cqlLockTest) {
				query := &mocks.Query{}
				query.On("ScanCAS", mock.MatchedBy(func(dest []any) bool {
					return len(dest) == 1
				})).Return(testCase.applied, testCase.errScan)

				s.session.On("Query", mock.AnythingOfType("string"), []any{samplingLock, localhost}).Return(query)
				applied, err := s.lock.Forfeit(samplingLock)
				if testCase.expectedErrMsg == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, testCase.expectedErrMsg)
				}
				assert.Equal(t, testCase.applied, applied)
			})
		})
	}
}

// stringMatcher can match a string argument when it contains a specific substring q
func stringMatcher(q string) any {
	matchFunc := func(s string) bool {
		return strings.Contains(s, q)
	}
	return mock.MatchedBy(matchFunc)
}

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}
