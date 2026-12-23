// Copyright (c) 2019 The Jaeger Authors.
// Copyright (c) 2017 Uber Technologies, Inc.
// SPDX-License-Identifier: Apache-2.0

package spanstore

import (
	"github.com/stretchr/testify/mock"
)

func matchOnce() any {
	return matchOnceWithSideEffect(nil)
}

func matchOnceWithSideEffect(fn func(v []any)) any {
	var matched bool
	return mock.MatchedBy(func(v []any) bool {
		if matched {
			return false
		}
		matched = true
		if fn != nil {
			fn(v)
		}
		return true
	})
}
