// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package handlers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/mcptools/internal/types"
)

const (
	skillFixtureDir = "testdata/skills"
	// Large enough that no fixture is truncated: these tests are about what the
	// tools report, not about the per-request cap.
	skillFixtureSpanLimit = 200
)

// skillFixture is the manifest recorded beside each captured trace: where it came
// from, whether the pattern is present, and the answer a skill should reach. Only
// the fields every fixture carries are declared; each test reads the parts of
// Expected that its own skill needs.
type skillFixture struct {
	Fixture        string          `json:"fixture"`
	Skill          string          `json:"skill"`
	PatternPresent bool            `json:"pattern_present"`
	TraceID        string          `json:"trace_id"`
	Expected       json.RawMessage `json:"expected"`
}

func (f skillFixture) expect(t *testing.T, target any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(f.Expected, target))
}

// loadSkillFixture reads a fixture and its manifest. The trace is OTLP JSON, the
// format Jaeger's v3 API returns, so it needs no conversion on the way in.
func loadSkillFixture(t *testing.T, name string) (ptrace.Traces, skillFixture) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(skillFixtureDir, name+".json"))
	require.NoError(t, err)
	traces, err := (&ptrace.JSONUnmarshaler{}).UnmarshalTraces(raw)
	require.NoError(t, err)

	rawManifest, err := os.ReadFile(filepath.Join(skillFixtureDir, name+".manifest.json"))
	require.NoError(t, err)
	var manifest skillFixture
	require.NoError(t, json.Unmarshal(rawManifest, &manifest))

	return traces, manifest
}

// skillFixtureNames discovers fixtures from their manifests, so adding one does
// not also require editing a list here.
func skillFixtureNames(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(skillFixtureDir, "*.manifest.json"))
	require.NoError(t, err)
	require.NotEmpty(t, matches)

	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, strings.TrimSuffix(filepath.Base(m), ".manifest.json"))
	}
	return names
}

func topologyOf(t *testing.T, name string) (types.GetTraceTopologyOutput, skillFixture) {
	t.Helper()
	traces, manifest := loadSkillFixture(t, name)
	h := &getTraceTopologyHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: skillFixtureSpanLimit,
	}
	_, out, err := h.handle(context.Background(), &mcp.CallToolRequest{},
		types.GetTraceTopologyInput{TraceID: manifest.TraceID})
	require.NoError(t, err)
	return out, manifest
}

func errorsOf(t *testing.T, name string) (types.GetTraceErrorsOutput, skillFixture) {
	t.Helper()
	traces, manifest := loadSkillFixture(t, name)
	h := &getTraceErrorsHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: skillFixtureSpanLimit,
	}
	_, out, err := h.handle(context.Background(), &mcp.CallToolRequest{},
		types.GetTraceErrorsInput{TraceID: manifest.TraceID})
	require.NoError(t, err)
	return out, manifest
}

// attributesOf returns the attributes get_span_details reports for the given spans,
// keyed by span ID.
func attributesOf(t *testing.T, name string, spanIDs ...string) map[string]map[string]any {
	t.Helper()
	traces, manifest := loadSkillFixture(t, name)
	h := &getSpanDetailsHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: skillFixtureSpanLimit,
	}
	_, out, err := h.handle(context.Background(), &mcp.CallToolRequest{},
		types.GetSpanDetailsInput{TraceID: manifest.TraceID, SpanIDs: spanIDs})
	require.NoError(t, err)
	require.Empty(t, out.Error)

	attrs := make(map[string]map[string]any, len(out.Spans))
	for _, s := range out.Spans {
		attrs[s.SpanID] = s.Attributes
	}
	return attrs
}

// siblings returns the spans sharing a parent and operation name, keyed by the
// parent path. This is step 2 of detect-n-plus-one: "group child spans by
// operation name under each parent".
func siblings(spans []types.TopologySpan, parentSpanID, spanName string) []types.TopologySpan {
	var group []types.TopologySpan
	for _, s := range spans {
		idx := strings.LastIndex(s.Path, "/")
		if idx < 0 || s.SpanName != spanName {
			continue
		}
		parent := s.Path[:idx]
		if strings.HasSuffix(parent, parentSpanID) {
			group = append(group, s)
		}
	}
	return group
}

