// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package esclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/query"
)

// TestSearchRequestVersionGating covers the query parameters Search always
// sets: rest_total_hits_as_int and ignore_unavailable. The full wire format of
// the service/operation searches is frozen end-to-end by the caller-level
// snapshots in the tracestore/core package (get_services/get_operations), which
// drive a real SearchClient — so there's no snapshot here, only the params this
// package alone owns.
func TestSearchRequestVersionGating(t *testing.T) {
	for _, tt := range []struct {
		version     es.BackendVersion
		wantRestInt bool
	}{
		{es.ElasticV7, true},
	} {
		t.Run(tt.version.String(), func(t *testing.T) {
			rec, url := okServer(t)
			sc := SearchClient{Client: makeClient(t, url, "", "", tt.version)}
			_, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{})
			require.NoError(t, err)

			req := rec.Requests()[0]
			assert.Equal(t, "true", req.Query.Get("ignore_unavailable"))
			assert.Equal(t, tt.wantRestInt, req.Query.Has("rest_total_hits_as_int"))
		})
	}
}

// TestSearchEmptyIndicesPath verifies that searching with no indices produces a
// clean "/_search" path rather than a double-slashed "//_search".
func TestSearchEmptyIndicesPath(t *testing.T) {
	rec, url := okServer(t)
	sc := SearchClient{Client: makeClient(t, url, "", "", es.ElasticV7)}
	_, err := sc.Search(context.Background(), nil, SearchRequest{})
	require.NoError(t, err)
	assert.Equal(t, "/_search", rec.Requests()[0].Path)
}

func TestSearchParsesAggregationBuckets(t *testing.T) {
	const body = `{"aggregations":{"distinct_services":{"buckets":[` +
		`{"key":"svc-a","doc_count":3},{"key":"svc-b","doc_count":1}]}}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(body))
	}))
	defer server.Close()

	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	resp, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{
		Query: query.NewTermQuery("serviceName", "svc-a"),
		Aggregations: map[string]query.Aggregation{
			"distinct_services": query.NewTermsAggregation("serviceName").Size(10),
		},
	})
	require.NoError(t, err)
	agg, ok := resp.Aggregations.Terms("distinct_services")
	require.True(t, ok)
	buckets := agg.Buckets
	require.Len(t, buckets, 2)
	assert.Equal(t, "svc-a", buckets[0].Key)
	assert.Equal(t, 3, buckets[0].DocCount)
	assert.Equal(t, "svc-b", buckets[1].Key)
}

// errSource is a query/aggregation node whose Source always fails.
type errSource struct{}

func (errSource) Source() (any, error) { return nil, errors.New("source boom") }

func TestSearchQuerySourceError(t *testing.T) {
	sc := SearchClient{Client: makeClient(t, "http://localhost:9200", "", "", es.ElasticV7)}
	_, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{Query: errSource{}})
	require.ErrorContains(t, err, "source boom")
}

func TestSearchAggregationSourceError(t *testing.T) {
	sc := SearchClient{Client: makeClient(t, "http://localhost:9200", "", "", es.ElasticV7)}
	_, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{
		Aggregations: map[string]query.Aggregation{"a": errSource{}},
	})
	require.ErrorContains(t, err, "source boom")
}

func TestSearchTransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	_, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{})
	require.Error(t, err)
}

func TestSearchMalformedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("not json"))
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	_, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{})
	require.Error(t, err)
}

func TestSearchRequestBodyOmitsUnsetPaginationFields(t *testing.T) {
	body, err := SearchRequest{Size: 0, Query: query.NewTermQuery("a", 1)}.body()
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	assert.NotContains(t, m, "sort")
	assert.NotContains(t, m, "search_after")
	assert.NotContains(t, m, "track_total_hits")
	assert.NotContains(t, m, "aggregations")
}

func TestSearchRequestBodyIncludesPaginationFields(t *testing.T) {
	body, err := SearchRequest{
		Size:           100,
		Query:          query.NewTermQuery("traceID", "abc"),
		Sort:           []SortOrder{{Field: "startTime", Order: query.Ascending}},
		SearchAfter:    []any{uint64(1577847845000000)},
		TrackTotalHits: true,
	}.body()
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	assert.Equal(t, []any{map[string]any{"startTime": map[string]any{"order": "asc"}}}, m["sort"])
	assert.Equal(t, []any{float64(1577847845000000)}, m["search_after"])
	assert.Equal(t, true, m["track_total_hits"])
}

func TestSearchRequestBodySortUnmappedType(t *testing.T) {
	body, err := SearchRequest{
		Size: 1,
		Sort: []SortOrder{{Field: "timestamp", Order: query.Descending, UnmappedType: "date"}},
	}.body()
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	assert.Equal(t, []any{map[string]any{"timestamp": map[string]any{"order": "desc", "unmapped_type": "date"}}}, m["sort"])
}

func TestSearchParsesHits(t *testing.T) {
	const body = `{"hits":{"total":2,"hits":[` +
		`{"_source":{"traceID":"abc"},"sort":[1577934245000000,"abc"]},{"_source":{"traceID":"def"}}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(body))
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	resp, err := sc.Search(context.Background(), []string{"idx"}, SearchRequest{})
	require.NoError(t, err)
	assert.Equal(t, 2, resp.Hits.Total.Value)
	require.Len(t, resp.Hits.Hits, 2)
	assert.JSONEq(t, `{"traceID":"abc"}`, string(resp.Hits.Hits[0].Source))
	// The sort values come back as the engine encoded them.
	assert.Equal(t, []json.RawMessage{json.RawMessage(`1577934245000000`), json.RawMessage(`"abc"`)}, resp.Hits.Hits[0].Sort)
	assert.Empty(t, resp.Hits.Hits[1].Sort)
}

func TestMultiSearchNDJSONAndResponse(t *testing.T) {
	const respBody = `{"responses":[{"hits":{"total":1,"hits":[{"_source":{"traceID":"abc"}}]}}]}`
	var gotMethod, gotPath, gotCT string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotCT = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(respBody))
	}))
	defer server.Close()

	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	resps, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{{
		Indices: []string{"jaeger-span-read"},
		Search: SearchRequest{
			Size:           100,
			Query:          query.NewTermQuery("traceID", "abc"),
			Sort:           []SortOrder{{Field: "startTime", Order: query.Ascending}},
			SearchAfter:    []any{uint64(1)},
			TrackTotalHits: true,
		},
	}})
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/_msearch", gotPath)
	assert.Equal(t, "application/x-ndjson", gotCT)
	lines := strings.Split(strings.TrimRight(string(gotBody), "\n"), "\n")
	require.Len(t, lines, 2, "each request is a header line plus a body line")
	assert.JSONEq(t, `{"ignore_unavailable":true,"index":"jaeger-span-read"}`, lines[0])
	assert.Contains(t, lines[1], `"search_after":[1]`)
	assert.Contains(t, lines[1], `"track_total_hits":true`)

	require.Len(t, resps, 1)
	assert.Equal(t, 1, resps[0].Hits.Total.Value)
	require.Len(t, resps[0].Hits.Hits, 1)
}

