// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSnapshotInvariant_NestedQueriesHaveIgnoreUnmapped walks every JSON file in
// testdata/ and fixtures/ and asserts that every "nested" query object contains
// "ignore_unmapped": true.
//
// This is a structural regression guard for issue #3900: every nested query the
// reader emits must carry ignore_unmapped:true so that queries against an index
// without a nested mapping at "tags", "process.tags", or "logs.fields" return
// empty results rather than HTTP 400. If a snapshot is regenerated after a code
// change that removes or omits the flag, this test fails and makes the regression
// visible immediately — without requiring a live Elasticsearch backend.
func TestSnapshotInvariant_NestedQueriesHaveIgnoreUnmapped(t *testing.T) {
	dirs := []string{"testdata", "fixtures"}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || filepath.Ext(d.Name()) != ".json" {
				return nil
			}
			t.Run(path, func(t *testing.T) {
				data, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				// A snapshot may be a single object or an array of objects; unmarshal
				// into any to handle both shapes.
				var root any
				require.NoError(t, json.Unmarshal(data, &root))
				violations := collectNestedViolations(root, path)
				for _, v := range violations {
					assert.Fail(t, v)
				}
			})
			return nil
		})
		require.NoError(t, err, "walking directory %s", dir)
	}
}

// collectNestedViolations walks the JSON tree rooted at node and returns a
// description for each "nested" object that is missing "ignore_unmapped": true.
// The path argument is included in each message for context.
func collectNestedViolations(node any, location string) []string {
	var violations []string
	walkJSON(node, func(key string, val any) {
		if key != "nested" {
			return
		}
		obj, ok := val.(map[string]any)
		if !ok {
			return
		}
		ignoreUnmapped, exists := obj["ignore_unmapped"]
		if !exists {
			violations = append(violations, fmt.Sprintf(
				"%s: found a \"nested\" query without \"ignore_unmapped\" key; "+
					"add .IgnoreUnmapped(true) at the call site that generates this nested query "+
					"(fix for issue #3900)", location))
			return
		}
		if ignoreUnmapped != true {
			violations = append(violations, fmt.Sprintf(
				"%s: found a \"nested\" query with \"ignore_unmapped\": %v (want true); "+
					"set .IgnoreUnmapped(true) at the call site (fix for issue #3900)",
				location, ignoreUnmapped))
		}
	})
	return violations
}

// walkJSON recursively visits every key-value pair in the JSON tree, calling fn
// for each map key alongside its value. It handles map[string]any and []any.
func walkJSON(node any, fn func(key string, val any)) {
	switch v := node.(type) {
	case map[string]any:
		for key, val := range v {
			fn(key, val)
			walkJSON(val, fn)
		}
	case []any:
		for _, item := range v {
			walkJSON(item, fn)
		}
	}
}
