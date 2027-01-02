// Copyright (c) 2025 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package sql

import _ "embed"

// InsertSpanNestedLayout inserts a span into a spans table in the Nested attribute layout, where
// an attribute group is a pair of parallel key and value columns.
const InsertSpanNestedLayout = `
INSERT INTO
    spans (
        id,
        trace_id,
        trace_state,
        parent_span_id,
        name,
        kind,
        start_time,
        status_code,
        status_message,
        duration,
        bool_attributes.key,
        bool_attributes.value,
        double_attributes.key,
        double_attributes.value,
        int_attributes.key,
        int_attributes.value,
        str_attributes.key,
        str_attributes.value,
        complex_attributes.key,
        complex_attributes.value,
        events.name,
        events.timestamp,
        events.bool_attributes,
        events.double_attributes,
        events.int_attributes,
        events.str_attributes,
        events.complex_attributes,
        links.trace_id,
        links.span_id,
        links.trace_state,
        links.bool_attributes,
        links.double_attributes,
        links.int_attributes,
        links.str_attributes,
        links.complex_attributes,
        service_name,
        resource_bool_attributes.key,
        resource_bool_attributes.value,
        resource_double_attributes.key,
        resource_double_attributes.value,
        resource_int_attributes.key,
        resource_int_attributes.value,
        resource_str_attributes.key,
        resource_str_attributes.value,
        resource_complex_attributes.key,
        resource_complex_attributes.value,
        scope_name,
        scope_version,
        scope_bool_attributes.key,
        scope_bool_attributes.value,
        scope_double_attributes.key,
        scope_double_attributes.value,
        scope_int_attributes.key,
        scope_int_attributes.value,
        scope_str_attributes.key,
        scope_str_attributes.value,
        scope_complex_attributes.key,
        scope_complex_attributes.value,
        span_hash
    )
VALUES
    (
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?
    )
`

// InsertSpanMapLayout inserts a span into a spans table in the Map attribute layout, where an
// attribute group of a span, a resource or a scope is one column.
const InsertSpanMapLayout = `
INSERT INTO
    spans (
        id,
        trace_id,
        trace_state,
        parent_span_id,
        name,
        kind,
        start_time,
        status_code,
        status_message,
        duration,
        bool_attributes,
        double_attributes,
        int_attributes,
        str_attributes,
        complex_attributes,
        events.name,
        events.timestamp,
        events.bool_attributes,
        events.double_attributes,
        events.int_attributes,
        events.str_attributes,
        events.complex_attributes,
        links.trace_id,
        links.span_id,
        links.trace_state,
        links.bool_attributes,
        links.double_attributes,
        links.int_attributes,
        links.str_attributes,
        links.complex_attributes,
        service_name,
        resource_bool_attributes,
        resource_double_attributes,
        resource_int_attributes,
        resource_str_attributes,
        resource_complex_attributes,
        scope_name,
        scope_version,
        scope_bool_attributes,
        scope_double_attributes,
        scope_int_attributes,
        scope_str_attributes,
        scope_complex_attributes,
        span_hash
    )
VALUES
    (
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?
    )
`

// InsertSpanNestedLayoutNoHash inserts a span into a spans table in the Nested attribute
// layout, without the span_hash column, for tables that predate the idempotent-write
// migration and do not have the column.
const InsertSpanNestedLayoutNoHash = `
INSERT INTO
    spans (
        id,
        trace_id,
        trace_state,
        parent_span_id,
        name,
        kind,
        start_time,
        status_code,
        status_message,
        duration,
        bool_attributes.key,
        bool_attributes.value,
        double_attributes.key,
        double_attributes.value,
        int_attributes.key,
        int_attributes.value,
        str_attributes.key,
        str_attributes.value,
        complex_attributes.key,
        complex_attributes.value,
        events.name,
        events.timestamp,
        events.bool_attributes,
        events.double_attributes,
        events.int_attributes,
        events.str_attributes,
        events.complex_attributes,
        links.trace_id,
        links.span_id,
        links.trace_state,
        links.bool_attributes,
        links.double_attributes,
        links.int_attributes,
        links.str_attributes,
        links.complex_attributes,
        service_name,
        resource_bool_attributes.key,
        resource_bool_attributes.value,
        resource_double_attributes.key,
        resource_double_attributes.value,
        resource_int_attributes.key,
        resource_int_attributes.value,
        resource_str_attributes.key,
        resource_str_attributes.value,
        resource_complex_attributes.key,
        resource_complex_attributes.value,
        scope_name,
        scope_version,
        scope_bool_attributes.key,
        scope_bool_attributes.value,
        scope_double_attributes.key,
        scope_double_attributes.value,
        scope_int_attributes.key,
        scope_int_attributes.value,
        scope_str_attributes.key,
        scope_str_attributes.value,
        scope_complex_attributes.key,
        scope_complex_attributes.value
    )
VALUES
    (
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?
    )
`

