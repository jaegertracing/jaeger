// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package tracestore

import (
	"strconv"
	"sync"

	expression "github.com/jaegertracing/jaeger-idl/query/expression/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
)

// statementMetrics holds what the reader reports about one statement, with the label
// statement.
type statementMetrics struct {
	// ReadRows and ReadBytes are what ClickHouse read to answer the statement. The driver
	// delivers them over the native protocol only, so they are not recorded over HTTP. The
	// buckets are the powers of ten up to 10^12, because a statement reads between one row
	// of a lookup table and every byte of the spans table.
	ReadRows  metrics.Histogram `metric:"read_rows" buckets:"1,1e1,1e2,1e3,1e4,1e5,1e6,1e7,1e8,1e9,1e10,1e11,1e12"`
	ReadBytes metrics.Histogram `metric:"read_bytes" buckets:"1,1e1,1e2,1e3,1e4,1e5,1e6,1e7,1e8,1e9,1e10,1e11,1e12"`
}

// attributeComparisonLabels is the label set of the attribute_comparisons counter. The key
// of the attribute is not in it, because callers choose the key. A search on an attribute
// without a level counts one comparison for each level that its condition covers, so one
// fulltext search can count a comparison with text_index="true" and another with "false".
type attributeComparisonLabels struct {
	// operator is the operator that the filter states, so a comparison of an in operator is
	// counted as in although its condition is an equality. The legacy attribute map states
	// no operator and always tests equality, so its comparisons are counted as eq.
	operator expression.Operator
	level    expression.Level
	storage  attributeStorage
	// onTextIndex says that the comparison is written on the expression of a text index that
	// the configuration declares, so that ClickHouse can answer it from the index. Whether
	// the index narrowed the search depends on the conditions around the comparison; the
	// read_rows histogram shows it. When the text_index setting of a hoisted attribute is
	// removed from the configuration and the index stays in the table, ClickHouse still
	// answers a fulltext comparison from the index, and the comparison is counted with
	// text_index="false".
	onTextIndex bool
}

// tags returns the labels by name. The counter and the entry that lists a comparison are
// both written from it, so that the two cannot name or spell a label differently.
func (l attributeComparisonLabels) tags() map[string]string {
	return map[string]string{
		"operator":   string(l.operator),
		"level":      string(l.level),
		"storage":    string(l.storage),
		"text_index": strconv.FormatBool(l.onTextIndex),
	}
}

// attributeMetadataCacheMetrics counts the lookups of the attribute metadata cache. A key that
// misses is added to the attribute_metadata statement that follows, and a key that the table
// does not hold is never cached, so it misses on every lookup.
type attributeMetadataCacheMetrics struct {
	Hits   metrics.Counter `metric:"attribute_metadata_cache_requests" tags:"result=hit"`
	Misses metrics.Counter `metric:"attribute_metadata_cache_requests" tags:"result=miss"`
}

// readerMetrics holds the metrics of the reader that the shared decorator does not report.
type readerMetrics struct {
	// byStatementName holds the metrics of each statement by its name.
	byStatementName        map[string]*statementMetrics
	attributeMetadataCache attributeMetadataCacheMetrics

	metricsFactory metrics.Factory
	// attributeComparisonCountersLock guards attributeComparisonCounters, because concurrent
	// searches look up and create counters in it. A counter is incremented without the lock,
	// because every metrics.Counter is safe for concurrent use.
	attributeComparisonCountersLock sync.Mutex
	// attributeComparisonCounters holds one attribute_comparisons counter per label set,
	// created on first use.
	attributeComparisonCounters map[attributeComparisonLabels]metrics.Counter
}

func newReaderMetrics(metricsFactory metrics.Factory) *readerMetrics {
	byStatementName := make(map[string]*statementMetrics, len(statements))
	for _, statement := range statements {
		histograms := &statementMetrics{}
		metrics.MustInit(histograms, metricsFactory.Namespace(metrics.NSOptions{
			Tags: map[string]string{"statement": statement.name},
		}), nil)
		byStatementName[statement.name] = histograms
	}
	var attributeMetadataCache attributeMetadataCacheMetrics
	metrics.MustInit(&attributeMetadataCache, metricsFactory, nil)
	return &readerMetrics{
		byStatementName:             byStatementName,
		attributeMetadataCache:      attributeMetadataCache,
		metricsFactory:              metricsFactory,
		attributeComparisonCounters: make(map[attributeComparisonLabels]metrics.Counter),
	}
}

// countAttributeComparisons adds the attribute comparisons of one statement to the
// attribute_comparisons counters. A search with a long list of comparisons does not delay
// the concurrent searches, because the lock on the counters is taken once per label set and
// never across the list.
func (m *readerMetrics) countAttributeComparisons(comparisons []attributeComparison) {
	totals := make(map[attributeComparisonLabels]int64)
	for _, comparison := range comparisons {
		totals[comparison.attributeComparisonLabels]++
	}
	for labels, total := range totals {
		m.attributeComparisonCounter(labels).Inc(total)
	}
}

// attributeComparisonCounter returns the attribute_comparisons counter of one label set,
// and creates it on first use.
func (m *readerMetrics) attributeComparisonCounter(labels attributeComparisonLabels) metrics.Counter {
	m.attributeComparisonCountersLock.Lock()
	defer m.attributeComparisonCountersLock.Unlock()
	counter, ok := m.attributeComparisonCounters[labels]
	if !ok {
		counter = m.metricsFactory.Counter(metrics.Options{
			Name: "attribute_comparisons",
			Tags: labels.tags(),
		})
		m.attributeComparisonCounters[labels] = counter
	}
	return counter
}
