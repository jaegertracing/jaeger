# RFC 0028: Search over Spans, Traces, Sessions, and Other Entities

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-22
- **Last Updated:** 2026-12-28
- **Related:** [RFC 0005 (Structured Query Filters)](./0005-structured-query-filters.md), [RFC 0011 (Trace Summary API)](./0011-trace-summary-api.md), [RFC 0014 (Search Result Pagination)](./0014-search-result-pagination.md), [RFC 0016 (Span Search)](./0016-span-search.md), [RFC 0019 (SQL Query Surface)](./0019-sql-query-surface.md), [RFC 0024 (Multi-Tenancy)](./0024-multi-tenancy.md), RFC 0025 (Limits on Query Responses, [#10644](https://github.com/jaegertracing/jaeger/pull/10644)), [RFC 0026 (Behavioral Rules for Jaeger Services)](./0026-service-behavior-rules.md), [RFC 0027 (The Meaning of a Time Range in a Query)](./0027-time-range-semantics.md)

---

## Abstract

Jaeger searches for spans and for traces, and it has to search for further kinds of entity: a GenAI session, a turn of a session, and the result of a `SELECT` statement with aggregates. This RFC states the objectives and the principles of the search API, compares the shapes that the API can take, and proposes one.

The proposed API will search with `FindSpans`, which returns spans, and with `Query`, the row-returning RPC that RFC 0016 leaves for later. The request of `Query` will have the clauses of a `SELECT` statement over spans. A caller will group the spans by a key and will list the aggregates that it wants for each value of the key. With the trace ID as the key, a row will describe a trace. With the attribute that names a conversation as the key and, for example, a sum of tokens, a row will describe a session. `FindTraceSummaries`, `FindTraceIDs`, and `FindTraces` will be deprecated. Until they are removed, they will be served on top of the two methods (section 5.6).

---

## 1. Motivation

"The storage API" in this RFC is the Go interface `tracestore.Reader` together with the remote storage API (`jaeger.storage.v2`), which serves that interface over gRPC. A "backend" is a database that stores spans, such as ClickHouse. A "reader" is the implementation of `tracestore.Reader` for one backend.

A search in API v3 returns one of three things: whole traces (`FindTraces`), one summary per trace (`FindTraceSummaries`), or spans (`FindSpans`). The storage API has these three methods and a fourth, `FindTraceIDs`, which returns the IDs of the matching traces. The trace searches share most request checks, and each method of API v3 has its own HTTP route.

Three requirements do not fit this set:

- **`FindTraces` will be removed.** Its response has no field for a page token, and one response holds every span of every matching trace. A search for trace IDs followed by a request for the traces returns the same spans. RFC 0025 will remove the method from the storage API and from the query service.
- **A caller wants to state how much detail a trace search returns.** A caller that needs only the IDs of the matching traces has no method for that in API v3. The storage API has three methods for one trace search: `FindTraceIDs`, `FindTraceSummaries`, and `FindTraces`.
- **New kinds of entity are coming.** A GenAI application records a session, which holds many traces, and a turn, which is one exchange inside a session. An evaluation UI asks for a `SELECT` over spans with aggregates ([RFC 0019](./0019-sql-query-surface.md)). A method per kind of entity would need a request message, a capability that a reader declares, a route, and an MCP tool each time.

### 1.1 Objectives

- **O1.** Every search method that this RFC adds will satisfy the rules of [RFC 0026](./0026-service-behavior-rules.md) on limits, results, error codes, page tokens, and tenants (R1, R2, R4 to R8, R11, R12), except for the departures that section 7.1 lists. A change that implements such a departure must record it in the inventory of RFC 0026 §7, as RFC 0026 §4 requires.
- **O2.** One method will serve a trace search at each level of detail. The caller will list the values that it wants for each trace, and a list of trace IDs will be the request whose response will hold only the trace ID.
- **O3.** A search for a new kind of entity will need no new RPC, no new method of the storage API, no new HTTP route, and no new MCP tool.
- **O4.** A SQL statement of RFC 0019 will compile to the same methods, aggregates and `GROUP BY` included.
- **O5.** The primary search methods will follow the rule on the size of a result item (principle 1). `FindTraces` does not follow it today.
- **O6.** The API will have a small set of primary search methods. Every other search method will be deprecated and served on top of the primary ones.

This RFC covers search. Loading traces by ID, with `GetTraces`, is out of its scope and belongs to [RFC 0025](https://github.com/jaegertracing/jaeger/pull/10644).

---

## 2. Principles

Each principle names the rule of RFC 0026 that it follows from. Section 5 applies them to the design.

1. **A result item must not grow with the number of spans of an entity.** A search must return spans or rows. It must not return the spans of an entity: a trace has no maximum number of spans, and a session has no maximum number of traces. A caller that needs the spans must ask for them in a second request, in pages or in a stream of bounded messages. This is "the rule on the size of a result item". (R1, R4)
2. **The response must be a message that Jaeger defines.** It must hold the items, the next page token, and a statement that a result was cut. A stream of OTLP `TracesData` has no field for the last two. (R1, R6)
3. **The limits must be on the work, not only on the response.** A page size limits what a response holds. An aggregate reads every matching span of its time range to return ten rows, so the width of the time range must have a maximum and the request must have a time limit. Only the time limit bounds the spans that `AGGREGATE_OVER_ALL_KEY_SPANS` reads outside the range. (R2, R5)
4. **The RPC must decide the type of the response.** A field of the request can select which values an item holds. It must not select a different message. [RFC 0011](./0011-trace-summary-api.md) decided against a `summary=true` flag on `FindTraces` (its alternative A), and [RFC 0016](./0016-span-search.md) §4.4 decided against a `oneof` result that the request chooses, both for this reason.
5. **A kind of entity is a key and a set of aggregates.** The result of an entity search must be one row per value of the key, and not the spans. A new kind of entity must be a new key and new aggregates in a request, and not a new method. Section 3 defines the model.
6. **Generic building blocks come before specific methods.** The API must serve a need with clauses that a caller combines in a request, and not with a method that fixes the columns of one use, as `FindTraceSummaries` does. The request must state the key and the aggregates as expressions. A name for a kind of entity, a name for one of its values, and a preset list of values are each a shorthand for such a request. This RFC adds none of them (section 5.8).
7. **The backend will compute a row where it can.** It will compute the row when the query runs or when the spans are written. Where the query service computes a row, it must read at most a configured number of spans for the row, and the incomplete-aggregates mark of section 5.3 applies to the row. (R4, R6)
8. **A request message must fit its result.** `FindSpans` returns spans and `Query` will return rows, so each will have a request of its own. The two will share the parts that describe the spans to read: the time range, the filter, and the pagination. One function must enforce the maxima of R2 on those parts.

---

## 3. An entity is a row of aggregates

Jaeger stores spans, and no record of a trace, a session, or a turn. The spans of one entity share a key. An entity search will not return those spans, which is what `FindSpans` does. It will return one row for the entity, and the row will hold the key and aggregates that are computed over the spans. A row with the trace ID as the key will hold the values of a trace summary.

A kind of entity will therefore be defined by two things: its key, and the aggregates of its row. Each kind will have its own aggregates:

| Kind of entity | Key | Aggregates of the row |
|---|---|---|
| Trace | The trace ID. | The fields of `TraceSummary`: the earliest start and the latest end time, the number of spans and of spans with an error, the name and the service of the root span, the services. |
| Session | An attribute that names the conversation. The OpenTelemetry attribute registry defines `session.id` and `gen_ai.conversation.id`. | For example the start and the end time, the number of traces, and the sum of `gen_ai.usage.input_tokens` and of `gen_ai.usage.output_tokens`. |
| Turn | The key of the session together with an attribute that names the turn in the instrumentation of the deployment. | For example the start time, the duration, the number of model calls and of tool calls, and the same sums of tokens. |

A search for an entity involves two sets of spans. The spans in the time range that match the filter determine which keys are in the result. The row of a key has aggregates computed over every span that has that key, whether or not the span starts in the time range ([RFC 0027](./0027-time-range-semantics.md) §3.5). A request can narrow the aggregates to the spans in the range, or to the matching spans (section 5.2). How a backend computes the result, in one statement with a subquery or in several, is its own choice.

For example, a trace has 100 spans, of which 10 start before the time range, and the filter matches 3 of the others. The search will return one row for the trace, and its span count will be 100.

Two things follow.

- **A list of trace IDs will be the same row with the key alone.** The level of detail that a caller asks for will be a list of aggregates, and it will never include the spans (principle 1).
- **A search for an entity will not be the `GROUP BY` of SQL.** A `GROUP BY` over spans computes each aggregate over the matching spans only, and returns a span count of 3 in the example. An entity search and a `GROUP BY` both return rows, so one method will serve both, and its request will state which spans the aggregates cover (section 5.2).

---

## 4. The search methods

This section decides which search methods the whole stack has, from API v3 and the MCP tools down to the storage API, and then whether the storage API can have fewer.

### 4.1 Search methods across the whole stack

The search API can take four shapes.

- **A: a method per entity and per level of detail.** This is the shape of today: `FindTraceIDs`, `FindTraceSummaries`, and `FindSpans`, to which `FindSessions`, `FindTurns`, and the row-returning RPC of RFC 0016 would be added.
- **B: a typed method per entity, with a view.** `FindTraceSummaries` would take a view, which is a preset list of fields, and its ID view would replace `FindTraceIDs`. `FindSessions` and `FindTurns` would each return a summary message of their own, with a view. The row-returning RPC would be added for the aggregates of SQL.
- **C: `FindSpans` and `Query`.** `FindSpans` would return spans. `Query`, the row-returning RPC, would return rows, for every key and for the aggregates of SQL. Every other search method would be deprecated and served on top of these two.
- **D: one `Search` method.** The request would name the entity and the level of detail, and the response would hold a `oneof` of spans, summaries, and rows.

| Criterion | A: method per entity and level | B: typed method per entity, with a view | C: `FindSpans` and `Query` | D: one `Search` method |
|---|:-:|:-:|:-:|:-:|
| The RPC decides the type of the response (principle 4) | 🟢 | 🟢 | 🟢 | ❌ |
| Trace IDs need no method of their own (O2) | ❌ | 🟢 | 🟢 | 🟢 |
| A new entity needs no new RPC, storage method, route, and MCP tool (O3) | ❌ | ❌ | 🟢 | 🟢 |
| An entity can have aggregates that differ by deployment¹ | ❌ | ❌ | 🟢 | 🟢 |
| Serves `SELECT` with aggregates (O4) | 🟨² | 🟨² | 🟢 | 🟢 |
| The maxima of R2 are stated in few places (principle 8) | ❌ | 🟨³ | 🟢 | 🟢 |
| The existing clients need no new decoder | 🟢 | 🟢 | 🟨⁴ | ❌ |
| Little work before the first use | 🟢 | 🟢 | ❌⁵ | ❌⁵ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The attribute that names a session differs between instrumentations, and the values that a GenAI deployment computes for a session, such as tokens, cost, and scores, are not a closed set. A typed summary message would fix both in the IDL.
- ² The row-returning RPC would still be needed, beside the typed methods.
- ³ Each typed method would have its own request message, but one view would replace the methods per level of detail.
- ⁴ The UI and the MCP tools decode `TraceSummary` today. The deprecated methods will keep answering until those clients decode rows.
- ⁵ A row needs an encoding of a typed value and the metadata of a column, and neither exists.

This RFC recommends **option C, `FindSpans` and `Query`**. Two criteria decide against options A and B, which have a method per entity: "a new entity needs no new RPC" and "an entity can have aggregates that differ by deployment". A session has no fixed message, and each typed method would need a capability, a route, and a tool of its own. The criterion on the type of the response decides against option D. RFC 0011 and RFC 0016 §4.4 each decided against a response whose type the request selects.

The recommended shape accepts three costs. Nothing new will be served until the row result is built. `FindTraceSummaries`, which RFC 0011 delivered and the UI calls, will be deprecated, and the UI and the MCP tools will have to move to rows. The query service will need code that computes the columns of a trace summary from spans, for a backend that cannot (section 5.5). The two criteria that the recommended shape loses are costs of the migration, which will end when the clients have moved. The criteria that the other shapes lose are properties of the API, which would stay.

### 4.2 One or two search methods in the storage API

API v3 returns spans as OTLP, so it will keep two methods. `tracestore.Reader` and the remote storage API are internal to a deployment and its storage plugins, and they could have `Query` alone. A whole span would then be a column of a row.

A single method would also work, because the query service could write every `FindSpans` request as a `QueryRequest`. It would select the span, would add one hidden column for each term of `order_by`, and would name those columns in the `order_by` of the new request. The time range, the `filter`, the pagination, and `totals` would be copied. "The slowest spans first" would become:

```
select:   span AS span, duration AS o1 (hidden)
order_by: o1 desc
```

The expression language has no term for a whole span, and a value of `Row` will be an `AnyValue`, which has no type for a span with its resource and instrumentation scope. This shape would add both.

The options are:

- **Two methods, each with its own order.** `FindSpans` would keep the four order fields of RFC 0016 and would have no count.
- **Two methods with the same order and count.** `FindSpans` will return spans, and will take the changes of section 5.1.
- **One method.** The storage API would have `Query` only, and the query service would turn its rows of spans back into OTLP.

| Criterion | Two methods, each with its own order | Two methods with the same order and count | One method |
|---|:-:|:-:|:-:|
| Whole spans can be ordered by any value and counted | ❌ | 🟢 | 🟢 |
| Order, count, paging, and their checks are defined once | ❌ | 🟨¹ | 🟢 |
| A reader has one search method to implement | ❌ | ❌ | 🟨² |
| Needs no new expression term and no new type of value in a row | 🟢 | 🟢 | ❌ |
| A response can send spans that share a resource with one copy of it | 🟢 | 🟢 | 🟨³ |
| The readers and storage plugins that serve `FindSpans` need no change to keep working | 🟢 | 🟢 | ❌⁴ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The rules would be the same, and each of the two methods would state its order in its own message.
- ² The method would be one, but a reader would still return two kinds of result: whole spans, and rows of values.
- ³ A row would hold one span with its resource and its instrumentation scope. A `FindSpans` response may group adjacent spans under one copy of both (RFC 0016 §6.4), which the memory reader does not do today.
- ⁴ Each would have to move to `Query`. The move could be staged as the removal of `FindTraceIDs` is (M7).

This RFC recommends **two methods with the same order and count**. A caller gets the same benefit as from a single method, which is one set of rules for order and count. A single method would in addition remove one method signature, while a reader would still build both kinds of result, and it would need a new type of value for a span.

---

## 5. Design

This section states the design. [Appendix A](#appendix-a-settled-edge-cases) settles the edge cases: the rules for single fields, what a service rejects, and corner behavior. A rule of Appendix A binds the implementation as a rule of this section does. Both use three terms:

- "The receiving service" is the service that receives the request, which is the query service or the remote storage server.
- A service "rejects" a request that is invalid, with `InvalidArgument`.
- A service, a reader, or the SQL compiler "refuses" a request that is valid and that it cannot serve, with `Unimplemented`.

### 5.1 The two methods

```proto
service QueryService {
  // Exists (RFC 0016). Returns the spans that match.
  rpc FindSpans(FindSpansRequest) returns (stream FindSpansResponse);

  // New. Returns rows. A row is computed from one matching span, or from
  // a group of spans when the request has a GROUP BY or an aggregate.
  // Over HTTP: POST /api/v3/query.
  rpc Query(QueryRequest) returns (stream QueryResponse);
}

// The request has the clauses of a SELECT statement over spans.
message QueryRequest {
  // start_time_min <= start_time of the span < start_time_max (RFC 0027).
  google.protobuf.Timestamp start_time_min = 1;
  google.protobuf.Timestamp start_time_max = 2;

  // WHERE: a condition on a span, in the expression language of FindSpans.
  jaeger.expression.v1.Call filter = 3;

  // SELECT: the columns of a row, in the order of the response.
  repeated Column select = 4;

  // GROUP BY: aliases of entries of `select`. These columns are "the key":
  // one row is returned for each distinct value of them.
  repeated string group_by = 5;

  jaeger.expression.v1.Call having = 6;   // a condition on a row
  repeated RowSortOrder order_by = 7;     // the order of the rows
  AggregateOver aggregate_over = 8;       // the spans that an aggregate covers
  Pagination pagination = 9;              // the message of FindSpans
  bool totals = 10;                       // asks for total_rows and totals
}

message Column {
  jaeger.expression.v1.Expression expression = 1;

  // The name of the column, in the request and in the response.
  string alias = 2;

  // A hidden column is left out of the response. It exists for group_by,
  // having, or order_by to refer to.
  bool hidden = 3;

  // FILTER (WHERE …): each aggregate of this column reads only the spans
  // that satisfy this condition.
  jaeger.expression.v1.Call filter = 4;

  // How the totals row combines the values that the rows have in this column.
  string totals_function = 5; // "", "sum", "avg", "min", or "max";
                              // "" is the default of section 5.3
}

message RowSortOrder {
  string column = 1;    // the alias of an entry of `select`
  string direction = 2; // "", "asc", or "desc", as in SpanSortOrder
}

// A new term of jaeger.expression.v1.Expression, next to attr, field, nested,
// scalar, list, and call:
//   ColumnReference column = 7;
// It stands for the value of the entry of `select` that has this alias.
// It is accepted only in having.
message ColumnReference {
  string alias = 1;
}

enum AggregateOver {
  // The same as AGGREGATE_OVER_MATCHING_SPANS.
  AGGREGATE_OVER_UNSPECIFIED = 0;

  // The spans that match the filter and start in the time range.
  AGGREGATE_OVER_MATCHING_SPANS = 1;

  // Every span that has the key of a matching span, matched or not, and
  // starts in the time range.
  AGGREGATE_OVER_KEY_SPANS_IN_RANGE = 2;

  // Every span that has the key of a matching span, whenever it started.
  AGGREGATE_OVER_ALL_KEY_SPANS = 3;
}

message QueryResponse {
  repeated ColumnInfo columns = 1; // in the first message of the stream
  repeated Row rows = 2;
  string next_page_token = 3;
  bool truncated = 4;
  Row totals = 5;        // first message of the first page only
  uint64 total_rows = 6; // first message of the first page only
}

message ColumnInfo {
  string name = 1;
  ColumnType type = 2;
}

message Row {
  repeated opentelemetry.proto.common.v1.AnyValue values = 1; // in the order of columns
  // True when a limit stopped the reading of spans, so that the aggregates of
  // the row cover fewer spans than aggregate_over asks for (section 5.3).
  bool aggregates_incomplete = 2;
}

// New fields of the messages of FindSpans. M1 assigns their numbers.
//   FindSpansRequest:  bool totals
//   FindSpansResponse: uint64 total_rows, the number of matching spans, set
//                      in the first message of the first page only
```

The same method with the same messages will be added to `tracestore.Reader` and to the remote storage API.

`Query` will have a request message of its own, because its clauses describe a row. It will share with `FindSpans` what describes the spans to read: the time range, the `filter`, and the `Pagination` message. [RFC 0027](./0027-time-range-semantics.md) defines the time range.

`FindSpans` will change in three ways. The first two let it order and count spans as `Query` orders and counts rows of spans:

- **Order.** The `order_by` of `FindSpans` (RFC 0016 §6.2) holds expressions, of which RFC 0016 §6.3 accepts four span fields. It will accept every expression that `select` will accept in a row of one span: a field, an attribute, arithmetic over values of the span, and `json_extract` without `[*]`.
- **Count.** A request with `totals` will get `total_rows`.
- **Limits.** The maxima of section 5.4 will apply to it.

A search for "the 20 spans with the most input tokens, with all their attributes, and the number of spans that matched" will then be one request of `FindSpans`.

**Query interceptors** ([RFC 0016](./0016-span-search.md) §4.7) will gate `Query` through two new methods of the `Interceptor` interface, because the existing hooks take searches for spans and traces and no rows:

- `OnRowQuery` runs before every `Query` request. It sees the whole request, including `select`, `filter`, and `having`, so it can reject a request that lacks a condition that a policy requires. It can also narrow the `filter`. When the aggregates cover the spans of a key, the `filter` selects the keys and does not limit those spans.
- `OnRowResult` runs on each chunk of rows, with the columns of the request. It can drop a row and can mask a value.

The request and row types of the two methods must be public, next to the interface in `components/extension/jaegerquery/queryinterceptor`. An implementation with no policy for rows will embed a type whose two methods refuse `Query`, as `UnsupportedSpanSearch` does for span searches, so that no policy is bypassed. `FindTraces` and `FindTraceSummaries` will keep `OnTraceQuery` and `OnTraceResult` and will run neither of the two methods, also when the query service serves them through `Query`. Appendix A states what changes when the query service computes the rows itself.

The following requests show what `Query` will serve. Each expression is written as in SQL for brevity, and `expression AS alias` is one `Column`.

| The caller wants | Request |
|---|---|
| The name and the duration of each span of service `checkout` with an error, as a table | `select`: `name AS name`, `duration AS duration`<br>`filter`: service is `checkout` and status is error |
| The IDs of the traces that have a span of service `checkout` with an error, the latest first | `select`: `trace_id AS trace_id`, and `max(start_time) AS latest` as a hidden column<br>`group_by`: `trace_id`<br>`filter`: service is `checkout` and status is error<br>`order_by`: `latest`, `desc` |
| A summary of each of those traces | `select`: `trace_id AS trace_id`, `min(start_time) AS start`, `max(end_time) AS end`, `count() AS spans`, and `count() AS errors` with the column `filter` "status is error"<br>`group_by`: `trace_id`<br>`filter`: the same as above<br>`aggregate_over`: `AGGREGATE_OVER_ALL_KEY_SPANS` |
| The sessions that called the model `m1`, with their tokens, the largest first | `select`: `attributes['gen_ai.conversation.id'] AS session`, `min(start_time) AS start`, `sum(attributes['gen_ai.usage.input_tokens']) AS input`<br>`group_by`: `session`<br>`filter`: `attributes['gen_ai.request.model']` is `m1`<br>`order_by`: `input`, `desc`<br>`aggregate_over`: `AGGREGATE_OVER_ALL_KEY_SPANS` |
| The number of spans with an error, by service | `select`: `service AS service`, `count() AS errors`<br>`group_by`: `service`<br>`filter`: status is error<br>`aggregate_over`: `AGGREGATE_OVER_MATCHING_SPANS` |

### 5.2 The request

**The three forms of a request.** A request will have one of three forms, as a `SELECT` statement does:

- *No `group_by` and no aggregate.* One row for each span that matches the filter, with each column computed on that span. This is the search of `FindSpans` with a table as the result.
- *A `group_by`.* One row for each distinct value of the key. The expression of a key column will be computed on one span and must not hold a call of an aggregate function. The expression of every other column must be an "aggregate expression": a call of an aggregate function, or an arithmetic expression over such calls and constants.
- *An aggregate and no `group_by`.* Every column must be an aggregate expression, and the response will hold one row over all the spans that match, as `SELECT count(*) FROM spans` does.

**Columns.** `group_by`, `having`, and `order_by` must refer to a column by its alias and by nothing else, so that a service never has to decide whether two expressions of a request are equivalent. For "the ten sessions with the most tokens, IDs only", the sum of tokens is a hidden column that `order_by` names.

**Aggregates.** The functions will be the `op` values that RFC 0016 §5.1 names, `count_distinct`, and `first`. `count_distinct` counts the distinct values of an expression. `first` returns the value of an expression on the earliest span that the aggregate reads, by start time, then by the lowest trace ID, then by the lowest span ID. When spans tie on all three, the `first` columns of a row that have the same column `filter` must pick the same span. An argument can be arithmetic over values of one span, such as `sum(add(input_tokens, output_tokens))`.

**A condition on one aggregate.** The `filter` of a column narrows the spans that its aggregates read. In a trace summary, the number of spans with an error is a `count` with the column `filter` "status is error". The service and the name of the root span are `first` of each, with the column `filter` "the span has no parent". `first` picks the span before it evaluates the expression, and returns no value when that span has none, so both values come from one span.

**The spans that the aggregates cover.** The time range and the `filter` always select the matching spans, and `aggregate_over` states which spans the aggregates read:

| `aggregate_over` | Spans that an aggregate covers |
|---|---|
| `AGGREGATE_OVER_MATCHING_SPANS` | The matching spans. This is the `GROUP BY` of SQL. |
| `AGGREGATE_OVER_KEY_SPANS_IN_RANGE` | Every span that has a matched key and starts in the range. |
| `AGGREGATE_OVER_ALL_KEY_SPANS` | Every span that has a matched key, whenever it started, as a trace summary does. |

With the last two, the `filter` selects the keys and does not limit the spans that are aggregated. A condition that must also limit them is the column `filter` of each column. The rows of `AGGREGATE_OVER_ALL_KEY_SPANS` for two adjacent ranges do not add up: an entity with a matching span in both ranges appears in both with all of its spans. Unlike in SQL, a span that has no value for a key column is counted in no row.

**Stored values.** A search must select spans and compute rows and aggregates from the values as they are stored, whichever component computes them. The adjusters of the query service are outside the scope of this RFC.

**Two levels of condition.** `filter` is a condition on a span, and `having` is a condition on the columns of a row, the key columns included. "The sessions that called the model `m1` and used more than a million tokens" has the model in `filter` and the sum of tokens in `having`. `having` compares entries of `select`, each named by a `ColumnReference`, with constants and with each other. The trace search of today has only the first level. `Query` will accept either level or both, so "the sessions with more than a million tokens" is a request with `having` and no `filter`; a backend that aggregates at query time reads every span of the time range for it. Because `filter` applies to one span at a time, a request for the sessions in which one span has the model `m1` and another has the tool `search` needs two hidden columns, each a count with a column `filter`, and a `having` that requires both above zero.

**Order.** `order_by` names columns by alias. A reader that cannot return rows in the requested order must refuse the request and must not return them in another order. Section 5.5 and Appendix A state the exceptions, for the order of the trace-ID search. `having` and `order_by` use the values that the reader computed, including those of a row with the incomplete-aggregates mark (section 5.3). One column is an exception to `aggregate_over`: in a request for aggregate trace rows, the hidden `max(start_time)` that `order_by` names covers the matching spans (Appendix A).

**Arithmetic.** The expression language will gain the call operators `add`, `sub`, `mul`, and `div`. The duration of a trace is `sub(max(end_time), min(start_time))`, and a request can order by it to get "the slowest traces first". A division by zero must have no value, on every reader.

**Values inside JSON.** Some attributes hold a JSON document as a string, such as the messages of a model call. The expression language will gain the `json_extract` operator that RFC 0005 §5.6 proposes: `json_extract(reference, path)`, or `json_extract(reference, path, type)`, where the type is `string`, `int`, `double`, or `bool`. The type is required where the value is ordered or computed with (Appendix A). With the attribute `output` = `{"choices":[{"role":"user"},{"role":"assistant","tokens":12}]}`:

| Expression | Result |
|---|---|
| `json_extract(output, "choices[-1].role")` | `assistant` |
| `eq(json_extract(output, "choices[*].role"), "user")` | true, because one element has the role |
| `json_extract(output, "choices[1].tokens", "int")` | 12 |
| `json_extract(output, "choices[0].tokens", "int")` | no value |

**The value of an attribute.** `select`, `order_by`, and a key column need one value per span. There, and in the reference inside `json_extract`, an attribute with no level will have the value of the span, and the value of the resource when the span has none.

### 5.3 The response

**Columns and rows.** The columns of a row are those of `select` that are not hidden, in their order. `ColumnInfo` gives each its alias as the name, and a type, which distinguishes a timestamp and a duration from other integers, because `AnyValue` does not. A row holds one `AnyValue` per column.

**Totals.** A caller cannot compute a line such as "1,234 sessions, 5.6M tokens" from a page of 20 rows. For the first page of a request with `totals`, the reader must return `total_rows`, the number of rows of the whole result, and the row `totals`. By default, each column of `totals` that is an aggregate expression must be computed over every span that the aggregates of all the rows cover, as if the request had no `group_by`. A column with a `totals_function` will be combined from the values of the rows instead, as their sum, average, minimum, or maximum, which gives a value such as the mean duration of a session.

In a request with no `group_by` and no aggregate, a row is a span, and the reader must return `total_rows` and no row `totals`. A request with an aggregate and no `group_by` must not ask for `totals`. The rules on `total_rows` also apply to `FindSpans`.

**Cut results.** A reader that cannot page a result must return its first page with no page token, and must set `truncated` in the last message of the stream when it left rows out (R6). The query service or a reader must set `Row.aggregates_incomplete` on a row that it computed from fewer spans than `aggregate_over` asks for. The query service will do so when it stops at `max_spans_per_trace`, the limit on the spans of a loaded trace (RFC 0025 §3.2). This is "the incomplete-aggregates mark". A reader that drops such a row by `having` must set `truncated`.

**Empty pages.** A page can hold no rows and still have `truncated` set or a next page, for example when the one trace of the page has no row and later pages have rows. The reader must then send one message with no rows that carries both fields. Only an empty `next_page_token` says that there are no more pages. `FindSpans` follows the same rule for `next_page_token`: a page with no spans that has a next page is one message with the token alone.

### 5.4 Limits

The query service and the remote storage server must run the same request checks for `FindSpans` and for `Query`, each through one function that the two services share, so that a direct client of the remote storage server is held to the same maxima (R2).

- **Time range.** The receiving service must reject a request that has no time range. The one exception is the search by trace ID of RFC 0027 §3.7: a request of `FindSpans`, or of `Query` with no `group_by` and no aggregate, whose `filter` can match only spans of the trace IDs that it names. The query service must refuse it for a reader that does not declare that it serves it (section 5.5.1).
- **Maxima.** The receiving service must reject a request whose time range is wider than a maximum, or whose `select`, `group_by`, `order_by`, or a list inside a filter is longer than a maximum (R2). The operator will configure each maximum, and the documentation will state it. The maximum on the width of the time range will be 30 days by default. A service must not start with a maximum on a list in a filter that is below the maximum page size, so that the trace IDs of one page fit in one request. The maxima on the time range, on `order_by`, and on a list in a filter will apply to `FindSpans` too, so the PR that adds the maximum on the time range to `FindSpans` will be a breaking change: a wider search that works today will then fail.
- **Page size.** The receiving service must reduce a `page_size` above its maximum to the maximum (R2). A `Query` request with no `pagination` must get the maximum as its page size.
- **Time limit.** The receiving service must end the request at its `request_timeout` ([RFC 0025](https://github.com/jaegertracing/jaeger/pull/10644) §3.1 and §3.5) and report `DEADLINE_EXCEEDED` (R5).
- **Tenant.** The receiving service must authenticate the client and check the tenant before it runs any other check of the request (R12). The reader must take the tenant from the context of the request, and must not compute a row over the spans of another tenant (R11, R12).

### 5.5 The storage API and backends that cannot aggregate

The two-method rule (section 5.9) will apply to `tracestore.Reader`. Section 5.6 states when `FindTraceSummaries` will leave it.

A caller of `Query` will always receive rows. Every reader must have the method `Query` and must declare which requests it serves. The query service must send a request to `Query` of the reader when the reader declares that it serves the request. For any other request, the query service will compute the rows itself from a method that the reader does serve, or will refuse the request.

| Request | Reader of the level "any aggregates" | Reader of the level "aggregate trace rows" | Reader of the level "trace IDs" |
| --- | --- | --- | --- |
| No `group_by` and no aggregate: one row per span | The reader | The query service, from `FindSpans` of the reader (section 5.5.2) | The query service, from `FindSpans` of the reader (section 5.5.2) |
| The trace-ID search (section 5.5.1) | The reader | The reader | The reader |
| Aggregate trace rows with the columns of a trace summary | The reader | The reader | The query service, from `GetTraces` of the reader (section 5.5.3) |
| Aggregate trace rows with any other column | The reader | The reader, which can refuse it | Refused |
| Any other request with a `group_by` or an aggregate | The reader | Refused | Refused |

#### 5.5.1 The capabilities of a reader

A reader must declare what it serves in `SearchCapabilities`. M1 will add nine fields to it:

| Field | Applies to `FindSpans` too |
|---|:-:|
| The level of `Query` that the reader serves, one of the three below | |
| A column `filter` | |
| `having` | |
| A request that has no `filter` | |
| Arithmetic | yes |
| `totals` | yes |
| `json_extract` | yes |
| Order by an expression other than the four fields of RFC 0016 §6.3 (section 5.1) | only |
| A search by trace ID that has no time range (section 5.4) | yes |

The zero value of the level field means "trace IDs", so a storage plugin that declares nothing has that level. A plugin that was built before M1 has no `Query` RPC. When such a server answers `Unimplemented` to the trace-ID search, Jaeger's client of remote storage must serve the search through the `FindTraceIDs` RPC, also after M7.

A reader must refuse a request that has a column `filter`, `having`, arithmetic, `totals`, or `json_extract`, or that has no `filter`, when it does not serve it. The one exception is the column `filter` of the columns of a trace summary (below).

The three levels are:

- **Trace IDs.** The "trace-ID search" is the request whose key and only column in the response is the trace ID, whose `aggregate_over` is `AGGREGATE_OVER_MATCHING_SPANS`, and whose `order_by` is the order of RFC 0014 §3.3, on a hidden column of `max(start_time)`. Every reader must serve it, with the code that backs its `FindTraceIDs`. A reader that returns a page token for this search must return the rows in that order. A reader that returns one page will return them in the order of its `FindTraceIDs`, which is the one exception to the rule on order of section 5.2.
- **Aggregate trace rows.** The first column of the key is the trace ID. A reader of this level must serve `AGGREGATE_OVER_ALL_KEY_SPANS`, and can refuse `AGGREGATE_OVER_KEY_SPANS_IN_RANGE`. It must serve the columns of a trace summary, those with a column `filter` included, whether or not it declares a column `filter` in general. It must also serve the request for the services of each trace (section 5.6). It can refuse any other column, and `AGGREGATE_OVER_MATCHING_SPANS` in every request but the trace-ID search. When it refuses `AGGREGATE_OVER_KEY_SPANS_IN_RANGE`, the query service must compute the rows as for the level "trace IDs" (section 5.5.3). When the database cannot compute a column of a summary, for example because Elasticsearch has Painless scripting turned off, the reader must answer `Unimplemented`, and the query service must then compute the rows as for the level "trace IDs" (section 5.5.3).
- **Any aggregates.** The reader must serve every key, every aggregate, and every value of `aggregate_over`, and the request with no `group_by` and no aggregate, with an `order_by` on any column of `select`. M3 will implement this level in the ClickHouse reader.

The "columns of a trace summary" are exactly the expressions below, each with the column `filter` that the table gives. A service recognizes such a column when its expression and its `filter` are these trees. It treats every other tree as another column, even one that has the same value.

| Value of a summary | Expression | Column `filter` |
|---|---|---|
| Trace ID (key) | `span.traceID` | |
| Earliest start time | `min(span.startTime)` | |
| Latest end time | `max(span.endTime)` | |
| Number of spans | `count()` | |
| Number of spans with an error | `count()` | `eq(span.status, "error")` |
| Service of the root span | `first(resource.service)` | `not(exists(span.parentSpanID))` |
| Name of the root span | `first(span.name)` | `not(exists(span.parentSpanID))` |
| Latest start time (hidden, for the order of the trace-ID search) | `max(span.startTime)` | |
| Service (the second key of the request for services) | `resource.service` | |

#### 5.5.2 Rows of spans from a reader below the level "any aggregates"

For a request with no `group_by` and no aggregate, the query service must compute the rows from `FindSpans` of a reader below the level "any aggregates". It must refuse a request that needs more than `FindSpans` of the reader does, such as arithmetic, `json_extract`, or an order that the reader lacks (Appendix A). It will call `FindSpans` with the same filter and page, will receive whole spans, and will copy the columns of each row from one span. The cost is that the backend returns every field of each span for a request that names a few columns.

#### 5.5.3 Aggregate trace rows from a reader that returns only trace IDs

A reader at the lowest level, "trace IDs", cannot aggregate. For such a reader, the query service will compute the aggregate trace rows itself, with the columns of a trace summary only, and will serve the second request that returns the services of each of those traces (section 5.6). It will ask the reader for a page of trace IDs, will load those traces with `GetTraces`, and will compute the columns from the loaded spans. It must stop reading a trace at `max_spans_per_trace` spans and must apply the incomplete-aggregates mark to the rows of that trace. It must refuse every other request that groups spans, because the reader cannot aggregate and the query service must not load every matching span. It must refuse `AGGREGATE_OVER_MATCHING_SPANS` in every request but the trace-ID search, because it does not evaluate the `filter`. It must also refuse `having`, `totals`, and any `order_by` but that of the trace-ID search on this path, because it computes one page of traces at a time.

### 5.6 The existing search methods

Each existing search method will be deprecated. The query service will serve it on top of the two methods once a reader serves the request, and it will then be removed from the storage API.

| Method | API v3 | Storage API | Served by |
|---|---|---|---|
| `FindTraceIDs` | Does not exist. | Will be deprecated in the remote storage API, then removed from `tracestore.Reader`. | `Query` with the trace ID as the key and the only column, in the order of RFC 0014 §3.3. |
| `FindTraceSummaries` | Will be deprecated. | Will be deprecated in the remote storage API, then removed from `tracestore.Reader`. | `Query` with the trace ID as the key, the columns of a trace summary, and `AGGREGATE_OVER_ALL_KEY_SPANS`, and a second `Query` for the services. |
| `FindTraces` | Will be deprecated. | RFC 0025 §3.7 will remove it. | The search for trace IDs through `Query`, followed by `GetTraces`, in the handlers that RFC 0025 §3.7 describes. |

- **The request.** `FindTraceSummaries` and `FindTraces` take `TraceQueryParameters`. The query service will convert it into a `QueryRequest`: the fields for the service, the operation, the attributes, and the duration will become a `filter` by the conversion of RFC 0005 §7, and `search_depth` will become the page size. An attribute becomes an equality with no level, which a reader that evaluates a filter matches against span and resource attributes only (RFC 0005 §5.1). The legacy search of such a reader also matches events today, and in some readers links and the scope, so these searches will return fewer traces. A reader with no filter support gets the legacy fields back and does not change.
- **A summary covers the whole trace, and so does its row.** RFC 0027 §3.4 requires a trace summary to cover every span of the matched trace, which a row with `AGGREGATE_OVER_ALL_KEY_SPANS` does. The query service must not fill a `TraceSummary` from a row with another value of `aggregate_over`.
- **The columns of a summary take two requests.** The first has the trace ID as the key and `AGGREGATE_OVER_ALL_KEY_SPANS`. The `services` of a summary is a list of counts per service, so the second request has the trace ID and the service as the key, its filter names the trace IDs of the page, and it uses `AGGREGATE_OVER_ALL_KEY_SPANS`. Only a span in the time range selects a key, so the time range of the second request must run from the earliest start to just after the latest end of the rows of the first, up to the maximum on its width. No column gives `orphan_span_count`.
- **Removal.** `FindTraceIDs` will be removed from a reader when `Query` of that reader serves the search for trace IDs, and `FindTraceSummaries` when `Query` of that reader serves aggregate trace rows. Until then the query service will keep calling the old method. A method will be removed from API v3 when its last client is gone.

### 5.7 SQL

RFC 0019 §4.4 selects a method from the shape of a statement. With this RFC the compiler will select between `FindSpans` and `Query`:

| Statement shape | Method | Compiled fields |
|---|---|---|
| `SELECT * FROM spans WHERE …` | `FindSpans` | As in RFC 0019. |
| `SELECT a, b FROM spans WHERE …` | `Query` | `select`: `a`, `b`. |
| `SELECT DISTINCT trace_id FROM spans WHERE …` | `Query` | The trace-ID search of section 5.5.1, so that every reader serves the statement. |
| `SELECT … FROM spans WHERE … GROUP BY …`, or an aggregate with no `GROUP BY` | `Query` | Each clause compiles to the field of its name, with `aggregate_over`: `AGGREGATE_OVER_MATCHING_SPANS`. |
| `SELECT a, b FROM traces WHERE trace_id IN (SELECT trace_id FROM spans WHERE …)` | `Query` | `select`: `trace_id` and the aggregates. `group_by`: `trace_id`. The inner `WHERE` is the `filter`, and `aggregate_over` is `AGGREGATE_OVER_ALL_KEY_SPANS`, because a row of `traces` describes a whole trace. |
| `SELECT k, … FROM spans WHERE k IN (SELECT k FROM spans WHERE …) GROUP BY k` | `Query` | The same for another key `k`, such as the attribute of a session, with `AGGREGATE_OVER_KEY_SPANS_IN_RANGE`, because the time conditions of the statement bound the relation `spans`. |

Each column of the relation `traces` (RFC 0019 §4.1) is a name for an aggregate, and the compiler will replace the name with the expression. Three rules of the compiler follow from the request.

- **The nested statement will be the SQL form of a search whose aggregates cover the spans of a key.** The dialect will gain no keyword and no setting for `aggregate_over`.
- **The compiler will write the aliases.** A statement names a column only where it has `AS`. The compiler must give every other column an alias, and must match an expression in `GROUP BY`, `HAVING`, or `ORDER BY` with a column of the `SELECT` list. Where no column matches, it must add a hidden column.
- **`aggregate(…) FILTER (WHERE …)` will compile to the `filter` of the column.** The compiler must refuse a column whose aggregates have different `FILTER` conditions. A call with no `FILTER` differs from a call with one.

The dialect will differ from SQL on a null key: a span with no value for a key column will be in no row, while SQL puts it in a group of its own. A column list over `spans` will go to `Query`, which replaces M2 of RFC 0019: that milestone would serve it from `FindSpans` with the projection of RFC 0016 §5.2.

### 5.8 What the design leaves out

Each item below is a shorthand for a `Query` request that a client can write without it. Each can be added later in the query service, which would replace the shorthand with the expressions before it calls the reader, with no change to `Query`. This RFC adds none of them, because the primitive has to be right first (principle 6), and whether they are needed is not known.

- **A view**, which is a preset list of values such as "IDs" or "summary". The list of columns in `select` answers the same question for any list.
- **A named kind of entity**, such as a relation `sessions` or `turns` in the SQL dialect, whose key the configuration of the query service would define.
- **A named value of an entity**, such as `input_tokens` for a sum over an attribute. The SQL dialect of RFC 0019 has one such shorthand already, the relation `traces` with its columns, and section 5.7 keeps it as a matter of the compiler.
- **A typed message per kind of entity**, such as a `SessionSummary`.

### 5.9 Binding decisions

1. API v3 and the storage API must have two search methods, `FindSpans` and `Query`. Every other search method must be deprecated and served on top of them (section 5.6). This is "the two-method rule".
2. Every search method of API v3 and of the storage API that is not deprecated must follow the rule on the size of a result item (principle 1).
3. A reader of the level "any aggregates" that aggregates when the query runs must take the key and the aggregates from the expressions of the request, and must not depend on a kind of entity.
4. API v3 and the storage API must not have a request field that selects a different response message. A request field can select which values a row holds.
5. API v3 and the storage API must not gain a method or a message for a new kind of entity. The one capability that a new kind of entity can need is that of a reader that computes rows when spans are written ([Appendix A](#rows-computed-when-spans-are-written-section-55)).
6. The query service and a reader must follow the incomplete-aggregates mark (section 5.3).
7. The only aggregates that the query service computes must be those of the columns of a trace summary, over the traces of one page of trace IDs, from at most `max_spans_per_trace` spans of a trace.
8. The service that receives a search request must enforce its limits, the remote storage server included.

---

## 6. Implementation Plan

Each milestone will be one or more PRs and will leave `main` working. M5 will follow M1 of RFC 0025, which will remove `FindTraces` from the storage API and from the query service.

- **M1 — IDL and storage interface.** M1 will define the messages of section 5.1, the new fields of `FindSpans`, and the `json_extract` operator in the IDL of API v3 and of the remote storage API, will correct the two comments that describe a row-returning RPC which shares `SpanQueryParameters` (on fields 6 to 15 of that message and on `FindSpansResponse.spans`), will change the comments that promise an empty stream for a search with no results (section 5.3), and will add `Query` and the capabilities of section 5.5 to `tracestore.Reader` and to the client and the handler of the remote storage API. Every reader will serve the search for trace IDs through `Query`: M1 will add shared code that converts the request and calls the `FindTraceIDs` of the reader, as a step that M7 will remove.
- **M2 — Query service and API v3.** M2 will add `Query` to the query service and to the gRPC and HTTP handlers of API v3, with the limits of section 5.4, those on `FindSpans` included, the shared request checks, and the two interceptor methods of section 5.1. It will add `request_timeout` to the remote storage server, and will follow M10 of RFC 0025, which adds it to the query service. It will also serve the request with no `group_by` and no aggregate from `FindSpans` of the reader (section 5.5). It will be a breaking change: `FindSpans` will refuse a time range wider than the maximum, and every interceptor will have to implement the two new methods.
- **M3 — Readers that aggregate.** M3 will implement every request of `Query`, and the order and the count of `FindSpans` of section 5.1, in the ClickHouse reader, where `json_extract` will map to the `JSONExtract` functions, whose array positions count from 1 and from -1 at the end, and aggregate trace rows in the Elasticsearch/OpenSearch reader.
- **M4 — Aggregate trace rows for a reader that cannot aggregate.** M4 will add the computation of section 5.5 to the query service. It will depend on M2, and on M3 of RFC 0025 for the limit on the spans of a loaded trace.
- **M5 — The existing methods on top.** M5 will serve `FindTraces`, and `FindTraceSummaries` for a reader whose `Query` serves aggregate trace rows or that has no `FindTraceSummaries` of its own, through `Query` in the query service, as section 5.6 describes, and will mark both methods as deprecated in API v3. It will be a breaking change: on a reader that evaluates a filter, a legacy attribute will no longer match events, links, or the scope (section 5.6), and `FindTraceSummaries` will report no `orphan_span_count` where it is served through `Query`. It will depend on M2 and M4, and on M3 of RFC 0025.
- **M6 — Clients.** M6 will move the search page of the UI and the MCP tools to `Query`, will add the SQL mappings of section 5.7, and will add one MCP tool that returns rows. It will depend on M4.
- **M7 — Removal.** In each reader, M7 will move the code of `FindTraceIDs` under `Query`, and then will remove that method from `tracestore.Reader`. It will mark the RPCs of `FindTraceIDs` and of `FindTraceSummaries` in the remote storage API as deprecated. `FindTraces` of API v3 is turned off by the feature gate `jaeger.query.disableFindTraces` of RFC 0025 §3.7, and this RFC adds no gate. M7 will remove `FindTraceSummaries` from `tracestore.Reader` once the `Query` of every reader in the repository that has the method serves aggregate trace rows. The query service will compute the summaries of a storage plugin that was built before M1 from `GetTraces`. M7 will depend on M3, M5, and M6.

---

## 7. Limitations

- **Nothing new is served before M2, and sessions need a backend that aggregates.** In M3 only the ClickHouse reader serves every request. On every other backend `Query` serves aggregate trace rows, and rows of spans where the reader serves `FindSpans`.
- **Every reader that serves aggregate trace rows has to compute the columns of a trace summary.** Those columns need the `first` function, which takes a value from the earliest span, and a column `filter`, which limits the spans that one column reads.
- **A row of a trace holds no count of orphan spans.** `TraceSummary` has `orphan_span_count`, and no aggregate of this RFC gives it. A client that moves from `FindTraceSummaries` to `Query`, the UI included, will lose that value.
- **The expression language has no scalar function.** A request cannot group spans by a part of a timestamp, such as the minute. That needs a function that rounds a timestamp, which is left to a later RFC and needs no change to the request.
- **Only the ClickHouse reader serves arithmetic and totals itself.** Each is a capability (section 5.5). The query service evaluates neither for another reader, so a column such as the total tokens of a trace needs a reader that aggregates. On a reader that serves neither arithmetic nor totals, a request cannot order traces by their duration and gets no totals, and `FindSpans` orders by the four fields of RFC 0016 §6.3 only. Ordering spans by an attribute or a value inside JSON has no index, so the database reads that value from every matching span. The SQL dialect of RFC 0019 gains no clause for totals in this RFC.
- **Totals read every span that the result covers.** A request with `totals` and a page size of 20 costs the reader the aggregation of all the rows. The maximum on the time range and the time limit of section 5.4 bound that work, and with `AGGREGATE_OVER_ALL_KEY_SPANS` only the time limit bounds what is read outside the range. RFC 0016 §5.3 keeps time-bucketed metrics out of the span query, and RFC 0027 (§3.5, binding decision 8) states how a grouping by a rounded `start_time` must round.
- **`filter` and `having` are joined by "and".** "The sessions that called the model `m1`, or that used more than a million tokens" has no `filter`: both conditions go into `having`, the first as a count with a column `filter`. A backend that aggregates at query time then reads every span of the time range.
- **`filter` selects by the whole key.** When the aggregates cover the spans of a key, a request cannot select traces by a condition and return one row per trace and service. A client asks for the services of each trace in a second request for this reason (section 5.6).
- **An aggregate of aggregates is limited to the totals row.** The request has no subquery. `totals` gives a sum, an average, a minimum or a maximum of a column over all the rows, such as the average number of spans per trace, and it gives nothing for each of several groups of rows, such as that average for each service.
- **A value inside JSON is parsed when the query runs.** `json_extract` reads the whole document of every span that the request covers, and no index narrows that work. The time range and the time limit of section 5.4 bound it. A backend that cannot parse a value when a query runs cannot filter or order by it.
- **Two fields of one element cannot be tied together.** "A choice whose role is `assistant` and whose finish reason is `length`" needs the `some` quantifier of RFC 0005 §5.5 over an array of the document. The request can state each condition, and each may then hold for a different element. A request also cannot turn each element of an array into a row, or ask for the length of an array.
- **Only the memory reader returns trace IDs in the order of RFC 0014 §3.3 today.** Section 5.5 requires that order of a reader that pages the search for trace IDs. The Elasticsearch/OpenSearch and ClickHouse readers declare `Paginated` for `FindSpans` and serve the search for trace IDs as one page. The following readers return trace IDs from `FindTraceIDs` in another order:
  - Elasticsearch/OpenSearch: by the latest start time, descending, with no second term for equal times.
  - Badger: by a timestamp, descending. A search with a service orders equal timestamps by trace ID, descending, and a search without one has no second term.
  - ClickHouse: distinct trace IDs with no `ORDER BY`. M3 will add the order.
  - Cassandra: no order, because the reader collects the IDs in a Go map.
- **The query service computes trace summaries a second way.** Section 5.5 needs it for a reader that cannot aggregate, and it repeats for those columns what a backend such as ClickHouse does.
- **The order of pages of rows on Elasticsearch/OpenSearch is not designed.** RFC 0014 §7.2 proposes to page the trace search with field collapse on the trace ID and `search_after`, sorted by start time. Whether that mechanism pages another key in the order of the latest span was not tested. The [Elasticsearch documentation of field collapse](https://www.elastic.co/docs/reference/elasticsearch/rest-apis/collapse-search-results) states: "Using `search_after` is only supported when sorting and collapsing on the same field." The [OpenSearch documentation](https://docs.opensearch.org/latest/search-plugins/searching-data/collapse-search/) states the same restriction. Both rule out a search that collapses on one field and sorts by another, which includes the mechanism of RFC 0014 §7.2 itself.
- **A reader that cannot page returns at most one page.** The caller cannot ask for the rows that `truncated` reports as left out. A reader whose search depth is approximate can leave rows out without knowing it.
- **A legacy attribute will match less on a reader that evaluates a filter.** The trace-ID search of `FindTraces`, and of `FindTraceSummaries` where it is served through `Query`, will no longer match it on events, links, or the scope (section 5.6). Jaeger gives an operator no way to detect which searches return fewer traces.
- **A deployment with a query interceptor gets no `totals`.**
- **An interceptor cannot limit the spans that an aggregate covers by one condition.** When the aggregates cover the spans of a key, a `filter` that it narrows selects fewer keys, and the row of a selected key still counts spans that the narrowed `filter` does not match. A field for such a condition is left to a later phase.
- **Whole rows cost more, and rows bounded by the range are partial.** `AGGREGATE_OVER_ALL_KEY_SPANS` reads spans outside the time range. With `AGGREGATE_OVER_KEY_SPANS_IN_RANGE`, a session or a trace that began before the range gets a row over a part of its spans, and the row does not say so.
- **A typed condition can select part of a group.** A group holds the int 1 and the double 1.0 together, while a condition with a typed constant matches only the values stored with that type (RFC 0005 §5.4). A caller that opens such a group with an `int` constant gets only its int spans.
- **Rows hold stored values (section 5.2).** A summary that the query service computes today runs the adjusters first, so the row of `Query` for the same trace can have other counts and times.
- **A session row covers the spans that have the key.** A deployment that sets the attribute of the session on the root span only gets rows over one span per trace. A row over the whole traces of a session must also read every span of every such trace, which no request states.
- **A caller has to know the key.** With no named kind of entity (section 5.8), a client that searches for sessions has to know which attribute names a session in the deployment (section 3). Whether the OpenTelemetry attribute registry or the semantic conventions for GenAI define an attribute that names a turn is not known.
- **The rules outside search stay broken.** Neither this RFC nor RFC 0025 addresses the three list methods (R1), `Export` (R3, R9), the error codes (R8), authentication of the `remote-storage` binary (R12), the limit on requests in progress (R13), and the rate limit per client (R14).
- **RFC 0025 is not merged.** This RFC names its sections and milestones, and it has to follow them if they change.

### 7.1 Departures from RFC 0026

The methods that this RFC adds will not satisfy these rules of [RFC 0026](./0026-service-behavior-rules.md):

- **R8 (error codes): a caller cannot tell a database outage from other server errors.** When the database is down, neither the query service nor the remote storage server answers with `UNAVAILABLE`, the status that tells a caller to retry. `FindSpans` and `Query` will behave as the existing methods do, because this RFC adds no such mapping.
- **R12 (tenants): most readers do not use the tenant.** Only the memory reader and the client of remote storage use it. [RFC 0024](./0024-multi-tenancy.md) owns that work.

---

## Appendix A. Settled edge cases

The rules here bind the implementation as those of section 5 do. The headings follow the subsections of section 5.

### The two methods (section 5.1)

- A span with no value in an `order_by` expression of `FindSpans` must come last in both directions.
- The reader must append to the `order_by` of the caller the same terms as it does today, so that spans with equal values keep one order.
- RFC 0016 reserves `projection`, `group_by`, and `having` in `SpanQueryParameters` (§5.1) for a row-returning RPC that takes the same message (§4.4 and §5.2). This RFC does not use that reservation for `group_by` and `having`.
- The order of `Query` names a column by its alias, and the order of `FindSpans` states the expression. Both order spans by the same values and count them the same way.
- A client of the API sends the request message. Section 5.7 states how the SQL dialect of RFC 0019 compiles to it.

### The request (section 5.2)

Invalid requests. The receiving service must reject:

- two columns with one alias, or an empty `select`;
- an alias in `group_by`, `order_by`, or `having` that no column has;
- a column that breaks a rule of the three forms of a request;
- a `filter` on a column that holds no call of an aggregate function, or a `totals_function` on a key column;
- `AGGREGATE_OVER_KEY_SPANS_IN_RANGE` or `AGGREGATE_OVER_ALL_KEY_SPANS` with an empty `group_by`, because such a request has no key;
- an `order_by` in a request that has an aggregate and no `group_by`, because that request returns one row;
- a `having` in a request that has no `group_by` and no aggregate, because such a request has no groups;
- a `having` that holds a reference to a span field or attribute or a call of an aggregate function;
- a `ColumnReference` anywhere but in `having`, a request of `FindSpans` included.

Keys, order, and pages:

- `pagination` will be the message of `FindSpans`.
- With an empty `order_by`, the reader must return the rows of a request with no `group_by` and no aggregate in the default order of `FindSpans`. It must return the rows of a request with a `group_by` in an order that it chooses and keeps from one page to the next.
- `having` will take only columns, because a span field or attribute has no single value over a group. A client will write an aggregate that SQL accepts in `HAVING`, and that is not selected, as a hidden column.
- A span has no key when the expression of a key column has no value on it, and such a span must be counted in no row.
- The reader must put a row that has no value in an `order_by` column after every row that has one, in both directions.
- In a request with a `group_by`, the reader must order the rows that `order_by` leaves equal by the key columns, ascending, in the order of `group_by`. In a request with none, it must order equal rows as `FindSpans` does.
- The reader must compute the fingerprint of the page token over every field of the request except `pagination` (RFC 0014 §3.2, R11).

Aggregates:

- A client will get the number of traces of a session with `count_distinct`, and the values that `TraceSummary` holds for the root span with `first`.
- `quantile` will take the value and a constant from 0 to 1, as in `quantile(duration, 0.95)`.
- A span on which an operand of an aggregate argument has no value must add nothing to that aggregate. `first` is the exception: it picks its span whether or not the argument has a value on it.
- `count` must return 0 when it reads no span or no value. Every other aggregate function must then return no value.
- In a column that is an arithmetic expression, the column `filter` will apply to each aggregate call of the expression.
- The `filter` of the request cannot state the condition on one column of a trace summary, because it is one condition for the whole request and not for one column.

Arithmetic:

- A request can return a column such as the duration of a trace, order by it, and compare it in `having`.
- The operands must be numbers, timestamps, and durations. The difference of two timestamps is a duration, and a timestamp plus or minus a duration is a timestamp. The receiving service must reject every other mix of a timestamp or a duration with another type.
- The operators are accepted in `select` and in the `order_by` of `FindSpans`, and the receiving service must reject one in a `filter`.

`json_extract`:

- The reference must name an attribute, and the path must be a constant.
- A step of the path is the name of a field of an object (`.finish_reason`, or `['b.c']` for a name with a dot), a position in an array counted from 0 (`[0]`), a position counted from the end (`[-1]` is the last element), or `[*]` for every element. The receiving service must reject any other syntax of JSONPath.
- The receiving service must reject a call without a type in `order_by`, in arithmetic, and as the argument of `sum`, `avg`, `min`, `max`, or `quantile`, and in a `gt`, `lt`, `gte`, or `lte` whose other operand has no type. A column that `order_by` names counts as `order_by`.
- Elsewhere, a call without a type takes the type of the constant that the result is compared with, and `string` when there is no such constant or the constant has no type.
- A `string` result is the text of a string value, and the JSON text of any other value.
- The call has no value on a span when the span lacks the attribute, the attribute is not JSON, the path leads nowhere, or the value cannot be read as the type. A comparison with no value is false, as it is for a missing attribute (RFC 0005 §5.3).
- `json_extract` is accepted in `filter`, the `filter` of a column and of `FindSpans` included, in the `order_by` of `FindSpans`, and in `select`: as a value of a span in a row of a span, a key column, or the argument of an aggregate function, so a request can order and group by it.
- A path with `[*]` yields several values. It is accepted only in a `filter`, where the comparison holds when it holds for one element, and the receiving service must reject it in `select` and in `order_by`.
- A reader must refuse a step of a path that it cannot serve.

Values of attributes, in `select`, `order_by`, a key column, and the reference inside `json_extract`:

- A condition of `filter` does not need one value per span (RFC 0005 §5.1).
- The receiving service must reject an attribute of an event or of a link there, because a span can hold several.
- One key can hold a number on one span and text on another (RFC 0005 §5.4). An ascending order must put numbers first, by value, then booleans, then text, and a descending order must reverse the three.
- In a key column, in `count_distinct`, and in an order, a double whose value is a whole number that an int can hold must be treated as that int, and a key column must return it as an int. The int 1 and the double 1.0 are therefore one group, while 1.5 and the string `"1"` are two others.

### The response (section 5.3)

- M1 will define the values of the `ColumnType` enum.
- Section 5.4 will limit the number of columns, and so the number of values in a row. The size of one value is for ingestion to limit (R3).
- The receiving service must reject `totals` in a request that has an aggregate and no `group_by`, because that request returns one row.
- The reader must return `totals` and `total_rows` in the first message of the response to a request that has no page token, and must leave them out of every later page.
- The key columns of the row `totals` must have no value.
- With a `having`, the totals must cover only the rows that pass it.
- As a result, a count or a sum in the default `totals` will be the sum of the column over all the rows, and an average or a count of distinct values will be computed over the spans and not over the rows.
- The default will not give the mean of a value that belongs to a row. With one session from 10:00 to 10:10 and another from 15:00 to 15:20, the column `sub(max(end_time), min(start_time))` will be 10 and 20 minutes in the rows, and 5 hours 20 minutes in `totals`. A `totals_function` of `"avg"` will give 15 minutes.
- With a `totals_function`, the reader must leave out a row with no value in the column.
- The receiving service must reject a `totals_function` in a request with no `group_by` or without `totals`, and a sum or an average of a column whose values are not numbers or durations.

### Limits (section 5.4)

- The receiving service must decide the exception from the time range from the filter alone:
  - A comparison of the trace ID with a constant, by `eq` or `in`, names trace IDs.
  - An `and` names trace IDs when one of its operands does: `trace_id = a AND service = x` is exempt, because every span that it matches is in trace `a`.
  - An `or` names trace IDs when every one of its operands does: `trace_id = a OR trace_id = b` is exempt, and `trace_id = a OR service = x` is not, because its second operand matches spans of any trace.
  - A `not` names no trace ID.
- A backend finds a trace by its ID without a time range, and a caller that holds a trace ID does not always know when the trace started.
- An exempt request covers every span of the named traces. The receiving service must reject an exempt request that names more trace IDs, counted over the whole filter, than the maximum on the length of a list inside a filter (R2).
- A request with a `group_by` or an aggregate needs a time range even when its filter names trace IDs.
- R2 names the width of the time range, so this RFC requires a maximum on it. An operator who wants none will set a high one.
- M2 will add `request_timeout` to the remote storage server, where no other milestone adds it, and will apply it to `FindSpans` and `Query`.

Query interceptors:

- While an interceptor is configured, the receiving query service must refuse `totals` of `FindSpans` and of `Query`, and an order of `FindSpans` that section 5.1 adds. A count and an order both reveal what a result hook removes. The `order_by` of `Query` is accepted, because `OnRowQuery` sees it and can reject it.
- Where the query service computes the rows, it must run `OnSpanQuery` or `OnTraceQuery`, must pass the loaded spans and traces through `OnSpanResult` or `OnTraceResult` before it computes, and the rows through `OnRowResult`.

### The storage API and backends that cannot aggregate (section 5.5)

Capabilities and levels:

- The query service must refuse a search by trace ID with no time range for a reader that does not declare it, so that a storage plugin never receives an empty range that it would read as a range with no spans.
- `FoundTraceID` also holds a start and an end time, as hints that a reader may leave empty, and the memory reader leaves them empty. The level "trace IDs" therefore does not include them as columns.
- The query service will prepare the filter for a reader of the level "trace IDs" as it does for `FindTraceIDs` today: it will rewrite the filter into the fields that the reader supports, or will refuse the request.
- A row with `AGGREGATE_OVER_ALL_KEY_SPANS` covers the spans that a trace summary covers, so M3 can build the level "aggregate trace rows" on the code that backs `FindTraceSummaries` of a reader.
- In a request for aggregate trace rows, the hidden column of the latest start time (section 5.5.1) must be computed over the matching spans, whatever `aggregate_over` is, so that traces keep the order of the trace-ID search.
- A reader of the level "any aggregates" reads from the backend only the columns that the request names.
- The trace-ID search is the second example of section 5.1. The page token of a reader for it is a position in the order of RFC 0014 §3.3, which is why a reader that returns a token must use that order. Section 7 states the order of each reader today.
- The request for the services of each trace has the trace ID and the service as its key.

Rows of spans that the query service computes from `FindSpans`:

- It must refuse a column that has arithmetic or `json_extract`.
- It must refuse an `order_by` on a column that `FindSpans` of the reader cannot order by.
- It must refuse the request when the reader does not serve `FindSpans`.
- For `totals`, it must take `total_rows` from `FindSpans` when the reader declares totals, and must refuse the request otherwise. To count the spans itself, the query service would have to read every page of the search, with every matching span in full, and nothing would limit their number except the time range.
- The page token of `FindSpans` does not cover `select`, so the query service must add a fingerprint of the request to that token and must reject a token whose fingerprint differs (R11).

Aggregate trace rows that the query service computes from `GetTraces`:

- M3 of RFC 0025 will pass the limit `max_spans_per_trace` to the reader, as `MaxSpansPerTrace`.
- With `AGGREGATE_OVER_KEY_SPANS_IN_RANGE`, it must leave out of the aggregates a loaded span that started outside the time range of the request.
- With either value, when the limit stopped the loading of a trace, a row can be missing: the row of a service whose spans were not loaded, or the row of a trace with no loaded span in the time range. In both cases the query service must set `truncated` (R6): for every trace that the limit stopped in the request for services, and for a trace that gets no row in the other requests.
- It must fail the request when it cannot load a trace of the page, and must not return the page without the row of that trace. The error must name the trace, which is how R7 has a missing part named. A trace that `GetTraces` does not find must get no row and must not fail the request.
- It must refuse a `having`, `totals`, and any `order_by` but that of the trace-ID search. It computes the rows of one page of trace IDs at a time, so it can neither drop rows by a condition, nor order rows across pages, nor compute a value over all pages. The rows must come in the order of the reader's page of trace IDs. That `order_by` orders the traces by their latest matching span.
- It must refuse every other column, arithmetic and `json_extract` included, so that the query service does not become a second evaluator of the expression language.
- It must serve the request whose key is the trace ID and the service and whose `filter` is a list of trace IDs and no other condition (section 5.6). It will load those traces and count the services from the loaded spans. It must return the rows ordered by trace ID and then by service, and its page token must hold the trace ID and the service of the last row and a fingerprint of the request, `pagination` excepted, so that a page can end between two services of one trace.
- It must add a fingerprint of the request, `pagination` excepted, to the page token of the reader, and must reject a token whose fingerprint differs, because the reader sees only the search for trace IDs (R11).

### Rows computed when spans are written (section 5.5)

No milestone builds this. A later RFC can add it for each backend that needs it, because the record, its update on a late span, and its retention are storage design. The Elasticsearch/OpenSearch reader is the first candidate, since such records would also give it pages of rows in the order of an aggregate (section 7).

- A backend that cannot aggregate when a query runs can still serve rows. Its writer will keep one record per key and will update the aggregates of that record with each span that it stores, as the per-trace document of RFC 0014 §11 would for a trace.
- Its reader will serve an entity search in two steps: it will run `filter` over the spans to find the keys, and will read the row of each key from the records. `having` and `order_by` will run over the records and will need no span.
- Such a backend differs from one that aggregates at query time in the two ways below. None of the three levels describes it, so the RFC that adds such a reader must add a capability that states each difference.
  - The key, the aggregates, and the `filter` of each aggregate are fixed when the spans are written, so the configuration of the backend defines them. The reader must refuse a key or an aggregate that it has no record for.
  - A record covers every span of the entity, so `aggregate_over` must be `AGGREGATE_OVER_ALL_KEY_SPANS` only.
- That RFC must also state how the reader selects the entities that have a matching span in the time range, also when the request has no `filter` (RFC 0027 §3.5).
- The configuration of the writer of such a backend therefore holds the definition of an entity, which section 5.8 leaves out of the API. The definition stays out of the request: a client still sends the key and the aggregates as expressions.

### The existing search methods (section 5.6)

- RFC 0027 §3.4 is met today by `FindTraceSummaries` in the query service, and in the Elasticsearch/OpenSearch reader within `max_trace_duration` of the time range.
- The UI and the MCP tools call `FindTraceSummaries` today, and M6 will move them to `Query`.
- In RFC 0025 §3.7, the handlers of `FindTraces` call `FindTraceIDs`. With this RFC they will call `Query`.
- In the second request for a summary, the number of trace IDs is at most the page size of the first request, and section 5.4 sets a maximum on the length of a list in a filter. For a reader that declares "trace IDs", the query service serves both requests itself (section 5.5).
- RFC 0025 §3.5 adds a `truncated` field to a trace summary. The query service must set it in each of these cases:
  - The query service filled the summary from a row with the incomplete-aggregates mark.
  - The response to the second request has `truncated` set. The query service cannot tell which traces lack a service, so it must set the field on every summary of the page.
  - The trace has a span outside the time range of the second request, because the maximum on the width cut that range. A service whose spans all start outside the range is then missing from `services`.

### SQL (section 5.7)

- The compiler of today builds a projection for `FindSpans` from a list of columns, and the query service refuses the request. With this RFC the result is a table with one row per span.
- RFC 0019 maps `SELECT DISTINCT trace_id` to `FindTraceIDs`. The MCP tools are the only callers of the compiler today, and the tool `find_traces` answers this statement with `FindTraceSummaries`.
- RFC 0019 refuses `GROUP BY` and aggregates.
- RFC 0019 §4.1 defines the relation `traces` and its columns. Each column is a name for an aggregate, and the compiler will replace the name with the expression. The column `duration` is the difference of two aggregates, `sub(max(end_time), min(start_time))`. `SELECT *` on `traces` stands for every column of `traces`.
- The compiler of today accepts only `SELECT *` on `traces` and maps it to `FindTraces`, and the MCP tool `find_traces` answers it with `FindTraceSummaries`.
- The nested statement is standard SQL, and the compiler of today parses it for `traces`.
- A relation without the nesting, `FROM traces WHERE` followed by conditions on spans, would be ambiguous, because `start_time`, `duration`, and `trace_id` are columns of both `spans` and `traces`.

---

## Appendix B. Not tested

These claims about other systems rest on their documentation. No test backs them, because no code for them exists yet.

- ClickHouse: the array positions of the `JSONExtract` functions count from 1, and from -1 at the end (M3).
- ClickHouse: no index serves an order by an attribute or by a value inside JSON (section 7).
- Elasticsearch and OpenSearch: `search_after` with field collapse requires the sort and the collapse to use one field (section 7).
- Elasticsearch and OpenSearch: whether field collapse can page a key other than the trace ID in the order of its latest span (section 7).