// InsertSpanMapLayoutNoHash inserts a span into a spans table in the Map attribute layout,
// without the span_hash column, for tables that predate the idempotent-write migration and
// do not have the column.
const InsertSpanMapLayoutNoHash = `
INSERT INTO
    spans (
        id,
        trace_id,
        trace_state,
        parent_span_id,
        name,
        kind,
        start_time,
        status_code,
        status_message,
        duration,
        bool_attributes,
        double_attributes,
        int_attributes,
        str_attributes,
        complex_attributes,
        events.name,
        events.timestamp,
        events.bool_attributes,
        events.double_attributes,
        events.int_attributes,
        events.str_attributes,
        events.complex_attributes,
        links.trace_id,
        links.span_id,
        links.trace_state,
        links.bool_attributes,
        links.double_attributes,
        links.int_attributes,
        links.str_attributes,
        links.complex_attributes,
        service_name,
        resource_bool_attributes,
        resource_double_attributes,
        resource_int_attributes,
        resource_str_attributes,
        resource_complex_attributes,
        scope_name,
        scope_version,
        scope_bool_attributes,
        scope_double_attributes,
        scope_int_attributes,
        scope_str_attributes,
        scope_complex_attributes
    )
VALUES
    (
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?,
        ?
    )
`

// SelectSpansNestedLayout reads spans from a spans table in the Nested attribute layout.
const SelectSpansNestedLayout = `
SELECT
    id,
    trace_id,
    trace_state,
    parent_span_id,
    name,
    kind,
    start_time,
    status_code,
    status_message,
    duration,
    bool_attributes.key,
    bool_attributes.value,
    double_attributes.key,
    double_attributes.value,
    int_attributes.key,
    int_attributes.value,
    str_attributes.key,
    str_attributes.value,
    complex_attributes.key,
    complex_attributes.value,
    events.name,
    events.timestamp,
    events.bool_attributes.key,
    events.bool_attributes.value,
    events.double_attributes.key,
    events.double_attributes.value,
    events.int_attributes.key,
    events.int_attributes.value,
    events.str_attributes.key,
    events.str_attributes.value,
    events.complex_attributes.key,
    events.complex_attributes.value,
    links.trace_id,
    links.span_id,
    links.trace_state,
    links.bool_attributes.key,
    links.bool_attributes.value,
    links.double_attributes.key,
    links.double_attributes.value,
    links.int_attributes.key,
    links.int_attributes.value,
    links.str_attributes.key,
    links.str_attributes.value,
    links.complex_attributes.key,
    links.complex_attributes.value,
    service_name,
    resource_bool_attributes.key,
    resource_bool_attributes.value,
    resource_double_attributes.key,
    resource_double_attributes.value,
    resource_int_attributes.key,
    resource_int_attributes.value,
    resource_str_attributes.key,
    resource_str_attributes.value,
    resource_complex_attributes.key,
    resource_complex_attributes.value,
    scope_name,
    scope_version,
    scope_bool_attributes.key,
    scope_bool_attributes.value,
    scope_double_attributes.key,
    scope_double_attributes.value,
    scope_int_attributes.key,
    scope_int_attributes.value,
    scope_str_attributes.key,
    scope_str_attributes.value,
    scope_complex_attributes.key,
    scope_complex_attributes.value
FROM
    spans s`