// serialityOf implements step 3 of detect-n-plus-one over what the tool actually
// returned: the sum of sibling durations against the window they occupy. Serial
// work sums to roughly the window; overlapping work sums to more.
func serialityOf(t *testing.T, group []types.TopologySpan) (sumUs, windowUs int64) {
	t.Helper()
	require.NotEmpty(t, group)

	var earliest, latest time.Time
	for i, s := range group {
		start, err := time.Parse(time.RFC3339Nano, s.StartTime)
		require.NoError(t, err)
		end := start.Add(time.Duration(s.DurationUs) * time.Microsecond)
		if i == 0 || start.Before(earliest) {
			earliest = start
		}
		if i == 0 || end.After(latest) {
			latest = end
		}
		sumUs += s.DurationUs
	}
	return sumUs, latest.Sub(earliest).Microseconds()
}

func TestSkillFixturesLoad(t *testing.T) {
	for _, name := range skillFixtureNames(t) {
		t.Run(name, func(t *testing.T) {
			traces, manifest := loadSkillFixture(t, name)
			assert.Positive(t, traces.SpanCount())
			assert.Contains(t, []string{"detect-n-plus-one", "error-root-cause"}, manifest.Skill)
			assert.NotEmpty(t, manifest.Expected)

			// Every span belongs to the trace the manifest names: a fixture that
			// mixed traces would make its expected answer meaningless.
			for _, rs := range traces.ResourceSpans().All() {
				for _, ss := range rs.ScopeSpans().All() {
					for _, span := range ss.Spans().All() {
						assert.Equal(t, manifest.TraceID, span.TraceID().String())
					}
				}
			}
		})
	}
}

// TestSkillFixtures_NPlusOneSeriality is the assertion detect-n-plus-one rests on:
// get_trace_topology must expose enough timing for the serial-vs-overlapped test
// to separate a real N+1 from a parallel fan-out. Duration similarity cannot —
// on these fixtures the fan-out is the more uniform of the two.
func TestSkillFixtures_NPlusOneSeriality(t *testing.T) {
	tests := []struct {
		fixture  string
		serial   bool
		minCount int
	}{
		{fixture: "n_plus_one_positive", serial: true, minCount: 10},
		{fixture: "n_plus_one_near_miss", serial: false, minCount: 10},
		// The untrimmed pair: whole traces, identical in every respect except the
		// worker-pool size HotROD ran under, so only the timing separates them.
		{fixture: "n_plus_one_full_serial", serial: true, minCount: 10},
		{fixture: "n_plus_one_full_concurrent", serial: false, minCount: 10},
	}

	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			out, manifest := topologyOf(t, tt.fixture)

			var expected struct {
				ParentSpanID string `json:"parent_span_id"`
				Operation    string `json:"operation"`
				Siblings     int    `json:"siblings"`
			}
			manifest.expect(t, &expected)

			group := siblings(out.Spans, expected.ParentSpanID, expected.Operation)
			require.Len(t, group, expected.Siblings,
				"the repeated group must survive the tool: the skill counts what it returns")
			assert.GreaterOrEqual(t, len(group), tt.minCount,
				"both fixtures must clear the count threshold, so only seriality separates them")

			sumUs, windowUs := serialityOf(t, group)
			if tt.serial {
				assert.LessOrEqual(t, sumUs, windowUs,
					"a real N+1 waits: durations must not exceed the window they occupy")
			} else {
				assert.Greater(t, sumUs, windowUs,
					"a fan-out overlaps: durations must exceed the window they occupy")
			}
			assert.Equal(t, manifest.PatternPresent, sumUs <= windowUs,
				"the seriality test alone must reproduce the fixture's label")
		})
	}
}

