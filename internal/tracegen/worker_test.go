// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracegen

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func Test_SimulateTraces(t *testing.T) {
	tests := []struct {
		name  string
		pause time.Duration
	}{
		{
			name:  "no pause",
			pause: 0,
		},
		{
			name:  "with pause",
			pause: time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			logger, buf := testutils.NewLogger()
			tp := sdktrace.NewTracerProvider()
			tracers := []trace.Tracer{tp.Tracer("stdout")}
			wg := sync.WaitGroup{}
			wg.Add(1)
			var running uint32 = 1
			workerID := 7
			numTraces := 7
			worker := &worker{
				logger:  logger,
				tracers: tracers,
				wg:      &wg,
				id:      workerID,
				running: &running,
				Config: Config{
					Traces:     numTraces,
					Duration:   time.Second,
					Pause:      tt.pause,
					Service:    "stdout",
					Debug:      true,
					Firehose:   true,
					ChildSpans: 1,
				},
			}
			expectedOutput := fmt.Sprintf(`{"level":"info","msg":"Worker %d generated %d traces"}`, workerID, numTraces) + "\n"
			worker.simulateTraces()
			assert.Equal(t, expectedOutput, buf.String())
		})
	}
}

func Test_SimulateTraces_AttrValuesPerKey(t *testing.T) {
	tests := []struct {
		name       string
		attributes int
		attrKeys   int
		attrValues int
	}{
		{name: "equal counts", attributes: 1, attrKeys: 10, attrValues: 10},
		{name: "keys divide values", attributes: 1, attrKeys: 10, attrValues: 100},
		{name: "coprime counts", attributes: 1, attrKeys: 7, attrValues: 5},
		{name: "fewer attributes than keys", attributes: 5, attrKeys: 10, attrValues: 100},
		{name: "more attributes than keys", attributes: 20, attrKeys: 10, attrValues: 100},
		{name: "more attributes than keys above SDK limit", attributes: 130, attrKeys: 129, attrValues: 3},
		{name: "as many attributes as keys above SDK limit", attributes: 129, attrKeys: 129, attrValues: 3},
		{name: "fewer attributes than keys above SDK limit", attributes: 200, attrKeys: 400, attrValues: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			wg := sync.WaitGroup{}
			wg.Add(1)
			var running uint32 = 1
			logger, _ := testutils.NewLogger()
			worker := &worker{
				logger:  logger,
				tracers: []trace.Tracer{tp.Tracer("test")},
				wg:      &wg,
				running: &running,
				Config: Config{
					Traces:     1,
					ChildSpans: tt.attrKeys * tt.attrValues,
					Attributes: tt.attributes,
					AttrKeys:   tt.attrKeys,
					AttrValues: tt.attrValues,
				},
			}
			worker.simulateTraces()

			valuesPerKey := make(map[string]map[string]struct{})
			for _, span := range recorder.Ended() {
				for _, attr := range span.Attributes() {
					key := string(attr.Key)
					if !strings.HasPrefix(key, "attr_") {
						continue
					}
					if valuesPerKey[key] == nil {
						valuesPerKey[key] = make(map[string]struct{})
					}
					valuesPerKey[key][attr.Value.AsString()] = struct{}{}
				}
			}
			require.Len(t, valuesPerKey, tt.attrKeys)
			for key, values := range valuesPerKey {
				assert.Len(t, values, tt.attrValues, "distinct values of %s", key)
			}
		})
	}
}

func Test_MaxAttrsPerSpan(t *testing.T) {
	w := &worker{Config: Config{Attributes: 200, AttrKeys: 150}}
	assert.Equal(t, 128, w.maxAttrsPerSpan(128))
	assert.Equal(t, 150, w.maxAttrsPerSpan(300))
	assert.Equal(t, 150, w.maxAttrsPerSpan(-1), "negative limit means unlimited")
	assert.Equal(t, 0, w.maxAttrsPerSpan(0))
}