// SelectSpansMapLayout reads spans from a spans table in the Map attribute layout.
// It selects the same columns in the same order as SelectSpansNestedLayout, so a span is
// scanned the same way from either layout.
const SelectSpansMapLayout = `
SELECT
    id,
    trace_id,
    trace_state,
    parent_span_id,
    name,
    kind,
    start_time,
    status_code,
    status_message,
    duration,
    mapKeys(bool_attributes),
    mapValues(bool_attributes),
    mapKeys(double_attributes),
    mapValues(double_attributes),
    mapKeys(int_attributes),
    mapValues(int_attributes),
    mapKeys(str_attributes),
    mapValues(str_attributes),
    mapKeys(complex_attributes),
    mapValues(complex_attributes),
    events.name,
    events.timestamp,
    arrayMap(m -> mapKeys(m), events.bool_attributes),
    arrayMap(m -> mapValues(m), events.bool_attributes),
    arrayMap(m -> mapKeys(m), events.double_attributes),
    arrayMap(m -> mapValues(m), events.double_attributes),
    arrayMap(m -> mapKeys(m), events.int_attributes),
    arrayMap(m -> mapValues(m), events.int_attributes),
    arrayMap(m -> mapKeys(m), events.str_attributes),
    arrayMap(m -> mapValues(m), events.str_attributes),
    arrayMap(m -> mapKeys(m), events.complex_attributes),
    arrayMap(m -> mapValues(m), events.complex_attributes),
    links.trace_id,
    links.span_id,
    links.trace_state,
    arrayMap(m -> mapKeys(m), links.bool_attributes),
    arrayMap(m -> mapValues(m), links.bool_attributes),
    arrayMap(m -> mapKeys(m), links.double_attributes),
    arrayMap(m -> mapValues(m), links.double_attributes),
    arrayMap(m -> mapKeys(m), links.int_attributes),
    arrayMap(m -> mapValues(m), links.int_attributes),
    arrayMap(m -> mapKeys(m), links.str_attributes),
    arrayMap(m -> mapValues(m), links.str_attributes),
    arrayMap(m -> mapKeys(m), links.complex_attributes),
    arrayMap(m -> mapValues(m), links.complex_attributes),
    service_name,
    mapKeys(resource_bool_attributes),
    mapValues(resource_bool_attributes),
    mapKeys(resource_double_attributes),
    mapValues(resource_double_attributes),
    mapKeys(resource_int_attributes),
    mapValues(resource_int_attributes),
    mapKeys(resource_str_attributes),
    mapValues(resource_str_attributes),
    mapKeys(resource_complex_attributes),
    mapValues(resource_complex_attributes),
    scope_name,
    scope_version,
    mapKeys(scope_bool_attributes),
    mapValues(scope_bool_attributes),
    mapKeys(scope_double_attributes),
    mapValues(scope_double_attributes),
    mapKeys(scope_int_attributes),
    mapValues(scope_int_attributes),
    mapKeys(scope_str_attributes),
    mapValues(scope_str_attributes),
    mapKeys(scope_complex_attributes),
    mapValues(scope_complex_attributes)
FROM
    spans s`

// SearchTraceIDsBase is the inner SQL fragment for finding distinct trace IDs,
// up to and including its FROM clause. The caller adds FINAL when the spans
// table supports it, and then SearchTraceIDsWhere.
const SearchTraceIDsBase = `SELECT DISTINCT
    s.trace_id
FROM spans s`

// SearchTraceIDsWhere starts the predicates of SearchTraceIDsBase with a no-op
// predicate (`WHERE 1=1`) so that additional filters can be appended
// unconditionally using `AND` without needing to check whether this is the first
// WHERE clause.
const SearchTraceIDsWhere = `WHERE 1=1`

// SelectTraceIDPage is the start of the statement that finds one page of the traces that have
// a matching span. It selects, for each trace, the latest start time among its matching spans
// and the trace ID, which are the two values that the traces are ordered by and that the next
// page continues from.
const SelectTraceIDPage = `SELECT
    max(s.start_time),
    s.trace_id
FROM spans s
WHERE 1=1`

// SelectTraceSummaries is the start of the statement that computes one summary row per trace.
// The caller appends the WHERE clause that selects the spans and a GROUP BY on the trace ID. An
// orphan is a span that has a parent ID, and that ID is not the ID of any span of the trace.
const SelectTraceSummaries = `
WITH
    argMinIf((s.service_name, s.name), s.start_time, s.parent_span_id = '') AS root_span,
    sumMap([s.service_name], [toUInt64(1)], [toUInt64(s.status_code = 'Error')]) AS services,
    sumMap([s.id, s.parent_span_id], [toUInt64(1), 0], [toUInt64(0), 1]) AS span_id_counts
SELECT
    s.trace_id AS trace_id,
    root_span.1 AS root_service_name,
    root_span.2 AS root_operation_name,
    min(s.start_time) AS min_start_time,
    max(addNanoseconds(s.start_time, s.duration)) AS max_end_time,
    count() AS span_count,
    countIf(s.status_code = 'Error') AS error_span_count,
    arraySum(arrayMap((id, id_span_count, child_count) -> if(id_span_count = 0 AND id != '', child_count, 0), span_id_counts.1, span_id_counts.2, span_id_counts.3)) AS orphan_span_count,
    services.1 AS service_names,
    services.2 AS service_span_counts,
    services.3 AS service_error_span_counts
FROM
    spans s`