// TestSkillFixtures_ErrorLocus covers the two error fixtures. Both exist because
// the deepest-errored-span rule alone reaches the wrong answer on them, so the
// assertions pin the trap rather than the rule.
func TestSkillFixtures_ErrorLocus(t *testing.T) {
	t.Run("timeout_masked", func(t *testing.T) {
		out, manifest := errorsOf(t, "error_timeout_masked")

		var expected struct {
			LocusService   string `json:"locus_service"`
			LocusOperation string `json:"locus_operation"`
		}
		manifest.expect(t, &expected)

		require.Equal(t, 1, out.TotalErrorCount,
			"the trap is that only the proxy errored; more error spans would make the rule work")
		require.Len(t, out.Spans, 1)

		// get_trace_errors reaches the seeded failure...
		assert.Equal(t, "frontend-proxy", out.Spans[0].Service)

		// ...but the span that actually consumed the request is not in the error
		// list at all, which is why step 3 alone names the wrong service.
		assert.NotEqual(t, expected.LocusService, out.Spans[0].Service,
			"the locus must be absent from the error list, or the fixture is not adversarial")

		topology, _ := topologyOf(t, "error_timeout_masked")
		var locus *types.TopologySpan
		for i := range topology.Spans {
			if topology.Spans[i].Service == expected.LocusService &&
				topology.Spans[i].SpanName == expected.LocusOperation &&
				topology.Spans[i].DurationUs > 10_000_000 {
				locus = &topology.Spans[i]
				break
			}
		}
		require.NotNil(t, locus, "the real locus must be reachable from topology")
		assert.Equal(t, "Unset", locus.Status,
			"the locus carries no error status: that is what the timeout masks")
	})

	t.Run("sibling_errors", func(t *testing.T) {
		out, manifest := errorsOf(t, "sibling_errors")

		var expected struct {
			LocusService   string `json:"locus_service"`
			LocusOperation string `json:"locus_operation"`
		}
		manifest.expect(t, &expected)

		require.GreaterOrEqual(t, out.TotalErrorCount, 4,
			"both failing branches must be reported, or there is nothing to disambiguate")

		// Start-time order is the tie-breaker the span tree cannot supply.
		spans := slices.Clone(out.Spans)
		slices.SortFunc(spans, func(a, b types.SpanDetail) int {
			return strings.Compare(a.StartTime, b.StartTime)
		})

		var earliestLeaf *types.SpanDetail
		for i := range spans {
			if spans[i].Service == expected.LocusService {
				earliestLeaf = &spans[i]
				break
			}
		}
		require.NotNil(t, earliestLeaf)
		assert.Equal(t, expected.LocusOperation, earliestLeaf.SpanName)

		// The consequence failed later; ordering is what distinguishes them.
		assert.Less(t, spans[0].StartTime, spans[len(spans)-1].StartTime,
			"the fixture must span a start-time range for ordering to decide anything")
	})
}