// TestMultiSearchDecodesPerItemError covers a failed _msearch item: the overall
// response is HTTP 200 but the item carries {"error": ..., "status": N} and no
// hits. The error must be decoded and reported by Err(), not swallowed as an
// empty result.
func TestMultiSearchDecodesPerItemError(t *testing.T) {
	const respBody = `{"responses":[` +
		`{"error":{"type":"search_phase_execution_exception","reason":"all shards failed"},"status":503},` +
		`{"status":200,"hits":{"total":1,"hits":[{"_source":{"traceID":"abc"}}]}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(respBody))
	}))
	defer server.Close()

	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	resps, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{
		{Indices: []string{"idx-a"}},
		{Indices: []string{"idx-b"}},
	})
	require.NoError(t, err)
	require.Len(t, resps, 2)

	itemErr := resps[0].Err()
	require.ErrorContains(t, itemErr, "status 503")
	require.ErrorContains(t, itemErr, "search_phase_execution_exception")

	require.NoError(t, resps[1].Err())
	assert.Equal(t, 1, resps[1].Hits.Total.Value)
}

func TestSearchResponseErr(t *testing.T) {
	var ok SearchResponse
	require.NoError(t, json.Unmarshal([]byte(`{"status":200,"hits":{"total":0,"hits":[]}}`), &ok))
	require.NoError(t, ok.Err())

	var nullErr SearchResponse
	require.NoError(t, json.Unmarshal([]byte(`{"error":null,"status":200}`), &nullErr))
	require.NoError(t, nullErr.Err())

	var allShards SearchResponse
	require.NoError(t, json.Unmarshal([]byte(`{"_shards":{"total":2,"successful":2,"skipped":1,"failed":0}}`), &allShards))
	require.NoError(t, allShards.Err(), "skipped shards are not failures")
}

// partialShardFailureBody is the HTTP 200 response Elasticsearch returns when one
// of the searched indices cannot serve the query (here, a traceID mapped as text
// rejects the terms aggregation) while another can: the healthy shard's results
// plus the failed shard in _shards.failures.
const partialShardFailureBody = `{"_shards":{"total":2,"successful":1,"skipped":0,"failed":1,"failures":[` +
	`{"shard":0,"index":"jaeger-span-2026.09.26","reason":{"type":"illegal_argument_exception",` +
	`"reason":"Fielddata is disabled on [traceID] in [jaeger-span-2026.09.26]."}}]},` +
	`"hits":{"total":0,"hits":[]},"aggregations":{"traceIDs":{"buckets":[]}}}`

// TestSearchFailsOnPartialShardFailure is a regression test for #9583: a search on
// which some shards failed must return an error, not the partial results of the
// shards that succeeded, which would make the documents on the failed shards look
// absent.
func TestSearchFailsOnPartialShardFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(partialShardFailureBody))
	}))
	defer server.Close()

	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	resp, err := sc.Search(context.Background(), []string{"jaeger-span-2026.09.26", "jaeger-span-2026.09.27"}, SearchRequest{})
	require.EqualError(t, err, "search failed on 1 of 2 shards: jaeger-span-2026.09.26: "+
		"illegal_argument_exception: Fielddata is disabled on [traceID] in [jaeger-span-2026.09.26].")
	var shardErr *ShardFailureError
	require.ErrorAs(t, err, &shardErr)
	assert.Equal(t, 1, shardErr.Failed)
	assert.Equal(t, 2, shardErr.Total)
	require.Len(t, shardErr.Failures, 1)
	assert.Equal(t, "jaeger-span-2026.09.26", shardErr.Failures[0].Index)
	require.NotNil(t, resp, "the partial response accompanies the error")
	assert.Contains(t, resp.Aggregations, "traceIDs")
}

func TestShardFailureErrorIsBounded(t *testing.T) {
	const n = maxReportedFailures + 3
	failures := make([]ShardFailure, n)
	for i := range failures {
		failures[i].Index = fmt.Sprintf("idx-%d", i)
		failures[i].Reason.Reason = strings.Repeat("x", 10*maxErrorPayloadBytes)
	}
	msg := (&ShardFailureError{Failed: n, Total: n + 1, Failures: failures}).Error()
	assert.Contains(t, msg, fmt.Sprintf("idx-%d", maxReportedFailures-1))
	assert.NotContains(t, msg, fmt.Sprintf("idx-%d", maxReportedFailures), "failures past the cap are omitted")
	assert.Contains(t, msg, "…and 3 more")
	assert.Less(t, len(msg), (maxReportedFailures+1)*(maxErrorPayloadBytes+10))

	assert.Equal(t, "search failed on 1 of 2 shards", (&ShardFailureError{Failed: 1, Total: 2}).Error())
}

func TestMultiSearchDecodesPartialShardFailure(t *testing.T) {
	const respBody = `{"responses":[` + partialShardFailureBody + `,` +
		`{"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":1,"hits":[{"_source":{"traceID":"abc"}}]}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(respBody))
	}))
	defer server.Close()

	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	resps, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{
		{Indices: []string{"idx-a"}},
		{Indices: []string{"idx-b"}},
	})
	require.NoError(t, err)
	require.Len(t, resps, 2)

	require.ErrorContains(t, resps[0].Err(), "search failed on 1 of 2 shards")
	require.NoError(t, resps[1].Err())
	assert.Equal(t, 1, resps[1].Hits.Total.Value)
}