// SelectTraceIDTimestamps looks up global trace bounds only for the selected IDs.
const SelectTraceIDTimestamps = `SELECT
    trace_id,
    min(start) AS start,
    max(end) AS end
FROM trace_id_timestamps
WHERE trace_id IN (?)
GROUP BY trace_id`

const SelectServices = `
SELECT
    name
FROM
    services
GROUP BY name
`

const SelectOperationsAllKinds = `
SELECT
    name,
    span_kind
FROM
    operations
WHERE
    service_name = ?
GROUP BY name, span_kind
`

const SelectOperationsByKind = `
SELECT
    name,
    span_kind
FROM
    operations
WHERE
    service_name = ?
    AND span_kind = ?
GROUP BY name, span_kind
`

const SelectAttributeMetadata = `
SELECT
    attribute_key,
    type,
    level
FROM
    attribute_metadata`

// SelectHoistedColumn reads how the given table declares one column. The server formats the
// stored expression and the configured one before it compares their text, so a difference in
// spacing or in how a string literal is escaped does not count as a difference. An ordinary
// column has no expression to format, which formatQuerySingleLineOrNull reports as NULL and
// not as an error.
const SelectHoistedColumn = `
SELECT
    type,
    default_kind,
    default_expression,
    compression_codec,
    ifNull(formatQuerySingleLineOrNull(concat('SELECT ', default_expression)) = formatQuerySingleLine(concat('SELECT ', ?)), 0) AS same_expression
FROM system.columns
WHERE database = currentDatabase() AND table = ? AND name = ?`

// SelectHoistedTextIndex returns the tokenizer of the text index that the given table has on
// the given expression, and which of the preprocessor and postprocessor arguments the index
// has, and no row when the table has no such index. The expressions are compared as SelectHoistedColumn
// compares them. Both values are taken out of type_full, which holds the index type as the
// operator wrote it, with any other argument.
const SelectHoistedTextIndex = `
SELECT
    extract(type_full, 'tokenizer\\s*=\\s*''?(\\w+)') AS tokenizer,
    extractAll(type_full, '\\b((?:pre|post)processor)\\s*=') AS processor_arguments
FROM system.data_skipping_indices
WHERE database = currentDatabase() AND table = ? AND type = 'text'
    AND formatQuerySingleLine(concat('SELECT ', expr)) = formatQuerySingleLine(concat('SELECT ', ?))`

// SelectAttributeGroupType returns how the spans table declares the str_attributes group, and
// no row when the table does not exist. The server lists a Nested group as the array
// str_attributes.key, or as str_attributes when flatten_nested is off.
const SelectAttributeGroupType = `
SELECT type
FROM system.columns
WHERE database = currentDatabase() AND table = 'spans' AND name IN ('str_attributes', 'str_attributes.key')`

// SelectTableEngines returns the engine of each of the two named tables that exists in the
// current database. The engine is read from the server because the operator may have created
// the tables.
const SelectTableEngines = `
SELECT name, engine
FROM system.tables
WHERE database = currentDatabase() AND name IN (?, ?)`

const (
	TruncateSpans             = `TRUNCATE TABLE IF EXISTS spans`
	TruncateServices          = `TRUNCATE TABLE IF EXISTS services`
	TruncateOperations        = `TRUNCATE TABLE IF EXISTS operations`
	TruncateTraceIDTimestamps = `TRUNCATE TABLE IF EXISTS trace_id_timestamps`
	TruncateAttributeMetadata = `TRUNCATE TABLE IF EXISTS attribute_metadata`
	TruncateDependencies      = `TRUNCATE TABLE IF EXISTS dependencies`
)

const SelectDependencies = `
SELECT
    dependencies_json
FROM
    dependencies
WHERE
    timestamp >= fromUnixTimestamp64Nano(?)
    AND timestamp < fromUnixTimestamp64Nano(?)`

const InsertDependencies = `
INSERT INTO
    dependencies (timestamp, dependencies_json)
VALUES
    (?, ?)`

