# RFC 0027: The Meaning of a Time Range in a Query

- **Status:** Partially Implemented, M1 and M2 done
- **Author:** Yuri Shkuro
- **Created:** 2026-12-23
- **Last Updated:** 2026-12-29
- **Issue:** [#9002](https://github.com/jaegertracing/jaeger/issues/9002)
- **Related:** [RFC 0005](./0005-structured-query-filters.md), [RFC 0011](./0011-trace-summary-api.md), [RFC 0014](./0014-search-result-pagination.md), [RFC 0016](./0016-span-search.md), [RFC 0019](./0019-sql-query-surface.md), [RFC 0023](./0023-service-hops.md), [RFC 0026](./0026-service-behavior-rules.md)

---

## Abstract

Every search in Jaeger takes a time range, and so does every request for the dependency graph. A trace is a set of spans, and each span has a `start_time` and an end time, so a range of two instants does not say which timestamp is compared with it, or whether a timestamp equal to a bound is in the range. In the code that exists before this RFC, every storage backend compares the range of a trace search with the `start_time` of a span. Trace search applies two different pairs of operators to the two bounds, depending on the backend, and neither is the pair that the API definition documents.

This RFC defines the meaning once, as rules that every query must follow.

- A time range must be half-open, `[from, to)`: it contains its lower bound and does not contain its upper bound.
- A search must compare the range with the `start_time` of a span, as one more condition on the span that satisfies the rest of the query.
- A span search whose filter can match only spans of the trace IDs that it names must be accepted without a time range.
- An aggregate query, such as the dependency graph, must assign each item that it counts to a range by one timestamp of that item, so that each item belongs to one of two adjacent ranges.
- When a caller asks for aggregates over all spans of a trace or another entity, the time range must not limit those spans.
- An aggregate query that returns a time series must round the `start_time` of each span down to a multiple of the step, so that its buckets are `[T, T + step)`. A row must identify its bucket by the lower bound, and a data point of the service metrics must carry the upper bound of the last bucket that it covers.
- The time range must have one meaning. A caller that asks about another timestamp, such as which spans were running at an instant, writes that as an explicit condition of the query.

The RFC gives the reasons for each rule, surveys how other tracing systems answer the same two questions, and lists the changes that bring the Jaeger implementations in line with the rules.

## 1. Motivation

### 1.1 The two questions that a range leaves open

A user interface for trace search asks for one time range, a "from" and a "to". A query language leaves nothing open, because the user writes each comparison: `start_time >= a AND end_time < b` says which timestamp and which operator. A time picker gives two instants and nothing else, and the system that receives the two instants has to decide two things.

1. **Which timestamp is compared.** A span has a `start_time` and an end time. A trace has an earliest span start and a latest span end. A record also has the time at which it was written. Each of these timestamps is a defensible answer, and section 2 shows that each is in use.
2. **Whether a bound is in the range.** A span that starts exactly at "to" is in the range `[from, to]` and is not in the range `[from, to)`.

The second question looks academic for a timestamp in nanoseconds. It stops being academic in three situations. A client that pages through a long period one hour at a time asks for adjacent ranges, and a span on a bound is returned twice or not at all. An aggregate query over adjacent ranges counts that span twice, so that the hourly counts do not add up to the daily count. A backend that stores the `start_time` in milliseconds or in seconds puts many spans exactly on a bound.

### 1.2 What Jaeger does today

All five storage backends compare the range with the `start_time` of a span, and a trace matches when one of its spans matches. The backends differ in the bounds, and the documents disagree with the code and with each other. In the table, a long path is written in parts that form one path, so that the column can wrap.

| Source | Lower bound | Upper bound |
| --- | --- | --- |
| api_v3 definition, `proto/api_v3/` `query_service.proto:122-136` in [jaeger-idl](https://github.com/jaegertracing/jaeger-idl/blob/main/proto/api_v3/query_service.proto) [\[1\]](https://github.com/jaegertracing/jaeger-idl/blob/main/proto/api_v3/query_service.proto) | inclusive | exclusive |
| [RFC 0019](./0019-sql-query-surface.md), section 4.2, "Time window" | inclusive | inclusive |
| Elasticsearch and OpenSearch, `internal/storage/v2/` `elasticsearch/tracestore/core/` `reader.go:544-551` | `>=` | `<=` |
| ClickHouse, `internal/storage/v2/` `clickhouse/tracestore/` `query_builder.go:129-139` | `>=` | `<=` |
| Badger, `internal/storage/v1/` `badger/spanstore/` `reader.go:194` | `>=` | `<=` |
| Memory, `internal/storage/v2/` `memory/` `tenant.go:299-308` | `>=` | `<=` |
| Cassandra, `internal/storage/v1/` `cassandra/spanstore/` `reader.go:52-76` | `>` | `<` |

The api_v3 handler passes `start_time_max` to the storage unchanged, so no backend applies the pair of bounds that the definition documents: four backends include the upper bound, and Cassandra excludes the lower bound. The OpenAPI file and the Python SDK repeat the definition. The SQL compiler in `internal/sqlquery` follows RFC 0019 and treats both bounds as inclusive.

The backends also differ in the unit of the comparison:

- Elasticsearch and OpenSearch compare a trace search in milliseconds and a span search in microseconds.
- Cassandra and Badger compare in microseconds.
- Memory and ClickHouse compare in nanoseconds.

The dependency graph and the queries for the service metrics apply a time range as well, and they do not agree with trace search or with each other:

| Query | Backend | Compared timestamp | Lower bound | Upper bound |
| --- | --- | --- | --- | --- |
| Dependency graph | Elasticsearch and OpenSearch | timestamp of a stored dependency record | `>=` | `<=` |
| Dependency graph | Cassandra | timestamp of a stored dependency record | `>=` | `<` |
| Dependency graph | ClickHouse | timestamp of a stored dependency record | `>=` | `<` |
| Dependency graph | Badger | `start_time` of a span; a matching span selects the whole trace | `>=` | `<=` |
| Dependency graph | Memory | `start_time` of a span; a matching span selects the whole trace | `>` | `<` |
| Service metrics | Elasticsearch and OpenSearch | `start_time` of a span | `>=` | `<=` |
| Service metrics | ClickHouse | `start_time` of a span | `>=` | `<` |

Badger and Memory compute the dependency graph when it is requested. Each of them selects the traces that have a span in the range and counts every call of each selected trace. A trace that crosses a bound is selected by both adjacent ranges, so each of its calls is counted twice. [Issue #9002](https://github.com/jaegertracing/jaeger/issues/9002) [\[2\]](https://github.com/jaegertracing/jaeger/issues/9002) reports a different symptom of the same code in the Memory backend, that a span exactly on a bound does not select its trace, and proposes inclusive bounds. Inclusive bounds do not stop the double count.

Section 6 lists every place that applies a time range, with its location in the code.

### 1.3 Goals and non-goals

The RFC has three goals:

- One written contract for the time range of every query, which a storage backend, an API handler and a client can be checked against.
- The same result for the same query on every storage backend, for a span exactly on a bound as well as for any other span, when the bounds are whole units of the backend (section 3.6).
- Adjacent ranges that count every span once, so that a client can page through time and can sum counts of the spans that start in each range.

Apart from the span search by trace ID without a time range (section 3.7), the RFC does not change which queries Jaeger can answer. It adds no parameter to an API, and it leaves the choice of a time range in Jaeger UI as it is.

## 2. Industry analysis

The survey covers thirteen systems. Nine are open source and were studied in their source code, at the commits in the table below. Four are closed products and were studied in their public documentation. Appendix A lists the code that backs each statement about an open-source system.

| System | Repository | Commit | Commit date |
| --- | --- | --- | --- |
| Tempo | [grafana/tempo](https://github.com/grafana/tempo) [\[3\]](https://github.com/grafana/tempo) | `27bf2f5e6` | 2026-07-09 |
| Grafana, Tempo data source | [grafana/grafana](https://github.com/grafana/grafana) [\[4\]](https://github.com/grafana/grafana) | `d97210055` | 2026-05-08 |
| Zipkin | [openzipkin/zipkin](https://github.com/openzipkin/zipkin) [\[5\]](https://github.com/openzipkin/zipkin) | `942bbe9b3` | 2026-12-05 |
| Zipkin API definition | [openzipkin/zipkin-api](https://github.com/openzipkin/zipkin-api) [\[6\]](https://github.com/openzipkin/zipkin-api) | `069ec8d1c` | 2024-01-17 |
| OpenSearch Trace Analytics | [opensearch-project/dashboards-observability](https://github.com/opensearch-project/dashboards-observability) [\[7\]](https://github.com/opensearch-project/dashboards-observability) | `9dc32b3c` | 2026-06-19 |
| Langfuse | [langfuse/langfuse](https://github.com/langfuse/langfuse) [\[8\]](https://github.com/langfuse/langfuse) | `bc4f4d80a` | 2026-08-21 |
| MLflow | [mlflow/mlflow](https://github.com/mlflow/mlflow) [\[9\]](https://github.com/mlflow/mlflow) | `12a058aeb` | 2026-11-12 |
| OpenLIT | [openlit/openlit](https://github.com/openlit/openlit) [\[10\]](https://github.com/openlit/openlit) | `24224bdf` | 2026-08-13 |
| Opik | [comet-ml/opik](https://github.com/comet-ml/opik) [\[11\]](https://github.com/comet-ml/opik) | `70ed188ef4` | 2026-08-21 |
| Phoenix | [Arize-ai/phoenix](https://github.com/Arize-ai/phoenix) [\[12\]](https://github.com/Arize-ai/phoenix) | `c08877f47` | 2026-08-21 |
| Braintrust Python SDK | [braintrustdata/braintrust-sdk-python](https://github.com/braintrustdata/braintrust-sdk-python) [\[13\]](https://github.com/braintrustdata/braintrust-sdk-python) | `fff5bd26d` | 2026-07-21 |

Several commits are months older than this RFC, so a statement about one of those systems describes the system at its commit date. The closed products are Braintrust, Datadog, Honeycomb and LangSmith. The API references of AWS X-Ray and Google Cloud Trace are cited for one point each.

### 2.1 What each system does

The table groups the systems as general-purpose tracing systems, open-source GenAI tools and commercial products. The "From / to" column gives the operator that the system applies to the lower and to the upper bound of the range.

| System | Timestamp compared with the range | What the range selects | From / to |
| --- | --- | --- | --- |
| Tempo, trace search | start and end of the trace: earliest span start, latest span end | a trace whose extent overlaps the range | `trace_end >= from` / `trace_start <= to`, in whole seconds |
| Tempo, TraceQL metrics | `start_time` of a span | each span, assigned to one time bucket of the metrics query | `>` / `<=` |
| Zipkin | `start_time` of a span | on Elasticsearch, a trace with at least one span in the range | `>=` / `<=` |
| OpenSearch Trace Analytics | `start_time` of a span | a trace with at least one span in the range | `>=` / `<=` |
| Langfuse | `timestamp` of a trace, `start_time` of an observation (Langfuse's name for a span) | a trace or an observation, by its own row | user interface `>=` / `<=`; public API `>=` / `<` |
| MLflow | `start_time` of the trace, which is the earliest span start | a trace, by its own row | trace list of the user interface `>` / `<`; trace metrics queries `>=` / `<=` |
| OpenLIT | `Timestamp` of a span | each span | `>=` / `<=` |
| Opik | time encoded in the UUIDv7 id of a trace or span | a trace or a span, by its own id | `>=` / `<=` |
| Phoenix | `start_time` of a span; `start_time` of a trace, which is the earliest span start | a span or a trace; a session by overlap | `>=` / `<` |
| Braintrust | `created` of a span | a trace with at least one span in the range | `>=` / `<=` in the "Created between" filter |
| Datadog | end time of a span | a span | not documented |
| Honeycomb | `start_time` of a span; end time on request | a span | not documented |
| LangSmith | `start_time` of a run (LangSmith's name for a span) | a run | not documented |

### 2.2 Which timestamp is compared

Most of the systems compare a `start_time` and do not look at the end time in their default query. They apply the following rules.

**The `start_time` of each span, where the range selects spans.** OpenLIT lists spans and compares the `Timestamp` column of each. Honeycomb does the same by default. LangSmith compares the `start_time` of each run. Tempo's TraceQL metrics assign each span to a time bucket by the `start_time` of the span.

**A timestamp of each span, where one matching span selects the trace.** OpenSearch Trace Analytics and Zipkin on Elasticsearch compare the `start_time` of every span, as Jaeger does. Each of them filters spans, collects the trace IDs of the spans that match, and returns those traces whole, including the spans that are outside the range. A long trace therefore appears in every range that contains the `start_time` of one of its spans. Braintrust applies the same rule to the `created` field of every span, and its documentation states it: a "Created between" filter "is equivalent to `any_span(created >= '…' AND created <= '…')`" ([Braintrust knowledge base](https://docs.braintrust.dev/kb/traces-vs-spans-created-filter-and-date-discrepancies.md) [\[14\]](https://docs.braintrust.dev/kb/traces-vs-spans-created-filter-and-date-discrepancies.md)).

**One timestamp for the trace.** Langfuse stores a `timestamp` on the trace row. Phoenix stores the earliest span start on the trace row and lowers it when an earlier span arrives. MLflow does the same, unless the client created the trace with the `start_trace()` call, in which case MLflow keeps the timestamp that the client sent. With one timestamp for the trace, a trace appears in one range, unless the timestamp is equal to a bound that two adjacent ranges both include.

**Overlap of the trace with the range.** Tempo's trace search keeps a trace when the trace ends at or after "from" and starts at or before "to". Tempo stores the earliest span start and the latest span end as two columns of the trace in each parquet block, and the search compares those columns, not the spans. Phoenix applies the same test to sessions only. A session is a group of traces that share a session id, and the code comment states the rule: "a session is included iff [start_time, end_time] intersects [time_range.start, time_range.end)".

**The end time of the span.** Datadog's Spans Search API compares the range with the end time of a span. Its reference says so in the description of the `sort` parameter, where it names `end_timestamp` as "the same time that `filter.from` and `filter.to` apply to" ([Datadog Search spans API](https://docs.datadoghq.com/api/latest/spans/search-spans.md) [\[15\]](https://docs.datadoghq.com/api/latest/spans/search-spans.md)).

**The time at which the client created the record.** Braintrust's documentation describes `created` as "the time a span was ingested" ([Braintrust SQL charts](https://docs.braintrust.dev/observe/dashboards/sql-charts.md) [\[16\]](https://docs.braintrust.dev/observe/dashboards/sql-charts.md)), but the Python SDK sets the field from the clock of the client when it builds the span object. Opik has no timestamp column in its filter. It compares the UUIDv7 id of the trace or span with two ids that it builds from the bounds of the range. The first 48 bits of a UUIDv7 are a time in milliseconds, and the Opik Python SDK takes that time from the clock of the client, or from a timestamp that the caller supplies.

None of the user interfaces that were studied in source asks for more than one range, and none offers a choice of timestamp next to the time picker. Two APIs offer the choice as a parameter:

- Honeycomb's query specification has a `time_basis` field. By default "the time range applies to span start times". The only supported value of the field, `EVENT_END_TIMESTAMP()`, compares the range with "the end time of each span (its start time plus its duration)" ([Honeycomb Query Specification](https://docs.honeycomb.io/api/query-specification/) [\[17\]](https://docs.honeycomb.io/api/query-specification/)).
- The `GetTraceSummaries` call of AWS X-Ray takes a `TimeRangeType` parameter with three values: "TraceId (trace start time), Event (trace update time), or Service (trace segment end time)" ([AWS X-Ray GetTraceSummaries](https://docs.aws.amazon.com/xray/latest/api/API_GetTraceSummaries.html) [\[18\]](https://docs.aws.amazon.com/xray/latest/api/API_GetTraceSummaries.html)).

MLflow and Braintrust offer the choice only in their query languages, where the user writes the comparison.

### 2.3 Whether the bounds are inclusive

**Closed on both sides, `[from, to]`.** Tempo's trace search, Zipkin, OpenSearch Trace Analytics, OpenLIT, Opik, the Langfuse user interface, the trace metrics queries of MLflow and Braintrust's "Created between" filter. Of the vendor documentation that was read, two sources state the bounds: the Braintrust knowledge base, in the expression that section 2.2 quotes, and Google Cloud Trace v1, in words: "Start of the time interval (inclusive)", and the same wording for the end ([Cloud Trace traces.list](https://docs.cloud.google.com/trace/docs/reference/v1/rest/v1/projects.traces/list) [\[19\]](https://docs.cloud.google.com/trace/docs/reference/v1/rest/v1/projects.traces/list)).

**Closed at the lower bound and open at the upper bound, `[from, to)`.** Phoenix, in every query, with the GraphQL input field documented as "Right exclusive", and the Langfuse public API.

**Open at the lower bound and closed at the upper bound, `(from, to]`.** Tempo's TraceQL metrics. A metrics query splits the range into buckets, and each span has to fall in exactly one bucket. Tempo's code comment states that "intervals are right-closed", and a bucket carries the timestamp of its upper bound. Before version 2.9 Tempo used `[from, to)` and a bucket carried the timestamp of its lower bound. [PR 5366](https://github.com/grafana/tempo/pull/5366) [\[20\]](https://github.com/grafana/tempo/pull/5366) changed both, and states two goals: "Align behaviour with Prometheus" and "Solve problem with the last bucket that is always empty". The trace search of Tempo was not changed and stays closed on both sides.

**Open on both sides, `(from, to)`.** The trace list of the MLflow user interface.

**Not documented.** Datadog, Honeycomb and LangSmith. The LangSmith API reference names the compared field ("the lower bound for run start_time") without saying whether the bound is inclusive ([LangSmith runs query](https://reference.langchain.com/python/langsmith/_openapi_client/resources/runs/AsyncRunsResource/query_v2) [\[21\]](https://reference.langchain.com/python/langsmith/_openapi_client/resources/runs/AsyncRunsResource/query_v2)).

A system that rounds a bound to a coarser unit changes which traces match, whatever the operator is. Tempo's search API takes whole seconds, and Grafana drops the fraction of a second from the value of the time picker. Tempo compares the bound that it rounded down with a column in nanoseconds. A "to" of 12:00:00.200 becomes 12:00:00, so a trace that starts at 12:00:00.100 is not found.

### 2.4 What the survey shows

Three observations from the survey shape the rules of section 3.

- **A system that needs each item in exactly one range uses a half-open range.** Tempo's metrics have to put each span in one bucket, and Phoenix documents its upper bound as exclusive. Most of the systems with two closed bounds only list results, where a span on a bound that is listed twice costs nothing visible.
- **A system that matches spans and lists traces has a mismatch to explain.** Braintrust documents it: its filter selects a trace when one span is in the range, while the "Created" column of the list shows the time of the root span, so a filter for August can list a trace whose column shows a date in July [\[14\]](https://docs.braintrust.dev/kb/traces-vs-spans-created-filter-and-date-discrepancies.md). Jaeger has the same property, and section 3.4 states it as intended behavior.
- **A system that loads a matched trace with the range of the search loses spans.** Honeycomb documents the failure. Its trace view "is backed by a query for all spans with a particular trace ID within a time range. […] If any spans have a starting timestamp outside that time range, then the database would not return them" ([Honeycomb troubleshooting](https://docs.honeycomb.io/troubleshoot/common-issues/data-in-honeycomb) [\[22\]](https://docs.honeycomb.io/troubleshoot/common-issues/data-in-honeycomb)). Langfuse, Grafana and Jaeger on Elasticsearch avoid it by loading the trace with a second, wider range.

## 3. Design

### 3.1 Terms

- A **time range** is the pair of instants that a query carries: `start_time_min` and `start_time_max` in a trace search, and the instants that a request for the dependency graph or for service metrics derives from its end time and its lookback. The first instant is the **lower bound** and the second is the **upper bound**.
- A **search** is a query that selects spans by conditions and returns spans, traces, trace IDs or trace summaries: `FindTraces`, `FindTraceIDs`, the trace summaries of [RFC 0011](./0011-trace-summary-api.md), the `FindSpans` method of [RFC 0016](./0016-span-search.md), and any query that returns values of each matching span.
- An **aggregate query** is a query that counts or sums over many spans and returns the totals and not the spans. Examples are the query for the dependency graph, the query for the service metrics of the Monitor tab on the backends that compute them from spans, and a query that returns a count or a sum for each group of spans. A trace summary is part of the result of a search, and it always covers every span of its trace (section 3.4).
- An **entity** is what a set of spans with a common identifier stands for, such as a trace or a session. A time bucket is not an entity.
- A **time series** is the result of an aggregate query that computes its totals once for each step of the time range and not once for the whole range. The service metrics are the one time series that the storage backends compute from spans.
- A **bucket** is a time range that is one step long and whose lower bound is a multiple of the step. A query for a time series assigns each span of its time range to one bucket. A bucket is itself a time range, so the rule of section 3.2 for the bounds applies to it. When a bound of the query is not a multiple of the step, the first or the last bucket extends outside the time range of the query and holds only the spans that are also in that time range.
- A **data point** is the total that an aggregate query computes for one bucket, or for several consecutive buckets, together with the one timestamp that stands for those buckets in the time series. The buckets have bounds and the data point has one timestamp, so a rule has to say which instant the data point carries.
- The **window** of a data point is the period that the data point covers. It is one bucket, or several consecutive buckets when the request asks for a rate over a period that is longer than the step.
- The **compared timestamp** is the timestamp of a stored item that a backend compares with the time range: the `start_time` of a span, or the timestamp of a stored dependency record.

### 3.2 A time range is half-open

This RFC defines a time range as the set of instants `t` with `lower bound <= t < upper bound`. The lower bound is in the range and the upper bound is not.

- A storage backend must select an item whose compared timestamp is equal to the lower bound of the range.
- A storage backend that stores the compared timestamp in nanoseconds must not select an item whose compared timestamp is equal to the upper bound of the range. A backend that stores it in a coarser unit must follow section 3.6.
- An API handler must pass both bounds to the storage backend as the caller sent them. It must not move a bound to turn one kind of range into another. The SQL compiler is not such a handler: it receives operators and not bounds, and section 3.9 states how it must translate them.

Two ranges where the upper bound of the first is the lower bound of the second then have no instant in common and no instant between them. As a result, a span search that pages through time returns every span once, and the counts of the spans in adjacent ranges add up to the count over their union. Counts of traces or other entities, and aggregates that cover spans other than the matching ones, do not in general add up (section 3.5). A trace search returns a matched trace whole (section 3.4), so a trace that has a matching span in each of two adjacent ranges is in the result of both, and a client that pages through time with a trace search must drop the traces that it has already received. Section 4.2 compares the half-open range with the other choices of bounds.

### 3.3 A search compares the `start_time` of a span

Jaeger defines a search as a set of conditions that one span has to satisfy together: a trace matches when it has a span of the requested service, with the requested operation, the requested attributes and a duration within the requested limits. This RFC makes the time range one more condition on that span.

- A storage backend must compare the time range of a search with the `start_time` of a span.
- A storage backend that evaluates all conditions of a search on one span must evaluate the time range on that span. A trace must not match because one of its spans satisfies the other conditions and a different span starts in the range.
- A storage backend that answers a search with one index query for each condition must apply the time range in each of those queries.

The third rule covers Cassandra and Badger. Each of them looks up the service, the operation and each tag in a separate index and intersects the results by trace ID, so two conditions of one search can be satisfied by two spans of the trace. Those backends do not declare the `SameSpanConjunction` capability, and this RFC does not change that. With the third rule, every span that satisfies a condition also starts in the range.

The `start_time` is the compared timestamp for two reasons. The first is the definition of a search above: the range has to be a condition that the backend can evaluate on the span that it is already testing, and not a condition on the trace as a whole. The second is cost. Every persistent backend partitions, sorts or indexes its spans by `start_time`, so a condition on the `start_time` also bounds how much of the storage a search scans. A test of whether a span overlaps the range compares two timestamps with two bounds, and one of the two, the end time, is the sum of the `start_time` and the duration, which no backend can use to skip storage. Section 4.1 compares the `start_time` with the end time and with two overlap tests.

### 3.4 A matched trace is returned whole

The time range selects traces. It does not select which spans of a selected trace are returned.

- A search for traces must return every span of each trace that matched, including the spans that start outside the time range.
- A storage backend must not apply the time range of the search when it loads the spans of a trace that matched.
- A storage backend that needs a time range to bound the load must use a range that is wider than the range of the search by the longest trace that it supports.

As a result, the list of results can show a trace whose own `start_time` is before the lower bound of the range: the trace matched through a later span, and the list shows the `start_time` of the trace. This is intended. A long trace appears in every range in which one of its spans matches. A trace summary is computed over every span of the matched trace in the same way. A search for spans returns spans and not traces, so it returns only the spans that start in the range.

In this RFC "every span" and "whole" mean that the time range adds no filter: a backend leaves out no span of a matched trace because of when the span starts. The words do not override a limit that [RFC 0026](./0026-service-behavior-rules.md) requires. A response that is cut at such a limit, for example at `max_spans_per_trace`, follows this RFC, and R6 of RFC 0026 requires the response to say that it was cut.

### 3.5 An aggregate query assigns each item to one range

An aggregate query counts items, and one timestamp of each item places it in exactly one of two adjacent ranges. Aggregates over all spans of an entity, described below, also cover items of other ranges.

- A storage backend that answers an aggregate query must assign each item to a time range by one timestamp of that item, and must compare that timestamp as section 3.2 defines.
- A storage backend must not test whether a whole trace lies inside the range, or whether a trace overlaps the range, to decide whether the items of that trace are counted.

For the dependency graph the item is a call between two services, which [RFC 0023](./0023-service-hops.md) names a "hop" between two service nodes.

- A storage backend that computes the dependency graph from spans must count a hop in the range that contains the `start_time` of the entry span of the callee node.
- When the callee reported no spans, the backend must use the `start_time` of the span of the caller that made the call.

As a result, a trace that crosses a bound contributes each of its calls to the range that contains the `start_time` of the entry span of the callee. No call is lost and none is counted in two ranges. Badger and Memory compute the dependency graph from spans when it is requested, and this rule changes what they count. Elasticsearch, OpenSearch, Cassandra and ClickHouse read dependency records that a job outside this repository computed in advance, each with one timestamp that the job wrote. Such a backend must assign each record to a range by the timestamp of the record. How the job assigns calls to a record is outside this RFC.

An aggregate query that returns a time series assigns each span to a bucket, and a bucket is a time range.

- A storage backend that computes a time series from spans must round the `start_time` of each span down to a multiple of the step, so that the bucket of the instant `T` is `[T, T + step)`.
- A row of an aggregate query must identify its bucket by the lower bound of the bucket.

The query for the service metrics that a backend computes from spans is such an aggregate query, and the API of the service metrics turns its buckets into data points. The window of a data point is one bucket, or `n` consecutive buckets for a rate over `n` steps.

- A storage backend that computes service metrics from spans must return each data point with the upper bound of the last bucket of its window.
- A storage backend must compute a data point from every span that starts in its window and before the upper bound of the time range of the request, including a span that starts before the lower bound of that time range.

Because of the second rule, a query for service metrics counts spans outside its time range. For the service metrics, the time range selects the data points that the request returns, and the window of each data point selects the spans that the data point counts. Without the rule, the first data points of a rate over five steps would count fewer than five buckets.

When the upper bound of the request is not a multiple of the step, the last bucket ends after the upper bound of the request. As a result, the last data point counts only the spans that start before the upper bound of the request, and it carries a timestamp that is later than that upper bound by less than one step.

The service metrics that Jaeger reads from Prometheus are computed by Prometheus from samples, and the rules of this RFC do not apply to them. Prometheus returns a data point with the end of its window, so the first rule gives the data points of the three metrics backends the same meaning. Section 4.4 compares the two instants that a data point can carry.

The other aggregate queries select spans by conditions and compute values such as counts and sums. For them the item is a span.

- A storage backend that answers such a query must assign each span to the time range of the query by the `start_time` of the span, and only a span in the range can match the query.

Such a query can group spans by entity. The time range selects which spans match, and therefore which entities the result holds. The aggregates of an entity cover one of three sets of spans, and the query determines which:

1. The matching spans, all of which start in the range.
2. Every span of the entity that starts in the range, whether or not the span matches.
3. Every span of the entity, whenever the span started.

The first two sets follow the rule above. The range does not bound the third set, as it does not bound a trace summary (section 3.4):

- A storage backend that aggregates the third set must not apply the time range of the query to the spans that it aggregates.

"Every span" has the meaning of section 3.4, so a limit that [RFC 0026](./0026-service-behavior-rules.md) requires still applies.

With the first two sets, an entity whose spans start on both sides of a bound is described by the spans in the range only. With the first set, its sums and counts in two adjacent ranges therefore add up to those over their union. The second set keeps that property when each range that holds spans of the entity also holds a matching one, as in a query with no filter. With the third set, the results of two adjacent ranges do not add up: an entity with a matching span in both ranges appears in both with its whole values.

The rules on rounding and on the lower bound of a bucket apply to any query that groups spans by a rounded `start_time`.

### 3.6 A backend with a coarser unit must not lose spans

Some storage backends store the compared timestamp in a unit that is coarser than the nanosecond of the API. Elasticsearch stores the `start_time` of a span in milliseconds for a trace search, and Cassandra stores it in microseconds. The rule covers the timestamp of a dependency record as well as the `start_time` of a span.

- A storage backend with a coarser unit must round the stored timestamp and the lower bound down to its unit, and must round the upper bound up to its unit.

As a result, a range whose bounds are whole units of the backend selects exactly the items that the nanosecond values select. A range whose bounds are not whole units selects those items, and it can also select an item that is less than one unit outside a bound. No item inside the range is lost. Section 4.3 compares this rule with rounding both bounds down. For the stored value `s` in the unit of the backend, the condition that the backend must apply is `floor(lower bound) <= s < ceil(upper bound)`.

### 3.7 Other questions about time are explicit conditions

The time range of a search is compared only with the `start_time` of a span (section 3.3). A caller asks any other question about time with a condition of the filter, on the built-in fields `span.startTime` and `span.endTime` that [RFC 0005](./0005-structured-query-filters.md) defines and [RFC 0019](./0019-sql-query-surface.md) exposes in SQL.

- The query service must not add a parameter that changes which timestamp the time range is compared with.

The time range does not control three things:

1. **When a span ended.** A caller selects the spans that ended in a period with a condition on `span.endTime`, for example `span.endTime >= a AND span.endTime < b`.
2. **Whether a span was running at an instant.** A caller selects such spans with a condition on both fields, for example `span.startTime < b AND span.endTime >= a` for the spans that were running at some instant of `[a, b)`.
3. **Whether a trace was in progress during a period.** No filter selects such traces. The condition is about the trace as a whole, RFC 0005 defines no field at the level of the trace, and this RFC does not add one.

Except as the next subsection says, the time range stays mandatory for a search with such a condition, and it still bounds the `start_time`. A caller that looks for spans running at an instant therefore sets the lower bound of the range earlier than that instant by the longest duration that it expects.

#### A span search by trace ID needs no time range

A search that returns spans, or values of each matching span, and whose filter can match only spans of the trace IDs that it names is the one search without a mandatory time range, because a lookup by trace ID is a legitimate request without a timestamp. The cost falls on the backends that prune by time: without a range, each searches the trace as widely as it does for a `GetTraces` request that names no time (entry 6.5.12).

| Filter | Time range |
| --- | --- |
| `span.traceID = A` | optional |
| `span.traceID = A OR span.traceID = B` | optional |
| `span.traceID = A AND resource.service = X` | optional |
| `span.traceID = A OR resource.service = X` | mandatory, because the second branch matches spans of any trace |

A time range that the caller sends with such a search still applies, with the meaning of sections 3.2 and 3.3.

### 3.8 The start and end timestamps of a `GetTraces` request

A request for a trace by its ID carries two optional instants: `Start` and `End` in the `GetTraceParams` type of the storage API, and `start_time` and `end_time` in the `GetTraceRequest` message of api_v3. A search can return such a pair with each trace that it finds, in the `FoundTraceID` type. This RFC does not define what a search puts in the pair: the pair has a meaning only to the `GetTraces` method of the backend that returned it.

The pair tells a backend which data it can skip when it loads the trace. The contract of a load by trace ID is:

- Both timestamps are optional. When a request has neither, the server SHOULD return every span of the trace. As in section 3.4, a limit that RFC 0026 requires may cut the trace.
- When a request has a timestamp, a backend MAY skip the data that is older than the first timestamp or newer than the second, by a margin that the backend chooses. A backend may also ignore the pair.
- A caller SHOULD pass the pair that a search returned for that trace. With other values, the server MAY return an incomplete trace.
- A response that is incomplete because of the pair does not say so. R6 of RFC 0026 requires a statement only for a trace that is cut at a limit, and a backend that skips data does not know whether the data held spans of the trace.

Elasticsearch and ClickHouse bound the load by the pair. The margin of Elasticsearch is the `max_trace_duration` setting, 24 hours by default, on both sides, and ClickHouse has no margin. Cassandra, Badger and Memory ignore the pair.

The two backends differ in the pair that a search returns. ClickHouse returns the earliest and the latest span start of the trace among the spans that are stored when the search runs. Elasticsearch returns the time range of the search, because it does not store the time bounds of a trace. As a limitation of Elasticsearch, a trace with spans that start more than `max_trace_duration` before or after the time range of the search is therefore returned without those spans, even when the caller passes the pair that the search returned. An operator who has such traces raises `max_trace_duration`. A request without the pair does not always avoid the loss: with periodic indices, Elasticsearch replaces a missing start with the current time minus `max_span_age`, 72 hours by default, so the load leaves out spans that are older than that start by more than the margin.

The two backends that use the pair compare both instants with the `start_time` of a span, and the names do not say so: `End` and `end_time` read as the end of the trace. This RFC renames the fields `Start` and `End` of the Go types `GetTraceParams` and `FoundTraceID` to `MinStartTime` and `MaxStartTime` (entry 6.6.8), after the `MinStartTime` field of `TraceSummary`. This RFC leaves the names in jaeger-idl as they are: `start_time` and `end_time` in `GetTraceRequest`, `ArchiveTraceRequest` and `GetTraceParams`, and `start` and `end` in `FoundTraceID`. A rename there would keep the gRPC wire format, which carries field numbers, but it would break every client and every remote storage server that is compiled from the generated code. It would also change the OpenAPI file of api_v3, which takes the query parameters `startTime` and `endTime` of `GET /api/v3/traces/{trace_id}` from the same names.

### 3.9 Clients

Jaeger UI sends the current time, in milliseconds, as the upper bound of a relative range such as "last hour", and the chosen minute as the upper bound of a custom range. Under section 3.2 a span that starts exactly at that instant is not in the range. For a relative range no user can observe the difference, and for a custom range the span belongs to the range that starts at that minute. Jaeger UI needs no change for a search.

For the dependency graph Jaeger UI sends the current time and a lookback of seven days, and for the Monitor tab it sends the current time, a lookback and a step. The page of the dependency graph and the requests of the Monitor tab need no change. The Monitor tab sends the current time as the upper bound, which is rarely a multiple of the step, so the last data point carries a timestamp after that upper bound (section 3.5). The horizontal axis of a chart of the Monitor tab must therefore run to the upper bound of the request, or to the timestamp of the last data point when that timestamp is later.

- The query service must turn an end time and a lookback into the range `[end - lookback, end)`.

A caller that writes SQL states its own operators, and the SQL compiler turns them into the two bounds of the request.

- The SQL compiler must pass the instants of `start_time >= a`, of the lower end of `BETWEEN a AND b` and of `start_time < b` unchanged, as the lower bound `a` and the upper bound `b`.
- The SQL compiler must turn `start_time > a` into the lower bound `a + 1ns`, and must turn `start_time <= b` and the upper end of `BETWEEN` into the upper bound `b + 1ns`.

One nanosecond is the resolution of a `start_time`.

## 4. Alternatives considered

Legend: 🟢 good · 🟨 partial or with a caveat · ❌ poor.

### 4.1 Which timestamp a search compares

| Criterion | `start_time` of the span (proposed) | End time of the span | Overlap of the span with the range | Overlap of the trace with the range |
| --- | --- | --- | --- | --- |
| The condition is on the same span as the other conditions | 🟢 | 🟢 | 🟢 | ❌¹ |
| Every backend can use its partition or sort key to prune the data that it reads | 🟢 | 🟨² | 🟨² | ❌¹ |
| A span is in exactly one of two adjacent ranges | 🟢 | 🟢 | ❌ | ❌ |
| The search finds a trace that started before the range and is still running | 🟨³ | 🟨³ | 🟨³ | 🟢 |
| A range that is in the past gains no spans later | ❌⁴ | 🟨⁴ | ❌⁴ | ❌⁴ |
| Agrees with the existing behavior of every backend | 🟢 | ❌ | ❌ | ❌ |

- ¹ The overlap of a trace needs the earliest span start and the latest span end of the trace. Jaeger stores spans, the spans of a trace arrive at different times, and no backend keeps both values for a trace. The test would also be a condition on the trace and not on the span that satisfies the rest of the query, which is a different kind of search from the one that Jaeger defines.
- ² Every persistent backend partitions, sorts or indexes spans by `start_time`. The end time of the span and the overlap of the span would both keep the condition `start < upper bound`, which bounds the scan on one side. The other condition of each of the two options would be on the end time, `start + duration >= lower bound`, which would give no lower bound on the `start_time` unless the backend assumed a longest duration and scanned that much more. The overlap test would also cost more for each span: it would compare two timestamps with two bounds, where the `start_time` needs one timestamp.
- ³ An OpenTelemetry SDK exports a span when the span ends ([OpenTelemetry trace SDK specification](https://opentelemetry.io/docs/specs/otel/trace/sdk/#span-processor) [\[23\]](https://opentelemetry.io/docs/specs/otel/trace/sdk/#span-processor)). A span that is still running is therefore not in the storage, and no condition on spans finds it. A condition on spans finds the trace when another of its spans is in the range.
- ⁴ A span that starts in a range and ends after it arrives in the storage after the range is in the past. With the end time as the compared timestamp, a past range would change only by the delay of the ingestion pipeline. This would matter to an alert that evaluates a range once, and not to a search.

This RFC recommends the `start_time` of the span. The first three rows decide it: the `start_time` is the only choice that keeps the range a condition on the matching span, lets every backend bound its scan, and puts each span in one range. The `start_time` loses the fourth row to the overlap of the trace, and footnote ³ limits what that row is worth: the spans that an overlap test would add are mostly not in the storage yet. It loses the fifth row to the end time, which matters to alerting and not to the searches and the dependency graph that Jaeger serves.

### 4.2 Which bound of a time range is closed

Every query that carries a time range needs this decision, a search as much as an aggregate query.

The decision also fixes the buckets of a time series. An aggregate query produces a time series when it rounds the `start_time` of each span to a multiple of the step, for example to the minute or to the hour, and groups the spans by the rounded value. A query that rounds down puts the spans of `[T, T + step)` in one group, and a query that rounds up puts the spans of `(T - step, T]` in one group. Each group forms a bucket, and a bucket is a time range (section 3.1). For a range whose bounds are multiples of the step, the buckets therefore cover the range of the query exactly only when the query rounds toward the closed bound of the range. The last three rows of the table are about a time series for that reason, and the first two are about every query.

With `[from, to]` a span on the shared bound of two adjacent ranges would be in both ranges, and with `(from, to)` it would be in neither, so adjacent ranges would not count each span once. Two choices remain.

| Criterion | `[from, to)` (proposed) | `(from, to]` |
| --- | --- | --- |
| A span that starts on the first instant of a calendar period is in that period | 🟢 | ❌¹ |
| A range of whole days reads only the partitions of those days | 🟢 | 🟨² |
| The rounding function of the storage engine produces the buckets | 🟢 | 🟨³ |
| An API can show a time series that lines up with a series from a SQL or Elasticsearch data source | 🟢 | 🟨⁴ |
| An API can show a time series that lines up with a series from Prometheus or Tempo | 🟨⁴ | 🟢 |

- ¹ A span that starts at 00:00:00.000 of December 24 would be in the range of December 23. A `start_time` in nanoseconds from a real clock is rarely a round instant. A `start_time` from a coarse clock, from a scheduled job or from test data often is.
- ² ClickHouse places a span in the partition of the day of its `start_time`, and Elasticsearch with periodic indices places it in the index of that day. The range of one day would include the first instant of the next day, so a query for whole days would read one more partition or index than the days it covers. Tempo has the same cost at the edges of its blocks, where it moves the lower bound by one nanosecond and the upper bound by one second (`pkg/traceql/engine_metrics.go:90-96`).
- ³ `toStartOfInterval`, `date_histogram` and `date_trunc` round a timestamp down. A backend would move each timestamp by one unit before the function and move the result back by one step after it.
- ⁴ The API can show each data point at the bound that the other series uses. The two series then differ only for a span that starts exactly on the bound of a bucket, which the two systems count in adjacent data points.

This RFC recommends `[from, to)`. The first three rows decide it: the first two hold for every query, a search included, and the third holds for a time series at every step. `[from, to)` loses the last row by one instant for each bucket, and footnote ¹ says how rare a `start_time` on a round instant is. Section 4.4 compares the two instants that a data point of a time series can carry.

### 4.3 How a backend with a coarser unit rounds the bounds

A backend that stores the compared timestamp in a coarser unit rounds the stored value down. It has two ways to round an upper bound that is not a whole unit.

| Criterion | Lower bound down, upper bound up (proposed) | Both bounds down |
| --- | --- | --- |
| No item inside the range is left out | 🟢 | ❌¹ |
| Adjacent ranges count each item once, for bounds that are whole units | 🟢 | 🟢 |
| Adjacent ranges count each item once, for bounds that are not whole units | ❌² | 🟢 |

- ¹ With a unit of one millisecond and an upper bound of 12:00:00.0009, an item at 12:00:00.0007 is stored as 12:00:00.000. The bound would become 12:00:00.000, so the item would be left out of a range that contains it.
- ² With the same bound, an item at 12:00:00.0007 is selected by the range that ends at 12:00:00.0009 and by the range that starts there.

This RFC recommends rounding the upper bound up. The first row decides it: a search that leaves out a span inside its range gives a wrong answer that the user cannot detect, while a span that two adjacent ranges both return is visible and harmless in a list. The option loses the third row. A client that sums totals over the spans of adjacent ranges avoids that loss when its bounds are whole units of the backend. Jaeger UI sends every bound of an aggregate query in whole milliseconds, so it has no loss on a backend whose unit is one millisecond.

### 4.4 Which instant a data point of a time series carries

This decision concerns only a query that returns a time series, and it changes no bound and no row. A row of an aggregate query identifies its bucket, and the API that turns rows into a time series chooses the timestamp that it shows. With the `[from, to)` of section 4.2, a data point can carry the lower bound of its bucket, which is in the bucket, or the upper bound, which is not.

| Criterion | The lower bound | The upper bound |
| --- | --- | --- |
| The instant that a data point carries is inside its bucket | 🟢 | ❌¹ |
| A data point for a calendar period carries the date or the hour of that period | 🟢 | ❌² |
| The time series lines up with a series from a SQL or Elasticsearch data source in one chart | 🟢 | ❌³ |
| The time series lines up with a series from Prometheus or Tempo in one chart | ❌³ | 🟨⁴ |
| A data point carries the instant at which its window ends | 🟨⁵ | 🟢 |

- ¹ The data point at 10:01 covers `[10:00, 10:01)`. A span that starts at exactly 10:01:00.000 is counted in the data point at 10:02.
- ² The daily data point that carries December 24, 00:00 holds the spans of December 23.
- ³ The same event appears one step apart in the two series. The difference is a few pixels at a step of seconds, and one whole bar at a step of one hour or one day. Prometheus ([Prometheus querying basics](https://prometheus.io/docs/prometheus/latest/querying/basics/) [\[24\]](https://prometheus.io/docs/prometheus/latest/querying/basics/)) and Tempo since version 2.9 ([PR 5366](https://github.com/grafana/tempo/pull/5366) [\[20\]](https://github.com/grafana/tempo/pull/5366)) show a data point at the upper bound. The `date_histogram` of Elasticsearch ([date histogram aggregation](https://www.elastic.co/guide/en/elasticsearch/reference/current/search-aggregations-bucket-datehistogram-aggregation.html) [\[25\]](https://www.elastic.co/guide/en/elasticsearch/reference/current/search-aggregations-bucket-datehistogram-aggregation.html)) and the time-group macros of Grafana for SQL data sources show it at the lower bound.
- ⁴ The two series differ only for a span that starts exactly on the bound of a bucket.
- ⁵ The data point would carry the instant at which the window starts. A window that is longer than the step, such as a rate over five minutes at each minute, has the same property.

No choice wins for every consumer, so this RFC recommends one choice for each of the two places where a bucket leaves a storage backend.

- **A row of an aggregate query identifies its bucket by the lower bound.** The lower bound is the rounded `start_time` that the query grouped the spans by, and it is inside the bucket, and a caller that reads rows gets calendar periods under their own dates.
- **A data point of the service metrics carries the upper bound of the last bucket of its window.** The same API returns service metrics that Prometheus computed, and those data points carry the end of their window. A chart of the Monitor tab then does not move by one step when an operator changes the metrics backend. The cost is the first three rows of the table: a span that starts exactly on the bound of a bucket is counted in the next data point, a daily data point carries the date of the next day, and the time series is one step apart from a series of a SQL or Elasticsearch data source.

## 5. Binding decisions

1. A time range must contain its lower bound, in every search, in every aggregate query and in every storage backend. It must not contain its upper bound in a backend that stores the compared timestamp in nanoseconds; decision 5 covers the other backends.
2. A search must compare the time range with the `start_time` of a span. A backend that evaluates the conditions of a search on one span must evaluate the time range on that span.
3. A search for traces must return every span of a matched trace, and a backend must not apply the time range of the search to the load of those spans.
4. An aggregate query must assign each item that it counts to a time range by one timestamp of that item, and must not decide whether items are counted by testing whether their trace lies inside or overlaps the range. The timestamp of a hop of the dependency graph is the `start_time` of the entry span of the callee, and the timestamp of a span in a query that counts or sums over spans is its `start_time`. Two aggregates count spans outside the range: the window of a data point of the service metrics (decision 9), which counts the spans that start in the window, also before the lower bound of the range; and aggregates over all spans of a trace or another entity, which the time range must not limit (section 3.5).
5. A storage backend with a unit coarser than a nanosecond must not exclude an item that is inside the range. The only items outside the range that it selects are less than one unit outside a bound.
6. The time range must have one meaning. An API parameter must not change which timestamp it is compared with; a question about another timestamp is a condition of the filter. A span search whose filter can match only spans of the trace IDs that it names needs no time range (section 3.7).
7. The two timestamps of a request for a trace by its ID are optional, and a server SHOULD return every span of the trace without them. With them, a backend MAY skip the data outside the pair, by a margin that it chooses, so the server MAY return an incomplete trace when the pair is not the one that a search returned for that trace (section 3.8).
8. An aggregate query that returns a time series must round the `start_time` of a span down to a multiple of the step, and a row must identify its bucket by the lower bound.
9. A data point of the service metrics that a backend computes from spans must carry the upper bound of the last bucket of its window, and must count every span that starts in its window and before the upper bound of the request.

The rules of section 3 that are not in this list are binding as well. The list names the decisions that a later change is most likely to reverse. A limit that RFC 0026 requires takes precedence over decision 3 and over the last sentence of decision 4 (sections 3.4 and 3.5).

## 6. Inventory of changes

The lists name every place in `jaeger`, `jaeger-idl` and `jaeger-ui` that applies a time range to traces, spans, dependencies or service metrics, at commit `ec4563fef` of `jaeger`. The ClickHouse entries are at commit `cd1112814`, in which every query binds its bounds in nanoseconds. Paths are relative to the root of `jaeger` unless the entry names another repository. An entry whose change is "none" already follows section 3, or is left as it is for the reason that the entry gives, and is listed so that the inventory is complete. For a backend that stores the compared timestamp in a unit coarser than a nanosecond, a change of the upper bound to `<` or `lt` includes the rounding of section 3.6: the backend rounds the upper bound up to its unit.

Each entry has a number, such as 6.1.5, by which an issue or a pull request cites it. An entry with a change ends with its size and with whether a result changes.

- **Size** is the number of lines that the change touches, outside tests in sections 6.1 to 6.6 and in tests in section 6.7. S is fewer than 30 lines, M is 30 to 100 lines, and L is more than 100 lines. The sizes are estimates from the code and are not measured on a patch.
- **The result changes** when a request that Jaeger accepts before the change returns a different result after it. The result is the same when the change alters only a comment, a document, a test or the code behind an unchanged result. Section 7 says which requests return a different result.

### 6.1 Search

- **6.1.1 Elasticsearch and OpenSearch, trace search**: `buildStartTimeQuery` in `internal/storage/v2/elasticsearch/tracestore/core/reader.go:544-551`.
  - Before: `gte` / `lte` on `startTimeMillis`. The bounds and the stored value are rounded down to milliseconds.
  - Change: the upper bound becomes `lt` on the bound rounded up to milliseconds (sections 3.2 and 3.6).
  - Size S. The result changes.
- **6.1.2 Elasticsearch and OpenSearch, span search**: `core/spansearch.go:187-192`.
  - Before: `gte` / `lte` on `startTime` in microseconds, with the millisecond condition beside it.
  - Change: the upper bound becomes `lt` on the bound rounded up to microseconds.
  - Size S. The result changes.
- **6.1.3 Elasticsearch and OpenSearch, load of matched traces and of trace summaries**: `core/multiread.go:150`, `core/summary.go:146`.
  - Before: the range of the search, widened by `max_trace_duration` on both sides, `gte` / `lte`, built by the same `buildStartTimeQuery` function as the search.
  - Change: none (section 3.4). The load keeps `lte`, so the function gains a separate form for the search.
- **6.1.4 Elasticsearch and OpenSearch, selection of indices**: `timeRangeIndices` in `internal/storage/elasticsearch/indices/time_range.go:76-89`.
  - Before: every index from the one of the lower bound to the one of the upper bound.
  - Change: none. An index that the half-open range no longer needs is read and returns nothing.
- **6.1.5 ClickHouse, trace search**: `internal/storage/v2/clickhouse/tracestore/query_builder.go:207` and `:225`, which call `appendTimeRange`.
  - Before: `>=` / `<=` on `start_time`, in nanoseconds.
  - Change: the upper bound becomes `<`, through the change of entry 6.1.6.
  - Size S. The result changes.
- **6.1.6 ClickHouse, span search**: `appendTimeRange` in `query_builder.go:129-139`, called from `spansearch.go:192`.
  - Before: `>=` / `<=` in nanoseconds. The trace search and the request for one trace call the same function (section 6.2).
  - Change: the upper bound becomes `<`. The request for one trace keeps `<=`, so `appendTimeRange` gains a second form with `<`, which the trace search and the span search call.
  - Size S. The result changes.
- **6.1.7 ClickHouse, load of matched traces**: `query_builder.go:166-171`.
  - Before: `>=` / `<=` on the earliest and the latest span start of the trace, from the `trace_id_timestamps` table.
  - Change: none (section 3.8).
- **6.1.8 Cassandra, index queries**: `internal/storage/v1/cassandra/spanstore/reader.go:52-76`.
  - Before: `start_time > ? AND start_time < ?` in four queries.
  - Change: the lower bound becomes `>=` in all four.
  - Size S. The result changes.
- **6.1.9 Cassandra, conversion of the bounds**: `reader.go:367-368`, `:410-411`, `:450-451`, `:463-464`.
  - Before: converts both bounds to microseconds with `model.TimeAsEpochMicroseconds`, which rounds down.
  - Change: rounds the upper bound up to microseconds (section 3.6).
  - Size S. The result changes.
- **6.1.10 Cassandra, duration index without the `jaeger.cassandra.duration.timeWindow` feature gate**: `reader.go:77-83`.
  - Before: no condition on the `start_time`. The hour buckets of the range are the only bound, so the query does not follow the third rule of section 3.3.
  - Change: none in this RFC. The feature gate of ADR 001 replaces this query (section 9).
- **6.1.11 Badger, scan without a service**: `internal/storage/v1/badger/spanstore/reader.go:194`.
  - Before: `>=` / `<=` in microseconds.
  - Change: the upper bound becomes `<`.
  - Size S. The result changes.
- **6.1.12 Badger, index scan**: `scanIndexKeys` in `reader.go:525-577`.
  - Before: seeks from the upper bound and stops at the lower bound, both inclusive.
  - Change: the upper bound becomes exclusive.
  - Size S. The result changes.
- **6.1.13 Badger, duration index**: `scanRangeIndex` in `reader.go:580-610`.
  - Before: checks the upper bound for each key with `<=`. The lower bound is only the position at which the scan starts.
  - Change: the upper bound becomes `<`, and the lower bound is checked for each key.
  - Size S. The result changes.
- **6.1.14 Badger, conversion of the bounds of a search**: `reader.go:474-477`.
  - Before: converts both bounds to microseconds with `model.TimeAsEpochMicroseconds`, which rounds down.
  - Change: rounds the upper bound up to microseconds (section 3.6).
  - Size S. The result changes.
- **6.1.15 Memory, trace search and span search**: `spanStartsWithin` in `internal/storage/v2/memory/tenant.go:299-308`.
  - Before: `>=` / `<=` in nanoseconds.
  - Change: the upper bound becomes `<`.
  - Size S. The result changes.
- **6.1.16 Remote storage over gRPC and the adapter to the v1 storage API**: `tracereader.go` and `handler.go` in `internal/storage/v2/grpc`, and `internal/storage/v2/v1adapter`.
  - Before: pass both bounds unchanged.
  - Change: none.
- **6.1.17 Filter conditions on `span.startTime` and `span.endTime`**.
  - Before: apply the operator that the filter states.
  - Change: none (section 3.7).

### 6.2 Request for one trace

- **6.2.1 Elasticsearch and OpenSearch**: `core/reader.go:230-250`, `core/multiread.go:139-171`.
  - Before: `Start` and `End`, widened by `max_trace_duration`, `gte` / `lte`.
  - Change: none (section 3.8).
- **6.2.2 ClickHouse**: `buildGetTracesQuery` in `query_builder.go:146-153`.
  - Before: `>=` / `<=` in nanoseconds, each instant applied only when it is set, built by the same `appendTimeRange` function as the span search.
  - Change: none (section 3.8).
- **6.2.3 Cassandra, Badger, Memory**.
  - Before: ignore `Start` and `End`.
  - Change: none.

### 6.3 Dependency graph

- **6.3.1 Elasticsearch and OpenSearch**: `internal/storage/v2/elasticsearch/depstore/storage.go:74-97`.
  - Before: `gte` / `lte` on the `timestamp` of a stored record.
  - Change: the upper bound becomes `lt`.
  - Size S. The result changes.
- **6.3.2 Cassandra**: `internal/storage/v1/cassandra/dependencystore/storage.go:39-40`.
  - Before: `>=` / `<` on the timestamp of a stored record, which the `ts` column holds in milliseconds. The driver converts each bound to milliseconds by rounding down.
  - Change: rounds the upper bound up to milliseconds (section 3.6).
  - Size S. The result changes.
- **6.3.3 ClickHouse**: `internal/storage/v2/clickhouse/sql/queries.go:493-500`.
  - Before: `>=` / `<` on the `timestamp` of a stored dependency record.
  - Change: none.
- **6.3.4 Badger**: `internal/storage/v1/badger/dependencystore/storage.go:30-60`.
  - Before: runs a trace search over the range, by a call of `FindTraces` at `storage.go:44`, and counts every call of each trace that it finds.
  - Change: counts a call in the range that section 3.5 assigns it to. The trace search that selects the traces takes the bounds of the Badger entries of section 6.1.
  - Size: part of the change to the reference implementation below. The result changes.
- **6.3.5 Memory**: `traceIsBetweenStartAndEnd` in `internal/storage/v2/memory/tenant.go:61-74`.
  - Before: selects a trace when one of its spans starts strictly inside the range, and counts every call of the trace.
  - Change: counts a call in the range that section 3.5 assigns it to, with the bounds of section 3.2.
  - Size: part of the change to the reference implementation below. The result changes.
- **6.3.6 Reference implementation of RFC 0023**: `AddTrace` of `DependencyGraph` in `internal/servicehops/dependencies.go:50`, and the older code path that Badger and Memory use while the feature gate of RFC 0023 is off.
  - Before: takes a whole trace and counts every hop of it.
  - Change: takes the time range as well, and counts the hops that section 3.5 assigns to it. A hop holds no `start_time` (`ServiceNode` in `internal/servicehops/service_nodes.go:33-68`), so the change adds one before it can compare a hop with the range. The shared corpus of `internal/storage/integration` gains a trace that crosses a bound of a dependency request.
  - Size L, with the Badger and Memory entries above, because those two backends count the hops through the reference implementation while the feature gate of RFC 0023 is on, and through the older code path otherwise. The change covers both. The result changes.
- **6.3.7 Query service**: `cmd/jaeger/internal/extension/jaegerquery/querysvc/service.go:600-605`.
  - Before: builds the range `end - lookback` to `end`.
  - Change: none.

### 6.4 Service metrics

- **6.4.1 Elasticsearch and OpenSearch, range of the query**: `internal/storage/metricstore/elasticsearch/query_builder.go:68-71`.
  - Before: `gte` / `lte` on `startTimeMillis`.
  - Change: the upper bound becomes `lt`.
  - Size S. The result changes.
- **6.4.2 Elasticsearch and OpenSearch, bounds of the histogram**: `buildTimeSeriesAggQuery` in `query_builder.go:92-108`.
  - Before: extends the bounds of the `date_histogram` to the upper bound of the range, which adds a bucket that starts at the upper bound when the upper bound is a multiple of the step.
  - Change: ends the extended bounds before the upper bound.
  - Size S. The result changes.
- **6.4.3 Elasticsearch and OpenSearch, timestamp of a data point**: `bucketsToPoints` in `internal/storage/metricstore/elasticsearch/reader.go:181-200`.
  - Before: returns a data point with the key of its bucket, which is the lower bound.
  - Change: adds one step to the timestamp.
  - Size S. The result changes.
- **6.4.4 Elasticsearch and OpenSearch, first data point of the response**: `trimMetricPointsBefore` in `internal/storage/metricstore/elasticsearch/processor.go:215-230`.
  - Before: keeps a data point whose timestamp is at or after the lower bound of the request.
  - Change: keeps a data point whose timestamp is after the lower bound, because a data point at the lower bound belongs to the bucket that ends there.
  - Size S. The result changes. When the lower bound is not a multiple of the step, a request for call rates or error rates returns one more data point, for the bucket that contains the lower bound. When the lower bound is a multiple of the step, the request returns the buckets that it returned before. A request for latencies is not trimmed and already returns that bucket.
- **6.4.5 ClickHouse, range of the queries**: six queries in `internal/storage/v2/clickhouse/sql/queries.go:508-612`.
  - Before: `>=` / `<` on `start_time`.
  - Change: none.
- **6.4.6 ClickHouse, timestamp of a data point**: the same six queries, and the rows that `internal/storage/v2/clickhouse/metricstore/reader.go` reads from them.
  - Before: return a data point with `toStartOfInterval(start_time, …)`, which is the lower bound of its bucket. The reader does not use the `RatePer` parameter of the request, so the window of every data point is one bucket.
  - Change: adds one step to the timestamp. The window stays one bucket (section 9).
  - Size S. The result changes.
- **6.4.7 Prometheus**: `internal/storage/metricstore/prometheus/metricstore/reader.go:307-311`.
  - Before: passes the start, the end and the step to Prometheus.
  - Change: none (section 3.5).

### 6.5 API handlers and clients

- **6.5.1 Query service, validation of a search**: `querysvc/conversion.go:33-38`, `:95-100`.
  - Before: refuses a range whose lower bound is not before its upper bound.
  - Change: none. A half-open range with equal bounds is empty.
- **6.5.2 api_v2 and api_v3 handlers, and the HTTP gateway of api_v3**: `grpc_handler.go`, `apiv3/grpc_handler.go` and `apiv3/query_parser.go` in `cmd/jaeger/internal/extension/jaegerquery/internal`.
  - Before: pass both bounds unchanged, in nanoseconds.
  - Change: none.
- **6.5.3 SQL compiler**: `internal/sqlquery/compile.go:338-386`.
  - Before: treats the bounds of the request as inclusive: `>` adds one nanosecond to the lower bound, and `<` subtracts one nanosecond from the upper bound.
  - Change: treats the upper bound as exclusive: `<` passes its instant unchanged, and `<=` and `BETWEEN` add one nanosecond to it (section 3.9). The same change updates `internal/sqlquery/README.md:71-77`, which documents what the compiler does, and removes from section 4.2 of RFC 0019 the two sentences that say the compiler follows the mapping from M4.
  - Size S. Together with the change of the backend in section 6.1, the result of a statement is the same as before this RFC, which is why the two ship in one release (section 8). On a backend that still includes the upper bound, such as a remote storage backend behind gRPC, the result changes: `start_time < b` selects a span that starts exactly at `b`.
- **6.5.4 Legacy HTTP handler, `/api/dependencies` and `/api/metrics/*`**: `http_handler.go` and `query_parser.go` in `cmd/jaeger/internal/extension/jaegerquery/internal`.
  - Before: parses an end time and a lookback in milliseconds and passes them on.
  - Change: none.
- **6.5.5 MCP tools `find_traces` and `find_spans`**: `mcptools/internal/handlers`.
  - Before: pass a SQL statement to the SQL compiler.
  - Change: none. The change is in the compiler.
- **6.5.6 MCP tool `get_service_dependencies`**: `mcptools/internal/handlers/get_dependencies.go`.
  - Before: builds the `start_time` and the `end_time` of the dependency request and passes them on.
  - Change: none.
- **6.5.7 Python SDK**: `sdk/python/src/jaeger_query/query.py:122-158`.
  - Before: documents "start inclusive, end exclusive".
  - Change: none.
- **6.5.8 Jaeger UI, search**: `SearchForm.tsx:83-84`, `:244-247` in `packages/jaeger-ui/src/components/SearchTracePage` of jaeger-ui.
  - Before: sends the current time as the upper bound of a relative range, and the chosen minute as the upper bound of a custom range.
  - Change: none (section 3.9).
- **6.5.9 Jaeger UI, dependency graph**: `packages/jaeger-ui/src/hooks/useDependenciesQuery.ts:69`.
  - Before: sends the current time and a lookback of seven days.
  - Change: none (section 3.9).
- **6.5.10 Jaeger UI, requests of the Monitor tab**: `packages/jaeger-ui/src/components/Monitor/ServicesView/index.tsx:207-210`.
  - Before: sends the current time, a lookback and a step of 60 seconds.
  - Change: none (section 3.9).
- **6.5.11 Jaeger UI, horizontal axis of the three charts of the Monitor tab**: `index.tsx:386` and `serviceGraph.tsx:284-292` in the same directory.
  - Before: the axis runs from the lower bound of the request to its upper bound.
  - Change: the axis runs to the upper bound of the request, or to the timestamp of the last data point when that timestamp is later. The timestamp is up to one step after the upper bound (section 3.5).
  - Size S. The result is the same.
- **6.5.12 A span search by trace ID without a time range**: `querysvc/conversion.go:95-100`, `internal/storage/v2/elasticsearch/tracestore/core/spansearch.go` and `internal/storage/v2/memory/tenant.go` and `internal/sqlquery/compile.go`, with the descriptions of the MCP tool `find_spans` and its `jaeger-sql` skill.
  - Before: each of the four refuses a span search without both bounds, and the descriptions tell the caller that both are required.
  - Change: none of them refuses a span search that has neither bound and whose filter can match only spans of the trace IDs that it names (section 3.7). A search with one bound is still refused. A backend that prunes by time searches the trace as widely as it does for a `GetTraces` request that names no time. The descriptions state the exemption.
  - Size M. A request that is refused today succeeds. No milestone of section 8 delivers the entry.

### 6.6 Definitions and documents

- **6.6.1 api_v3 definition and OpenAPI file, in jaeger-idl**: `proto/api_v3/query_service.proto:122-136`.
  - Before: documents the lower bound as inclusive and the upper bound as exclusive.
  - Change: none.
- **6.6.2 api_v2 definition, in jaeger-idl**: `proto/api_v2/query.proto:102-109`.
  - Before: no comment on the two bounds.
  - Change: gains the comment of the api_v3 definition.
  - Size S. The result is the same.
- **6.6.3 Definitions of the dependency request and of the remote storage API, in jaeger-idl**: `GetDependenciesRequest` in `proto/api_v2/query.proto`, in `proto/api_v3/query_service.proto:276-281` and in `proto/storage/v2/dependency_storage.proto`, and `TraceQueryParameters` in `proto/storage/v2/trace_storage.proto`.
  - Before: name the two instants without saying whether a bound is in the range.
  - Change: state the half-open range.
  - Size S. The result is the same.
- **6.6.4 `GetTraceParams` and `FoundTraceID`**: in jaeger-idl and in `internal/storage/v2/api/tracestore/reader.go`, with the requests that carry the same pair in jaeger-idl: `GetTraceRequest` in api_v2 and api_v3, and `ArchiveTraceRequest` in api_v2.
  - Before: "Start of the time interval to search for trace ID".
  - Change: state the contract of section 3.8. The comment on `FoundTraceID` says that the pair is for the `GetTraces` of the same backend. M1 did not deliver this text: the comments that it added state the two instants as inclusive bounds. [jaeger-idl PR #239](https://github.com/jaegertracing/jaeger-idl/pull/239) replaces them in jaeger-idl, and a later pull request replaces them in `reader.go`.
  - Size S. The result is the same.
- **6.6.5 Query parameters of the storage API**: `TraceQueryParams` and `SpanQueryParams` in `internal/storage/v2/api/tracestore/reader.go:170-181`, `:141-146`, and `QueryParameters` in `internal/storage/v2/api/depstore/reader.go:13-17`.
  - Before: no comment on the bounds.
  - Change: state the rules of sections 3.2, 3.3 and 3.5.
  - Size S. The result is the same.
- **6.6.6 RFC 0019, section 4.2, "Time window"**.
  - Before: states that both bounds of the request are inclusive.
  - Change: states the half-open range and the mapping of section 3.9, and says that the compiler follows the mapping from M4.
  - Size S. The result is the same.
- **6.6.7 ADR 001**: `docs/adr/001-cassandra-find-traces-duration.md:86`, `:162`.
  - Before: quotes `start_time > ? AND start_time < ?` from the Cassandra query.
  - Change: quotes the query with `>=`.
  - Size S. The result is the same.
- **6.6.8 Names of the start and end timestamps of a `GetTraces` request, in the Go storage API**: the fields `Start` and `End` of `GetTraceParams` and of `FoundTraceID` in `internal/storage/v2/api/tracestore/reader.go`.
  - Before: named `Start` and `End`.
  - Change: named `MinStartTime` and `MaxStartTime`, in the two types and at every use. The same pull request replaces the two names in sections 3.8, 5, 6.2 and 6.7 of this RFC. The fields of jaeger-idl keep their names (section 3.8).
  - Size M. The result is the same.

### 6.7 Tests

- **6.7.1 Shared corpus of `internal/storage/integration`**.
  - Before: no search has a span exactly on a bound. `testGetDependencies` puts a record exactly on the lower bound and none on the upper bound.
  - Change: gains a span exactly on each bound of a search and a record exactly on the upper bound of a dependency request. The change of entry 6.3.6 adds a trace that crosses a bound of a dependency request, because only Badger and Memory compute the dependency graph from traces, and both count every call of such a trace until that change.
  - Size L. The result is the same.
- **6.7.2 `Capabilities`**: `internal/storage/integration/capabilities/capabilities.go:78-98`.
  - Before: has no field for the bounds of a time range.
  - Change: gains a field for each rule of the new fixtures that some backend does not yet follow. The change that makes the last such backend follow a rule removes its field (section 8).
  - Size S. The result is the same.
- **6.7.3 `testGetTraceWithBounds`**: `internal/storage/integration/integration.go:295-311`.
  - Before: sets `Start` to the first span start and `End` to the last span start, and expects every span.
  - Change: none. The test records what the five backends do and not a rule of this RFC.
- **6.7.4 Memory**: `internal/storage/v2/memory/pagination_test.go:65-75`.
  - Before: expects a span search with equal bounds to return the span at that instant.
  - Change: expects no span.
  - Size S. The result is the same.
- **6.7.5 Badger**: `internal/storage/v1/badger/spanstore/read_write_test.go:258-266`.
  - Before: expects a trace exactly on the upper bound.
  - Change: expects the trace to be left out.
  - Size S. The result is the same.
- **6.7.6 SQL compiler**: `internal/sqlquery/compile_test.go:651-703`.
  - Before: expects the one-nanosecond moves of the inclusive range.
  - Change: expects the moves of section 3.9.
  - Size S. The result is the same.
- **6.7.7 Unit tests and snapshots that hold the text of a query**: `core/reader_test.go:2040-2062` and `find_trace_ids.json`, `find_spans.json` and `find_spans_continuation.json` in `core/testdata` for Elasticsearch, `spanstore/reader_test.go:502-534` for Cassandra, `tracestore/query_builder_test.go` and its snapshots for ClickHouse, `depstore/testdata/get_dependencies.json`, and `metricstore/elasticsearch/testdata`.
  - Before: hold the operators that the "Before" lines of the entries above state.
  - Change: hold the new operators.
  - Size M. The result is the same.
- **6.7.8 Service metrics**.
  - Before: the shared corpus has no test of the service metrics. The unit tests of each reader hold the text of its queries.
  - Change: the unit tests of each reader gain a span exactly on each bound of a bucket and assert the timestamp of each data point. This RFC adds no shared test of the service metrics (section 9).
  - Size M. The result is the same.

## 7. Compatibility and operational risk

The rules change the result of a query in the following cases.

- **A span exactly on the upper bound** is no longer selected by a search on ClickHouse, Badger and Memory. A client that repeats a query with adjacent ranges stops receiving that span twice.
- **On Elasticsearch and OpenSearch**, a trace search whose upper bound is a whole millisecond no longer selects the spans that start in the millisecond that begins at the bound. The same holds for a dependency record and for a span that the service metrics count. A span search whose upper bound is a whole microsecond no longer selects the spans that start in that microsecond.
- **A span exactly on the lower bound** is now selected by a search on Cassandra. On Memory, a hop whose callee entry span starts exactly on the lower bound is now counted in the dependency graph, which removes the symptom that issue #9002 reports.
- **The service metrics on Elasticsearch and OpenSearch** no longer return the data point of the bucket that starts at the upper bound of the request, so a time series whose upper bound is a multiple of the step has one data point fewer.
- **A search by duration on Badger** no longer matches through a span that starts before the lower bound.
- **A search on Cassandra or Badger whose upper bound is not a whole microsecond** now selects the spans that start in the microsecond that contains the bound, because the backend rounds the upper bound up (section 3.6). In the same way, a dependency request on Cassandra whose upper bound is not a whole millisecond now selects the records of the millisecond that contains the bound.
- **A request for call rates or error rates on Elasticsearch and OpenSearch** whose lower bound is not a multiple of the step returns one more data point, for the bucket that contains the lower bound.
- **A SQL statement on a remote storage backend that still includes the upper bound** selects a span that starts exactly at `b` for the condition `start_time < b`, until that backend excludes the upper bound.
- **A data point of the service metrics on Elasticsearch, OpenSearch and ClickHouse** carries a timestamp that is one step later than before, and its value does not change. A chart of the Monitor tab moves to the right by one step.
- **A dependency request on Badger and Memory** no longer counts the calls whose callee entry span starts outside the range. The counts of a request over a range that traces cross become smaller, and the counts of adjacent ranges add up.

No change writes data or changes a stored format, so a rollback to the previous version restores the previous results and loses nothing. No change adds a configuration option, because the purpose of the RFC is one behavior on every backend. A change to a search adds no storage that a query scans, so it adds no load.

## 8. Implementation plan

Each milestone is one or more pull requests that can merge on their own.

- ✅ **M1 — The contract in the code and in the documents.** Milestone 1 makes the changes of section 6.6: the comments in the `tracestore` and `depstore` packages and in jaeger-idl, and the text of RFC 0019. It leaves out two entries: the change to ADR 001 (entry 6.6.7), which the Cassandra pull request of M3 makes, and the rename of entry 6.6.8, which M6 makes. [PR #10638](https://github.com/jaegertracing/jaeger/pull/10638) delivers the part in this repository, and [jaeger-idl PR #241](https://github.com/jaegertracing/jaeger-idl/pull/241) delivers the part in jaeger-idl.
- ✅ **M2 — Tests that pin the bounds.** ([PR #10641](https://github.com/jaegertracing/jaeger/pull/10641)) Milestone 2 adds the fixtures of section 6.7 to the shared corpus of `internal/storage/integration`. The new assertions run for every backend in at least one of the two modes of the suite, direct and e2e. A backend that does not yet follow a rule declares the outcome that it gives in `internal/storage/integration/capabilities`, and the test asserts that outcome until the milestone of the backend removes the declaration. The fixtures sit next to the search over a range inside one second, which [PR #10586](https://github.com/jaegertracing/jaeger/pull/10586) added to the same corpus after it made ClickHouse bind each bound in nanoseconds.
- **M3 — Search in each backend.** Milestone 3 makes the changes of section 6.1, one pull request for each backend, each of which removes the declaration of M2 for that backend and updates the unit tests of section 6.7 that hold its operators.
- **M4 — The SQL compiler.** Milestone 4 makes the change to `internal/sqlquery` of section 6.5, with its unit tests and its README. It merges after M3, because the compiler and the backends have to agree on the upper bound. Between the two milestones a condition `start_time <= b` does not select a span that starts exactly at `b`, so milestones 3 and 4 ship in one release.
- **M5 — The dependency graph and the service metrics.** Milestone 5 makes the changes of sections 6.3 and 6.4, with their unit tests, and removes the remaining declarations of M2. The change to Badger and Memory builds on the reference implementation of [RFC 0023](./0023-service-hops.md), which defines the call that those two backends count. The change of entry 6.3.6 adds a trace that crosses a bound of a dependency request to the shared corpus of `internal/storage/integration`. The change to the horizontal axis of the Monitor tab in jaeger-ui (section 6.5) ships in the release that holds the changes of section 6.4, because those changes move the last data point past the upper bound of the request.
- **M6 — The names of the start and end timestamps of a `GetTraces` request in the Go storage API.** Milestone 6 makes the rename of entry 6.6.8 in one pull request, which changes no behavior and depends on no other milestone.

## 9. Limitations

- The rules do not make a past range stable. A span that starts in a range and ends later arrives after the range is in the past, so two identical queries at different times can return different results (section 4.1, footnote ⁴).
- The time range does not bound what a backend reads for aggregates over all spans of an entity (section 3.5).
- A search does not find a trace of which every stored span started before the range, even when a span of that trace is still running. Section 3.7 gives the explicit condition for the spans that are stored.
- A backend with a coarser unit selects spans that are less than one unit outside a bound that is not a whole unit (section 3.6). A client that needs adjacent ranges to count each span once on such a backend uses bounds that are whole units of that backend.
- On Cassandra and Badger, two conditions of one search can be satisfied by two spans of a trace, each of which starts in the range (section 3.3). The RFC does not make those backends evaluate a search on one span.
- On Cassandra with the `jaeger.cassandra.duration.timeWindow` feature gate off, a search by duration bounds the `start_time` only by the hour buckets of the range, and so returns spans outside the range. The feature gate of ADR 001 removes that query, and this RFC leaves it as it is.
- A request for the service metrics whose upper bound is not a multiple of the step returns a last data point that covers less than one step and carries a timestamp after the upper bound of the request (section 3.5).
- On ClickHouse, the reader of the service metrics does not use the `RatePer` parameter of a request, so a data point is a rate over one bucket whatever window the request asks for. This RFC states which timestamp that data point carries and does not add the longer window, which [issue #9970](https://github.com/jaegertracing/jaeger/issues/9970) [\[26\]](https://github.com/jaegertracing/jaeger/issues/9970) tracks.
- The shared corpus of `internal/storage/integration` has no test of the service metrics, and this RFC adds none. The unit tests of each reader are therefore the only tests of the changes of section 6.4, and no test compares the data points of two backends.
- The RFC does not define whether a bucket with no spans has a row or a data point. Elasticsearch returns a data point for such a bucket, and a query that groups rows returns none.
- The RFC does not define how the job that writes dependency records for Elasticsearch, OpenSearch, Cassandra and ClickHouse assigns a call to a record. That job is outside this repository.

### Not tested

- The statements of section 2 about open-source systems rest on their source code at the listed commits, and the statements about closed products rest on their documentation. No surveyed system was run. The survey could not determine the bounds of Datadog, Honeycomb and LangSmith.
- The difference of one step between a series whose data points carry the lower bound of a bucket and a series whose data points carry the upper bound (section 4.4) follows from the definitions. No dashboard was rendered to measure how visible it is. The survey did not determine which instant a data point carries in Honeycomb and Datadog.
- Two statements of section 6.1 about Badger rest on the comparisons of key bytes in the code and on no test: that the index scan treats the upper bound as inclusive, and that the duration index checks the lower bound only as the position at which the scan starts.

## Appendix A: Code that backs the survey

Each entry names the code that applies the time range, in the repository of that system and at the commit of section 2.

- **Tempo, trace search**: `tempodb/encoding/vparquet4/block_traceql.go:2579-2588` builds the two conditions, `pkg/parquetquery/predicates.go:326` makes them inclusive, and `tempodb/encoding/vparquet4/schema.go:448-452` fills the two columns of the trace. `pkg/traceql/engine.go:108-109` converts seconds to nanoseconds.
- **Tempo, TraceQL metrics**: `pkg/traceql/engine_metrics.go:1460-1464` drops the spans outside the range, and `:1949-1979` assigns a span to a bucket.
- **Grafana**: `pkg/tsdb/tempo/search_stream.go:60-61` drops the fraction of a second, and `public/app/plugins/datasource/tempo/datasource.ts:842-856` widens a request for a trace by its ID.
- **Zipkin**: `zipkin2-api.yaml:129-143` in zipkin-api; `zipkin/src/main/java/zipkin2/storage/QueryRequest.java:283-300`; `zipkin-storage/elasticsearch/src/main/java/zipkin2/elasticsearch/ElasticsearchSpanStore.java:57-96`.
- **OpenSearch Trace Analytics**: `public/components/trace_analytics/components/common/helper_functions.tsx:454-461` builds the range filter, and `public/components/trace_analytics/requests/queries/traces_queries.ts:60-196` aggregates the matching spans by trace ID.
- **Langfuse**: `web/src/components/table/use-cases/traces.tsx:254,262` for the user interface, `packages/shared/src/server/queries/public-api-filter-builder.ts:101-110` for the public API, and `packages/shared/src/server/services/traces-ui-table-service.ts:276-327` for the wider range of the load.
- **MLflow**: `mlflow/server/js/src/shared/web-shared/genai-traces-table/hooks/useMlflowTraces.tsx:973,976` for the user interface, `mlflow/store/tracking/sqlalchemy_store.py:6298-6304` for the earliest span start, and `mlflow/store/tracking/utils/sql_trace_metrics_utils.py:796,801` for the trace metrics queries.
- **OpenLIT**: `src/client/src/helpers/server/platform.ts:215`.
- **Opik**: `apps/opik-backend/src/main/java/com/comet/opik/domain/TraceDAO.java:916-919` and `apps/opik-backend/src/main/java/com/comet/opik/api/InstantToUUIDMapper.java:10-18,60-67` for the filter, and `sdks/python/src/opik/id_helpers.py:9-14` for the id.
- **Phoenix**: `src/phoenix/server/api/types/Project.py:637-641` for spans and `:209-222` for sessions, `src/phoenix/server/api/input_types/TimeRange.py:15` for the documented bound, and `src/phoenix/db/insertion/span.py:42-45` for the `start_time` of a trace.
- **Braintrust Python SDK**: `py/src/braintrust/logger.py:4610-4616` sets `created`.

## References

1. [jaeger-idl: api_v3 query_service.proto](https://github.com/jaegertracing/jaeger-idl/blob/main/proto/api_v3/query_service.proto)
2. [Issue #9002: Inconsistent time-bound semantics in in-memory storage GetDependencies query](https://github.com/jaegertracing/jaeger/issues/9002)
3. [grafana/tempo](https://github.com/grafana/tempo)
4. [grafana/grafana](https://github.com/grafana/grafana)
5. [openzipkin/zipkin](https://github.com/openzipkin/zipkin)
6. [openzipkin/zipkin-api](https://github.com/openzipkin/zipkin-api)
7. [opensearch-project/dashboards-observability](https://github.com/opensearch-project/dashboards-observability)
8. [langfuse/langfuse](https://github.com/langfuse/langfuse)
9. [mlflow/mlflow](https://github.com/mlflow/mlflow)
10. [openlit/openlit](https://github.com/openlit/openlit)
11. [comet-ml/opik](https://github.com/comet-ml/opik)
12. [Arize-ai/phoenix](https://github.com/Arize-ai/phoenix)
13. [braintrustdata/braintrust-sdk-python](https://github.com/braintrustdata/braintrust-sdk-python)
14. [Braintrust knowledge base: traces vs. spans, the created filter and date discrepancies](https://docs.braintrust.dev/kb/traces-vs-spans-created-filter-and-date-discrepancies.md)
15. [Datadog API reference: Search spans](https://docs.datadoghq.com/api/latest/spans/search-spans.md)
16. [Braintrust documentation: SQL charts](https://docs.braintrust.dev/observe/dashboards/sql-charts.md)
17. [Honeycomb documentation: Query Specification](https://docs.honeycomb.io/api/query-specification/)
18. [AWS X-Ray API reference: GetTraceSummaries](https://docs.aws.amazon.com/xray/latest/api/API_GetTraceSummaries.html)
19. [Cloud Trace API v1: projects.traces.list](https://docs.cloud.google.com/trace/docs/reference/v1/rest/v1/projects.traces/list)
20. [grafana/tempo PR 5366: Calculate Metrics based on data in the past](https://github.com/grafana/tempo/pull/5366)
21. [LangSmith Python reference: runs query v2](https://reference.langchain.com/python/langsmith/_openapi_client/resources/runs/AsyncRunsResource/query_v2)
22. [Honeycomb documentation: Common issues with data in Honeycomb](https://docs.honeycomb.io/troubleshoot/common-issues/data-in-honeycomb)
23. [OpenTelemetry specification: Trace SDK, Span Processor](https://opentelemetry.io/docs/specs/otel/trace/sdk/#span-processor)
24. [Prometheus documentation: Querying basics](https://prometheus.io/docs/prometheus/latest/querying/basics/)
25. [Elasticsearch reference: Date histogram aggregation](https://www.elastic.co/guide/en/elasticsearch/reference/current/search-aggregations-bucket-datehistogram-aggregation.html)
26. [jaegertracing/jaeger issue 9970: ClickHouse metrics backend ignores ratePer for call rates](https://github.com/jaegertracing/jaeger/issues/9970)