// TestSkillFixtures_RecoveredErrors covers the negative error-root-cause fixture:
// a trace that carries error spans although its request succeeded, because every
// failed call was retried. The deepest-errored-span rule names a root cause for a
// failure that did not happen, so the assertions pin what the tools must expose to
// tell the two apart: no ancestor of an error span errored, and each failed call
// is followed by a successful one.
func TestSkillFixtures_RecoveredErrors(t *testing.T) {
	errs, manifest := errorsOf(t, "recovered_errors")
	require.False(t, manifest.PatternPresent,
		"this fixture is the negative case: the request did not fail")

	var expected struct {
		ErrorSpans         int    `json:"error_spans"`
		ErrorsParentSpanID string `json:"errors_parent_span_id"`
		Service            string `json:"service"`
		Operation          string `json:"operation"`
	}
	manifest.expect(t, &expected)

	// get_trace_errors reports the failed calls, so the naive rule has a candidate...
	require.Equal(t, expected.ErrorSpans, errs.TotalErrorCount)
	require.Len(t, errs.Spans, expected.ErrorSpans)
	for _, s := range errs.Spans {
		assert.Equal(t, expected.Service, s.Service)
		assert.Equal(t, expected.Operation, s.SpanName)
		assert.Equal(t, expected.ErrorsParentSpanID, s.ParentSpanID)
	}

	topology, _ := topologyOf(t, "recovered_errors")
	statusBySpanID := make(map[string]string, len(topology.Spans))
	for _, s := range topology.Spans {
		statusBySpanID[s.Path[strings.LastIndex(s.Path, "/")+1:]] = s.Status
	}

	// ...but no error reached an ancestor, the root included.
	errored := 0
	for _, s := range topology.Spans {
		if s.Status != "Error" {
			continue
		}
		errored++
		ancestors := strings.Split(s.Path, "/")
		ancestors = ancestors[:len(ancestors)-1]
		require.NotEmpty(t, ancestors, "an errored root would make this a failed request")
		for _, id := range ancestors {
			assert.NotEqual(t, "Error", statusBySpanID[id],
				"an errored ancestor would make this a failed request")
		}
	}
	require.Equal(t, expected.ErrorSpans, errored,
		"topology must show the same failed calls as get_trace_errors")

	// Each failed call is followed by a successful call of the same operation under
	// the same parent: the retry that recovered it.
	group := siblings(topology.Spans, expected.ErrorsParentSpanID, expected.Operation)
	startOf := func(s types.TopologySpan) time.Time {
		start, err := time.Parse(time.RFC3339Nano, s.StartTime)
		require.NoError(t, err)
		return start
	}
	slices.SortFunc(group, func(a, b types.TopologySpan) int {
		return startOf(a).Compare(startOf(b))
	})
	for i, s := range group {
		if s.Status != "Error" {
			continue
		}
		require.Less(t, i+1, len(group), "the last call failed and was never retried")
		assert.NotEqual(t, "Error", group[i+1].Status,
			"the call after a failure must succeed for the failure to be recovered")

		// Topology does not carry attributes, so a success for another driver would
		// look the same there. get_span_details shows it is the same call again.
		failedID := s.Path[strings.LastIndex(s.Path, "/")+1:]
		retryID := group[i+1].Path[strings.LastIndex(group[i+1].Path, "/")+1:]
		attrs := attributesOf(t, "recovered_errors", failedID, retryID)
		require.NotEmpty(t, attrs[failedID]["param.driverID"])
		assert.Equal(t, attrs[failedID]["param.driverID"], attrs[retryID]["param.driverID"],
			"the retry must be for the driver whose lookup failed")
	}
}