// FinalClause is the FINAL modifier a query over the spans table carries, or an
// empty string when the table engine does not support it. FINAL collapses the
// rows that ReplacingMergeTree keeps from a retried write.
func FinalClause(supported bool) string {
	if supported {
		return " FINAL"
	}
	return ""
}

// The metric queries hold %s where the caller writes FinalClause, because the
// spans table engine decides whether FINAL is allowed.
const SelectLatencies = `
SELECT
    toStartOfInterval(start_time, toIntervalSecond(?)) AS ts,
    service_name,
    quantile(?)(duration) / 1e6 AS val
FROM
    spans%s
WHERE
    start_time >= fromUnixTimestamp64Nano(?)
    AND start_time < fromUnixTimestamp64Nano(?)
    AND service_name IN (?)
    AND kind IN (?)
GROUP BY
    ts,
    service_name
ORDER BY
    ts`

const SelectLatenciesByOperation = `
SELECT
    toStartOfInterval(start_time, toIntervalSecond(?)) AS ts,
    service_name,
    name,
    quantile(?)(duration) / 1e6 AS val
FROM
    spans%s
WHERE
    start_time >= fromUnixTimestamp64Nano(?)
    AND start_time < fromUnixTimestamp64Nano(?)
    AND service_name IN (?)
    AND kind IN (?)
GROUP BY
    ts,
    service_name,
    name
ORDER BY
    ts`

const SelectCallRates = `
SELECT
    toStartOfInterval(start_time, toIntervalSecond(?)) AS ts,
    service_name,
    count(*) / ? AS val
FROM
    spans%s
WHERE
    start_time >= fromUnixTimestamp64Nano(?)
    AND start_time < fromUnixTimestamp64Nano(?)
    AND service_name IN (?)
    AND kind IN (?)
GROUP BY
    ts,
    service_name
ORDER BY
    ts`

const SelectCallRatesByOperation = `
SELECT
    toStartOfInterval(start_time, toIntervalSecond(?)) AS ts,
    service_name,
    name,
    count(*) / ? AS val
FROM
    spans%s
WHERE
    start_time >= fromUnixTimestamp64Nano(?)
    AND start_time < fromUnixTimestamp64Nano(?)
    AND service_name IN (?)
    AND kind IN (?)
GROUP BY
    ts,
    service_name,
    name
ORDER BY
    ts`

const SelectErrorRates = `
SELECT
    toStartOfInterval(start_time, toIntervalSecond(?)) AS ts,
    service_name,
    countIf(status_code = 'Error') / count(*) AS val
FROM
    spans%s
WHERE
    start_time >= fromUnixTimestamp64Nano(?)
    AND start_time < fromUnixTimestamp64Nano(?)
    AND service_name IN (?)
    AND kind IN (?)
GROUP BY
    ts,
    service_name
ORDER BY
    ts`

const SelectErrorRatesByOperation = `
SELECT
    toStartOfInterval(start_time, toIntervalSecond(?)) AS ts,
    service_name,
    name,
    countIf(status_code = 'Error') / count(*) AS val
FROM
    spans%s
WHERE
    start_time >= fromUnixTimestamp64Nano(?)
    AND start_time < fromUnixTimestamp64Nano(?)
    AND service_name IN (?)
    AND kind IN (?)
GROUP BY
    ts,
    service_name,
    name
ORDER BY
    ts`

//go:embed create_dependencies_table.sql
var CreateDependenciesTable string

//go:embed create_spans_table.sql
var CreateSpansTable string

//go:embed create_services_table.sql
var CreateServicesTable string

//go:embed create_services_mv.sql
var CreateServicesMaterializedView string

//go:embed create_operations_table.sql
var CreateOperationsTable string

//go:embed create_operations_mv.sql
var CreateOperationsMaterializedView string

//go:embed create_trace_id_timestamps_table.sql
var CreateTraceIDTimestampsTable string

//go:embed create_trace_id_timestamps_mv.sql
var CreateTraceIDTimestampsMaterializedView string

//go:embed create_attribute_metadata_table.sql
var CreateAttributeMetadataTable string

//go:embed create_attribute_metadata_mv.sql
var CreateAttributeMetadataMaterializedView string

//go:embed create_event_attribute_metadata_mv.sql
var CreateEventAttributeMetadataMaterializedView string

//go:embed create_link_attribute_metadata_mv.sql
var CreateLinkAttributeMetadataMaterializedView string

//go:embed create_distributed_table.sql
var CreateDistributedTable string