func TestMultiSearchMultipleIndicesRenderAsArray(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(`{"responses":[]}`))
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	_, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{{
		Indices: []string{"idx-a", "idx-b"},
		Search:  SearchRequest{Size: 1},
	}})
	require.NoError(t, err)
	header := strings.SplitN(string(gotBody), "\n", 2)[0]
	assert.JSONEq(t, `{"ignore_unavailable":true,"index":["idx-a","idx-b"]}`, header)
}

func TestMultiSearchBodySourceError(t *testing.T) {
	sc := SearchClient{Client: makeClient(t, "http://localhost:9200", "", "", es.ElasticV7)}
	_, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{{
		Indices: []string{"idx"},
		Search:  SearchRequest{Query: errSource{}},
	}})
	require.ErrorContains(t, err, "source boom")
}

func TestMultiSearchMalformedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("not json"))
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	_, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{{Indices: []string{"idx"}}})
	require.Error(t, err)
}

func TestMultiSearchEmptyIndicesOmitsIndexHeader(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Write([]byte(`{"responses":[]}`))
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	_, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{{Search: SearchRequest{Size: 1}}})
	require.NoError(t, err)
	header := strings.SplitN(string(gotBody), "\n", 2)[0]
	assert.JSONEq(t, `{"ignore_unavailable":true}`, header)
}

func TestMultiSearchTransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	sc := SearchClient{Client: makeClient(t, server.URL, "", "", es.ElasticV7)}
	_, err := sc.MultiSearch(context.Background(), []MultiSearchRequest{{Indices: []string{"idx"}}})
	require.Error(t, err)
}

func TestTotalHitsUnmarshalBothForms(t *testing.T) {
	var intForm TotalHits
	require.NoError(t, json.Unmarshal([]byte(`5`), &intForm))
	assert.Equal(t, 5, intForm.Value)

	var objForm TotalHits
	require.NoError(t, json.Unmarshal([]byte(`{"value":7,"relation":"eq"}`), &objForm))
	assert.Equal(t, 7, objForm.Value)

	var bad TotalHits
	require.Error(t, json.Unmarshal([]byte(`"nope"`), &bad))
}
