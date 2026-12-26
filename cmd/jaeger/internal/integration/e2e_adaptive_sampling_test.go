// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
	"github.com/jaegertracing/jaeger/internal/storage/v2/api/tracestore"
	p2json "github.com/jaegertracing/jaeger/internal/uimodel/converter/v1/json"
	"github.com/jaegertracing/jaeger/ports"
)

const (
	adaptiveSamplingService            = "adaptive-sampling-test"
	adaptiveSamplingOperation          = "/adaptive-sampling"
	adaptiveSamplingInitialProbability = 1.0
)

// TestAdaptiveSampling verifies the adaptive sampling pipeline end to end. It sends
// root spans tagged as probabilistically sampled at a rate well above the target,
// then waits for the remote sampling endpoint to report a lower probability for
// the operation. The test does not assert the exact probability because the load
// generator and the sampling loop are not synchronized.
func TestAdaptiveSampling(t *testing.T) {
	if os.Getenv("SAMPLING") != "adaptive" {
		t.Skip("This test requires environment variable SAMPLING=adaptive")
	}

	s := &E2EStorageIntegration{
		ConfigFile: "../../config-adaptive-sampling.yaml",
		StorageIntegration: integration.StorageIntegration{
			CleanUp: purge,
		},
	}
	s.e2eInitialize(t, "memory")

	defaultStrategy, err := fetchAdaptiveSamplingRate(t)
	require.NoError(t, err)
	assert.InDelta(t, adaptiveSamplingInitialProbability, defaultStrategy.defaultProbability, 1e-9)
	assert.False(t, defaultStrategy.found, "no operation strategy should be reported before load")

	ctx, cancel := context.WithCancel(context.Background())
	loadErrCh := make(chan error, 1)
	loadDone := make(chan struct{})
	go func() {
		defer close(loadDone)
		sendAdaptiveSamplingLoad(ctx, s.TraceWriter, loadErrCh)
	}()
	defer func() {
		cancel()
		<-loadDone
	}()

	var loadErr error
	var sampledProbability float64
	require.Eventually(t, func() bool {
		select {
		case loadErr = <-loadErrCh:
			return true
		default:
		}
		strategy, err := fetchAdaptiveSamplingRate(t)
		if err != nil {
			t.Logf("Failed to fetch adaptive sampling strategy: %v", err)
			return false
		}
		if !strategy.found {
			return false
		}
		sampledProbability = strategy.operationProbability
		return sampledProbability < adaptiveSamplingInitialProbability
	}, 90*time.Second, time.Second,
		"adaptive sampling probability should drop below the initial %v", adaptiveSamplingInitialProbability)
	require.NoError(t, loadErr)

	t.Logf("Adaptive sampling probability changed from %v to %v", adaptiveSamplingInitialProbability, sampledProbability)
}

// sendAdaptiveSamplingLoad sends one probabilistically sampled root span every
// interval until the context is canceled. The aggregator derives an operation's
// QPS from these root spans and the sampler tags they carry.
func sendAdaptiveSamplingLoad(ctx context.Context, writer tracestore.Writer, errCh chan<- error) {
	const interval = 100 * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for i := uint64(1); ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writer.WriteTraces(ctx, adaptiveSamplingTrace(i)); err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
		}
	}
}

func adaptiveSamplingTrace(id uint64) ptrace.Traces {
	traces := ptrace.NewTraces()
	resourceSpans := traces.ResourceSpans().AppendEmpty()
	resourceSpans.Resource().Attributes().PutStr("service.name", adaptiveSamplingService)

	span := resourceSpans.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	var traceID pcommon.TraceID
	binary.BigEndian.PutUint64(traceID[8:], id)
	span.SetTraceID(traceID)
	var spanID pcommon.SpanID
	binary.BigEndian.PutUint64(spanID[:], id)
	span.SetSpanID(spanID)
	span.SetName(adaptiveSamplingOperation)
	span.SetStartTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span.SetEndTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	span.Attributes().PutStr("sampler.type", "probabilistic")
	span.Attributes().PutDouble("sampler.param", adaptiveSamplingInitialProbability)
	return traces
}

type adaptiveSamplingStrategy struct {
	defaultProbability   float64
	operationProbability float64
	found                bool
}

// fetchAdaptiveSamplingRate returns the service's default probability and the
// probability configured for adaptiveSamplingOperation, if reported.
func fetchAdaptiveSamplingRate(t *testing.T) (adaptiveSamplingStrategy, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	url := fmt.Sprintf("http://localhost:%d/api/sampling?service=%s", ports.CollectorV2SamplingHTTP, adaptiveSamplingService)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return adaptiveSamplingStrategy{}, err
	}
	resp, err := testingHttpClient(t).Do(req)
	if err != nil {
		return adaptiveSamplingStrategy{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return adaptiveSamplingStrategy{}, fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return adaptiveSamplingStrategy{}, err
	}
	response, err := p2json.SamplingStrategyResponseFromJSON(body)
	if err != nil {
		return adaptiveSamplingStrategy{}, err
	}
	if response.OperationSampling == nil {
		return adaptiveSamplingStrategy{}, fmt.Errorf("operationSampling missing in response: %s", string(body))
	}
	strategy := adaptiveSamplingStrategy{
		defaultProbability: response.OperationSampling.DefaultSamplingProbability,
	}
	for _, perOperation := range response.OperationSampling.PerOperationStrategies {
		if perOperation.Operation == adaptiveSamplingOperation {
			if perOperation.ProbabilisticSampling == nil {
				return adaptiveSamplingStrategy{}, fmt.Errorf("probabilisticSampling missing for operation: %s", string(body))
			}
			strategy.operationProbability = perOperation.ProbabilisticSampling.SamplingRate
			strategy.found = true
			return strategy, nil
		}
	}
	return strategy, nil
}