// TestSkillFixtures_RecoveredErrorsAgent covers an LLM agent turn that has error
// spans but did not fail: a tool call failed, the agent retried it, and the retry succeeded.
// Step 3 of error-root-cause alone names the failed call as a root cause, so
// the tools must expose what shows there is no failure to explain: a root span
// without an error status, and a successful retry of the failed call.
func TestSkillFixtures_RecoveredErrorsAgent(t *testing.T) {
	out, manifest := errorsOf(t, "recovered_errors_agent")
	require.False(t, manifest.PatternPresent)

	var expected struct {
		RequestFailed          bool   `json:"request_failed"`
		RootSpanID             string `json:"root_span_id"`
		RecoveredSpanID        string `json:"recovered_span_id"`
		RetrySpanID            string `json:"retry_span_id"`
		FailedDescendantSpanID string `json:"failed_descendant_span_id"`
	}
	manifest.expect(t, &expected)
	require.False(t, expected.RequestFailed)

	// get_trace_errors reports the failed call, which is what the naive answer
	// would blame.
	require.Equal(t, 2, out.TotalErrorCount,
		"the failed tool call and its server span must both be reported, or there is nothing to misread")
	errored := make(map[string]bool, len(out.Spans))
	for _, s := range out.Spans {
		errored[s.SpanID] = true
	}
	require.True(t, errored[expected.RecoveredSpanID])

	topology, _ := topologyOf(t, "recovered_errors_agent")
	byID := make(map[string]types.TopologySpan, len(topology.Spans))
	for _, s := range topology.Spans {
		byID[s.Path[strings.LastIndex(s.Path, "/")+1:]] = s
	}

	// The request did not fail: the root has no error status...
	root, ok := byID[expected.RootSpanID]
	require.True(t, ok, "the root must be in the topology")
	assert.NotContains(t, root.Path, "/")
	assert.NotEqual(t, "Error", root.Status)

	// ...and no ancestor of the failed call errored, so the error stopped there.
	recovered, ok := byID[expected.RecoveredSpanID]
	require.True(t, ok)
	ancestors := strings.Split(recovered.Path, "/")
	for _, id := range ancestors[:len(ancestors)-1] {
		assert.False(t, errored[id], "ancestor %s of the failed call must not be an error span", id)
	}

	// The failed call has a failed child of its own: the tool server's span. Its
	// parent errored, so recovery has to be judged at the call the agent retried,
	// and the failed child is recovered with it rather than being a candidate.
	descendant, ok := byID[expected.FailedDescendantSpanID]
	require.True(t, ok)
	require.True(t, errored[expected.FailedDescendantSpanID])
	assert.True(t, strings.HasPrefix(descendant.Path, recovered.Path+"/"),
		"the failed server span must sit under the failed call that was retried")

	// Every error span is the failed call or lies under it, so nothing outside the
	// recovered subtree is left to explain.
	for id := range errored {
		s, ok := byID[id]
		require.True(t, ok, "error span %s must be in the topology", id)
		assert.True(t, id == expected.RecoveredSpanID || strings.HasPrefix(s.Path, recovered.Path+"/"),
			"error span %s lies outside the recovered call", id)
	}

	// The retry is a later sibling with the same operation that succeeded.
	parent := recovered.Path[:strings.LastIndex(recovered.Path, "/")]
	recoveredStart, err := time.Parse(time.RFC3339Nano, recovered.StartTime)
	require.NoError(t, err)
	recoveredEnd := recoveredStart.Add(time.Duration(recovered.DurationUs) * time.Microsecond)

	var retries []string
	for id, s := range byID {
		if id == expected.RecoveredSpanID || s.SpanName != recovered.SpanName ||
			!strings.HasPrefix(s.Path, parent+"/") || strings.Count(s.Path, "/") != strings.Count(recovered.Path, "/") {
			continue
		}
		start, err := time.Parse(time.RFC3339Nano, s.StartTime)
		require.NoError(t, err)
		if !start.Before(recoveredEnd) && s.Status != "Error" {
			retries = append(retries, id)
		}
	}
	assert.Equal(t, []string{expected.RetrySpanID}, retries)

	// Both calls carry the same arguments, so the second one is a retry of the first
	// and not an unrelated call of the same tool.
	const argsKey = "gen_ai.tool.call.arguments"
	attrs := attributesOf(t, "recovered_errors_agent", expected.RecoveredSpanID, expected.RetrySpanID)
	require.NotEmpty(t, attrs[expected.RecoveredSpanID][argsKey])
	assert.Equal(t, attrs[expected.RecoveredSpanID][argsKey], attrs[expected.RetrySpanID][argsKey])
}

// TestSkillFixtures_RecoveredErrorsTruncated covers a topology cut by the per-request
// limit: the failed call is returned and its retry is not. The output must show that
// spans are missing, or the skill would take the failure for an unrecovered one.
func TestSkillFixtures_RecoveredErrorsTruncated(t *testing.T) {
	traces, manifest := loadSkillFixture(t, "recovered_errors_agent")
	var expected struct {
		RecoveredSpanID string `json:"recovered_span_id"`
		RetrySpanID     string `json:"retry_span_id"`
	}
	manifest.expect(t, &expected)

	h := &getTraceTopologyHandler{
		queryService:             newMockYieldingTraces(traces),
		maxSpanDetailsPerRequest: 6,
	}
	_, out, err := h.handle(context.Background(), &mcp.CallToolRequest{},
		types.GetTraceTopologyInput{TraceID: manifest.TraceID})
	require.NoError(t, err)

	returned := make([]string, 0, len(out.Spans))
	for _, s := range out.Spans {
		returned = append(returned, s.Path[strings.LastIndex(s.Path, "/")+1:])
	}
	require.Contains(t, returned, expected.RecoveredSpanID)
	require.NotContains(t, returned, expected.RetrySpanID)
	assert.Less(t, len(out.Spans), out.TotalSpanCount)
}
