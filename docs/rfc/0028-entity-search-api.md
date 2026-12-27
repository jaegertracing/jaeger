# RFC 0028: Search over Spans, Traces, Sessions and Other Entities

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-22
- **Last Updated:** 2026-12-22
- **Related:** [RFC 0005 (Structured Query Filters)](./0005-structured-query-filters.md), [RFC 0011 (Trace Summary API)](./0011-trace-summary-api.md), [RFC 0014 (Search Result Pagination)](./0014-search-result-pagination.md), [RFC 0016 (Span Search)](./0016-span-search.md), [RFC 0019 (SQL Query Surface)](./0019-sql-query-surface.md), [RFC 0024 (Multi-Tenancy)](./0024-multi-tenancy.md), RFC 0025 (Limits on Query Responses, [#10644](https://github.com/jaegertracing/jaeger/pull/10644)), [RFC 0026 (Behavioral Rules for Jaeger Services)](./0026-service-behavior-rules.md), [RFC 0027 (The Meaning of a Time Range in a Query)](./0027-time-range-semantics.md)

---

## Abstract

Jaeger searches for spans and for traces, and it has to search for further kinds of entity: a GenAI session, a turn of a session, and the result of a `SELECT` statement with aggregates. RFC 0026 states the rules that a service is held to at its limits. This RFC states the objectives of the search API and the principles that follow from those rules, compares the shapes that the API can take, and proposes one.

The proposed API searches with `FindSpans`, which returns spans, and with `Query`, the row-returning RPC that RFC 0016 leaves for later. The request of `Query` has the clauses of a `SELECT` statement over spans. A caller groups the spans by a key and lists the aggregates that it wants for each value of the key. With the trace ID as the key, a row describes a trace. With the attribute that names a conversation as the key and, for example, a sum of tokens, a row describes a session. `FindTraceSummaries`, `FindTraceIDs` and `FindTraces` are deprecated and served on top of the two methods until they are removed.

---

## 1. Motivation

"The storage API" in this RFC is the Go interface `tracestore.Reader` together with the remote storage API (`jaeger.storage.v2`), which serves that interface over gRPC. A "backend" is a database that stores spans, such as ClickHouse. A "reader" is the implementation of `tracestore.Reader` for one backend.

A search in API v3 returns one of three things: whole traces (`FindTraces`), one summary per trace (`FindTraceSummaries`), or spans (`FindSpans`). The storage API has these three methods and a fourth, `FindTraceIDs`, which returns the IDs of the matching traces. Each method has its own request checks, and each method of API v3 has its own HTTP route.

Three requirements do not fit this set:

- **`FindTraces` is on its way out.** Its response has no field for a page token, and one response holds every span of every matching trace. A search for trace IDs followed by a request for the traces returns the same spans. RFC 0025 removes the method from the storage API and from the query service.
- **A caller wants to state how much detail a trace search returns.** A caller that needs only the IDs of the matching traces has no method for that in API v3. The storage API has three methods for one trace search: `FindTraceIDs`, `FindTraceSummaries` and `FindTraces`.
- **New kinds of entity are coming.** A GenAI application records a session, which holds many traces, and a turn, which is one exchange inside a session. An evaluation UI asks for a `SELECT` over spans with aggregates ([RFC 0019](./0019-sql-query-surface.md)). A method per kind of entity repeats the request checks, the capability that a reader declares, the route and the MCP tool each time.

RFC 0026 is the standard that a new or changed method is reviewed against. It makes no claim about the methods that exist. Its section 7 lists the deviations that are known, and that list is incomplete until its milestone M2. Appendix A compares the search and storage methods with its rules.

### 1.1 Objectives

- **O1.** Every search method that this RFC adds satisfies the rules of RFC 0026 on limits, results, error codes, page tokens and tenants (R1, R2, R4 to R8, R11, R12), except where section 8 names a rule that a method does not satisfy. A change that implements such a departure must record it in the inventory of RFC 0026 §7, as RFC 0026 §4 requires.
- **O2.** One method serves a trace search at each level of detail. The caller lists the values that it wants for each trace, and a list of trace IDs is the request whose response holds only the trace ID.
- **O3.** A search for a new kind of entity needs no new RPC, no new method of the storage API, no new HTTP route and no new MCP tool.
- **O4.** A SQL statement of RFC 0019 compiles to the same methods, aggregates and `GROUP BY` included.
- **O5.** No method returns the spans of an entity, as `FindTraces` does.
- **O6.** The API has a small set of primary search methods. Every other search method is deprecated and served on top of the primary ones. Section 5.6 states one exception, for `FindTraceSummaries` of a reader.

---

## 2. Principles

Each principle names the rule of RFC 0026 that it follows from. Section 5 holds the design to them.

1. **A result item has a bounded size.** A search returns spans or rows. It must not return the spans of an entity: a trace has no maximum number of spans, and a session has no maximum number of traces. A caller that needs the spans asks for them in a second request, in pages or in a stream of bounded messages. (R1, R4)
2. **The response is a message that Jaeger defines.** It holds the items, the next page token, and a statement that a result was cut. A stream of OTLP `TracesData` has no field for the last two. (R1, R6)
3. **The limits are on the work, not only on the response.** A page size limits what a response holds. An aggregate reads every matching span of its time range to return ten rows, so the width of the time range has a maximum and the request has a time limit. (R2, R5)
4. **The RPC decides the type of the response.** A field of the request selects which values an item holds. It never selects a different message. [RFC 0011](./0011-trace-summary-api.md) decided against a `summary=true` flag on `FindTraces` (its alternative A), and [RFC 0016](./0016-span-search.md) §4.4 decided against a `oneof` result that the request chooses, both for this reason.
5. **A kind of entity is a key and a set of aggregates.** The result of an entity search is one row per value of the key, and not the spans. A new kind of entity is a new key and new aggregates in a request, and not a new method. Section 3 defines the model.
6. **The primitive comes first.** The request states the key and the aggregates as expressions. A name for a kind of entity, a name for one of its values, and a preset list of values are each a shorthand for such a request. The design adds none of them (section 5.8).
7. **A row is computed by the backend where it can be.** A backend computes a row when the query runs, or when the spans are written. Where the query service computes it, the query service reads at most a configured number of spans for each row and marks a row that it computed from a part of the spans. (R4, R6)
8. **A request message fits its result.** `FindSpans` returns spans and `Query` returns rows, so each has a request of its own. The two share the parts that describe the spans to read: the time range, the filter and the pagination. The maxima of R2 on those parts are enforced by one function.

---

## 3. An entity is a row of aggregates

Jaeger stores spans, and no record of a trace, a session or a turn. The spans of one entity share a key. An entity search does not return those spans, which is what `FindSpans` does. It returns one row for the entity, and the row holds the key and aggregates that are computed over the spans. A row with the trace ID as the key holds the values of a trace summary, over the spans of the time range (section 5.6).

A kind of entity is therefore defined by two things: its key, and the aggregates of its row. Each kind has its own aggregates:

| Kind of entity | Key | Aggregates of the row |
|---|---|---|
| Trace | The trace ID. | The fields of `TraceSummary`: the earliest start and the latest end time, the number of spans and of spans with an error, the name and the service of the root span, the services. |
| Session | An attribute that names the conversation. The OpenTelemetry attribute registry defines `session.id` and `gen_ai.conversation.id`. | For example the start and the end time, the number of traces, and the sum of `gen_ai.usage.input_tokens` and of `gen_ai.usage.output_tokens`. |
| Turn | The key of the session together with an attribute that names the turn in the instrumentation of the deployment. | For example the start time, the duration, the number of model calls and of tool calls, and the same sums of tokens. |

A search for an entity runs in two phases. The first phase finds the spans that match the filter and takes the key of each. The second phase returns one row per key, and computes each aggregate over every span of the time range that has that key ([RFC 0027](./0027-time-range-semantics.md) §3.5).

For example, a trace has 100 spans, all of which start in the time range, and the filter matches 3 of them. The search returns one row for the trace, and its span count is 100.

Two things follow.

- **A list of trace IDs is the same row with the key alone.** The level of detail that a caller asks for is a list of aggregates, and it never includes the spans (principle 1).
- **A search for an entity is not the `GROUP BY` of SQL.** A `GROUP BY` over spans computes each aggregate over the matching spans only, and returns a span count of 3 in the example. An entity search and a `GROUP BY` both return rows, so one method serves both, and its request states which spans the aggregates cover (section 5.2).

---

## 4. Options

The search API can take four shapes.

- **A method per entity and per level of detail.** This is the shape of today: `FindTraceIDs`, `FindTraceSummaries` and `FindSpans`, to which `FindSessions`, `FindTurns` and the row-returning RPC of RFC 0016 would be added.
- **A typed method per entity, with a view.** `FindTraceSummaries` would take a view, which is a preset list of fields, and its ID view would replace `FindTraceIDs`. `FindSessions` and `FindTurns` would each return a summary message of their own, with a view. The row-returning RPC would be added for the aggregates of SQL.
- **`FindSpans` and one method for rows.** `FindSpans` returns spans. One row-returning RPC returns rows, for every key and for the aggregates of SQL. Every other search method is deprecated and served on top of these two.
- **One `Search` method.** The request would name the entity and the level of detail, and the response would hold a `oneof` of spans, summaries and rows.

| Criterion | A method per entity and per level of detail | A typed method per entity, with a view | `FindSpans` and one method for rows | One `Search` method |
|---|:-:|:-:|:-:|:-:|
| The RPC decides the type of the response (principle 4) | 🟢 | 🟢 | 🟢 | ❌ |
| Trace IDs need no method of their own (O2) | ❌ | 🟢 | 🟢 | 🟢 |
| A new entity needs no new RPC, storage method, route and MCP tool (O3) | ❌ | ❌ | 🟢 | 🟢 |
| An entity can have aggregates that differ by deployment¹ | ❌ | ❌ | 🟢 | 🟢 |
| Serves `SELECT` with aggregates (O4) | 🟨² | 🟨² | 🟢 | 🟢 |
| The maxima of R2 are stated in few places (principle 8) | ❌ | 🟨³ | 🟢 | 🟢 |
| The existing clients need no new decoder | 🟢 | 🟢 | 🟨⁴ | ❌ |
| Little work before the first use | 🟢 | 🟢 | ❌⁵ | ❌⁵ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The attribute that names a session differs between instrumentations, and the values that a GenAI deployment computes for a session, such as tokens, cost and scores, are not a closed set. A typed summary message fixes both in the IDL.
- ² The row-returning RPC is still needed, beside the typed methods.
- ³ Each typed method has its own request message, but one view replaces the methods per level of detail.
- ⁴ The UI and the MCP tools decode `TraceSummary` today. The deprecated methods keep answering until those clients decode rows.
- ⁵ A row needs an encoding of a typed value and the metadata of a column, and neither exists.

This RFC recommends **`FindSpans` and one method for rows**. Two criteria decide against the two shapes with a method per entity: "a new entity needs no new RPC" and "an entity can have aggregates that differ by deployment". A session has no fixed message, and each typed method repeats the request checks, the capability, the route and the tool. The criterion on the type of the response decides against one `Search` method. RFC 0011 and RFC 0016 §4.4 each decided against a response whose type the request selects.

The recommended shape accepts three costs. Nothing new is served until the row result is built. `FindTraceSummaries`, which RFC 0011 delivered and the UI calls, is deprecated, and the UI and the MCP tools have to move to rows. The query service needs code that computes aggregates from spans, for a backend that cannot (section 5.5). The two criteria that the recommended shape loses are costs of the migration, which end when the clients have moved. The criteria that the other shapes lose are properties of the API, which stay.

### 4.1 One or two search methods in the storage API

API v3 returns spans as OTLP, so it keeps two methods. `tracestore.Reader` and the remote storage API are internal to a deployment and its storage plugins, and they could have `Query` alone. A whole span would then be a column of a row.

A single method is possible although the clauses of `Query` refer to the columns of `select`, because the translation is needed in one direction only. The query service can write every `FindSpans` request as a `QueryRequest`: it selects the span, adds one hidden column for each term of `order_by`, and names those columns in the `order_by` of the new request. The time range, the `filter`, the pagination and `totals` are copied. "The slowest spans first" becomes:

```
select:   span AS span, duration AS o1 (hidden)
order_by: o1 desc
```

The expression language has no term for a whole span, and a value of `Row` is an `AnyValue`, which has no type for a span with its resource and instrumentation scope. This shape adds both.

The options are:

- **Two methods, each with its own order.** `FindSpans` keeps the four order fields of RFC 0016 and has no count.
- **Two methods with the same order and count.** `FindSpans` returns spans, and takes the changes of section 5.1.
- **One method.** The storage API has `Query` only, and the query service turns its rows of spans back into OTLP.

| Criterion | Two methods, each with its own order | Two methods with the same order and count | One method |
|---|:-:|:-:|:-:|
| Whole spans can be ordered by any value and counted | ❌ | 🟢 | 🟢 |
| Order, count, paging and their checks are defined once | ❌ | 🟨¹ | 🟢 |
| A reader has one search method to implement | ❌ | ❌ | 🟨² |
| Needs no new expression term and no new type of value in a row | 🟢 | 🟢 | ❌ |
| A response can send spans that share a resource with one copy of it | 🟢 | 🟢 | 🟨³ |
| The readers and storage plugins that serve `FindSpans` need no change to keep working | 🟢 | 🟢 | ❌⁴ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The rules are the same, and each of the two methods states its order in its own message.
- ² The method is one, but a reader still returns two kinds of result: whole spans, and rows of values.
- ³ A row holds one span with its resource and its instrumentation scope. A `FindSpans` response may group adjacent spans under one copy of both (RFC 0016 §6.4), which the memory reader does not do today.
- ⁴ Each has to move to `Query`. The move can be staged as the removal of `FindTraceIDs` is (M7).

This RFC recommends **two methods with the same order and count**. It gives what a caller can see of a single method, which is one set of rules for order and count. A single method would in addition remove one method signature, while a reader would still build both kinds of result, and it would need a new type of value for a span.

### 4.2 Loading traces by ID

A load of traces by ID is a lookup and not a search. `tracestore.Reader` and the remote storage API have `GetTraces`, which takes several trace IDs, and API v3 has `GetTrace`, which takes one. [RFC 0025](https://github.com/jaegertracing/jaeger/pull/10644) limits the number of spans that each load returns for one trace, at a maximum that the operator configures, and reports which traces the limit cut. A load of several traces therefore needs a method that applies the limit to each trace.

The options are:

- **`GetTraces` at every layer.** RFC 0025 §3.5 and §3.7 define this option. API v3 gains `GetTraces` with the shape of the storage call, and `GetTrace` is deprecated. The remote storage API gains `GetTracesChunked`, because the response of its `GetTraces` cannot say that a trace was cut. A chunk of a response holds spans of one trace and says whether that trace was cut. The response is one stream of bounded messages and has no page token.
- **`FindSpans` with a limit per trace.** `FindSpans` replaces `GetTraces` in API v3 and in the storage API. A caller filters by trace IDs and orders by trace ID and then start time. The reader keeps the first spans of each trace up to the limit, and applies the page after that cut. A reader that can do both in one query needs no count per trace in the page token. The response gains the list of the IDs of the cut traces.
- **`FindSpans` in the storage API only.** API v3 and the query service gain `GetTraces` as in the first option. `tracestore.Reader` and the remote storage API lose `GetTraces`, and the query service serves a load with `FindSpans`. The limit is an optional field of the storage request, which the query service sets on every load of traces by ID, the loads for trace summaries included. A search and an archive leave it empty, so they are not cut. The response of the reader lists the cut traces.
- **One `GetTrace` call per trace.** API v3 gains no call, and the storage API keeps `GetTraces`.

For example, trace A has 25 spans and trace B has 15, the limit is 20, and the page size is 10. With `FindSpans`, the first two pages hold 20 spans of A, the second names A as cut, and the next two pages hold B.

| Criterion | `GetTraces` at every layer | `FindSpans` in the storage API only | `FindSpans` at every layer | One `GetTrace` call per trace |
|---|:-:|:-:|:-:|:-:|
| Every reader that loads traces today can load them with no new code | 🟢 | ❌¹ | ❌¹ | 🟢 |
| Several traces are loaded by one request | 🟢 | 🟨² | 🟨² | ❌ |
| The spans above the limit can still be loaded, and a trace can be archived whole | 🟨³ | 🟢¹ | ❌⁴ | 🟨³ |
| The query service adjusts the traces, for clock skew and duplicate spans | 🟢 | 🟢⁵ | ❌⁶ | 🟢 |
| Each trace can carry its own time hint | 🟢 | ❌⁷ | 🟨⁸ | 🟢 |
| The limit per trace applies to loads and to no search | 🟢 | 🟢 | ❌⁹ | 🟢 |
| The limit per trace can be applied on every backend that loads traces | 🟢 | 🟨¹⁰ | 🟨¹⁰ | 🟢 |
| The storage API has one method that returns the spans of named traces and of a search | ❌ | 🟢 | 🟢 | ❌ |
| The public API and the storage API have the same shape | 🟢 | ❌ | 🟢 | 🟨¹¹ |
| The spans that a cut trace keeps are defined | 🟨¹² | 🟢 | 🟢 | 🟨¹² |
| Needs no new public call or field | ❌ | ❌ | 🟨¹³ | 🟨¹⁴ |

🟢 good, 🟨 partial, ❌ poor.

- ¹ The Cassandra reader, the adapter for readers of the v1 storage API, and a storage plugin that serves `GetTraces` only have no `FindSpans`. Each must serve at least a filter on trace IDs, with the order, the limit per trace and page tokens. A page holds at most 10,000 spans, so without page tokens a longer trace cannot be loaded or archived whole. A reader also needs a capability that says it serves this filter and no other span search. The code that backs `GetTraces` of a reader is where that starts.
- ² A load larger than one page takes several requests, and each request cuts the traces again. 100 traces of 10,000 spans take 100 requests at a page size of 10,000.
- ³ On a backend without span search, the spans above the limit cannot be requested (RFC 0025 §3.1).
- ⁴ RFC 0025 §3.1 and §3.4 use `FindSpans`, filtered on one trace ID, to load the spans above the limit and to archive a trace.
- ⁵ The order by trace ID keeps the spans of one trace together, so the query service holds one trace at a time.
- ⁶ `FindSpans` returns spans as stored (RFC 0016 §7), so this option needs a new path that collects each trace from its pages and adjusts it.
- ⁷ A time hint guides a lookup, and both of its instants can be the start of a span (RFC 0027 §3.8). The time range of a search filters spans and excludes its end. A query service that passes a hint as a range can drop spans without marking the trace as cut, and traces with different hints take one request each.
- ⁸ A request by trace ID needs no time range (RFC 0027 §3.7), so it can omit the range and give up the hints.
- ⁹ A search for the spans with an error in one trace would be cut too, unless the reader applies the limit according to the shape of the filter.
- ¹⁰ The Elasticsearch/OpenSearch reader has the engine sort and cut each page with `search_after`, and no step limits the spans of each trace before the page. It would have to load one trace at a time and keep the count of that trace in the page token. Keeping the earliest spans also makes the Cassandra reader read the whole trace, which it stores by span ID.
- ¹¹ The storage API takes several trace IDs, and API v3 takes one.
- ¹² The reader keeps whichever spans it reads first. The method could require the earliest spans, as the `FindSpans` options do.
- ¹³ `FindSpansResponse` gains the list of the cut traces.
- ¹⁴ `GetTrace` has no field that says that a trace was cut. The query service reports it today with a warning on a span, and RFC 0025 keeps that warning on `GetTrace`.

This RFC recommends **`GetTraces` at every layer**, which confirms the design of RFC 0025. With `FindSpans` at every layer, a limit that protects a load would cut searches, and no call would be left that reads past the limit. `FindSpans` in the storage API only avoids both, and it is the closer choice: it removes one method from every reader. It is also the better option for archiving and for loading past the limit. Its cost is that `FindSpans` takes over everything that loading needs, which is a limit per trace and a list of the cut traces, that every reader and storage plugin must then serve `FindSpans` for trace IDs with page tokens, and that the time hint of each trace is lost or costs a request per trace. The request would be `GetTraces` under the name of `FindSpans`, with a page on top. One call per trace gives a client no way to load a page of traces in one request. The recommended option adds a public call, which RFC 0025 delivers. It is a lookup by ID and not a search method, so objectives O3 and O6 still hold.

---

## 5. Design

### 5.1 The two methods

```proto
service QueryService {
  // Exists (RFC 0016). Returns the spans that match.
  rpc FindSpans(FindSpansRequest) returns (stream FindSpansResponse);

  // New. Returns rows. A row is computed from one matching span, or from
  // a group of spans when the request has a GROUP BY or an aggregate.
  rpc Query(QueryRequest) returns (stream QueryResponse);
}

// The request has the clauses of a SELECT statement over spans.
message QueryRequest {
  // The time range of the spans that the query covers, as RFC 0027 defines it:
  // start_time_min <= start_time of the span < start_time_max.
  google.protobuf.Timestamp start_time_min = 1;
  google.protobuf.Timestamp start_time_max = 2;

  // WHERE: a condition on a span, in the expression language of FindSpans.
  jaeger.expression.v1.Call filter = 3;

  // SELECT: the columns of a row, in the order of the response.
  repeated Column select = 4;

  // GROUP BY: the columns to group the spans by. Each entry is the alias of
  // an entry of `select`, and no other value is accepted. These columns are
  // "the key": one row is returned for each distinct value of them.
  repeated string group_by = 5;

  // HAVING: a condition on a row, evaluated after the spans are grouped.
  // It compares entries of `select`, each named by a ColumnReference, with
  // constants and with each other. It must not refer to a span field or
  // attribute; a condition on a span belongs in filter.
  jaeger.expression.v1.Call having = 6;

  // ORDER BY: the order of the rows.
  repeated RowSortOrder order_by = 7;

  // The spans that an aggregate covers.
  AggregateOver aggregate_over = 8;

  Pagination pagination = 9; // the message of FindSpans

  // Asks for the number of rows of the whole result and, in a request with a
  // group_by, for one more row, the totals (section 5.3). Accepted only in a
  // request with a group_by, or with neither a group_by nor an aggregate.
  bool totals = 10;
}

message Column {
  jaeger.expression.v1.Expression expression = 1;

  // The name of the column. group_by, having and order_by refer to the
  // column by it, and the response names the column with it.
  string alias = 2;

  // A hidden column is left out of the response. It exists for group_by,
  // having or order_by to refer to.
  bool hidden = 3;

  // FILTER (WHERE …): each aggregate of this column reads only the spans
  // that satisfy this condition. Accepted only on a column that is not part
  // of the key.
  jaeger.expression.v1.Call filter = 4;

  // How the totals row combines the values that the rows have in this column:
  // "sum", "avg", "min" or "max". When empty, the totals row computes the
  // column over the spans of all the rows.
  string totals_function = 5;
}

message RowSortOrder {
  string column = 1;    // the alias of an entry of `select`
  string direction = 2; // "asc" or "desc"; an empty value means "asc"
}

// A new term of jaeger.expression.v1.Expression, next to attr, field, nested,
// scalar, list and call:
//   ColumnReference column = 7;
// It stands for the value of the entry of `select` that has this alias.
// It is accepted only in having.
message ColumnReference {
  string alias = 1;
}

enum AggregateOver {
  // The same as AGGREGATE_OVER_MATCHING_SPANS.
  AGGREGATE_OVER_UNSPECIFIED = 0;

  // The spans that match the filter.
  AGGREGATE_OVER_MATCHING_SPANS = 1;

  // Every span that has the key of a matching span, matched or not.
  AGGREGATE_OVER_ALL_SPANS_WITH_KEY = 2;
}

message QueryResponse {
  repeated ColumnInfo columns = 1; // in the first message of the stream
  repeated Row rows = 2;
  string next_page_token = 3;
  bool truncated = 4;

  // Set in the first message of the stream when the request asks for totals
  // and has no page token, and has a group_by. The key columns of `totals`
  // have no value.
  Row totals = 5;
  // The number of rows of the result, over all its pages. Set together with
  // `totals`, or alone when the request has no group_by, in the first message only.
  uint64 total_rows = 6;
}

message ColumnInfo {
  string name = 1;
  ColumnType type = 2;
}

message Row {
  repeated opentelemetry.proto.common.v1.AnyValue values = 1; // in the order of columns
  bool partial = 2; // computed from a part of the spans (section 5.5)
}

// New fields of the messages of FindSpans. M1 assigns their numbers.
//   FindSpansRequest:  bool totals
//   FindSpansResponse: uint64 total_rows, the number of matching spans, set
//                      in the first message of the first page only
```

`FindSpans` changes in four ways. The first two let it order and count spans as `Query` orders and counts rows of spans:

- **Order.** The `order_by` of `FindSpans` (RFC 0016 §6.2) holds expressions, and RFC 0016 §6.3 accepts four span fields. It now accepts every expression that `select` accepts in a row of one span: a field, an attribute, arithmetic over values of the span, and `json_extract` without `[*]`. A span with no value comes last in both directions. The reader appends the same terms after those of the caller as today, so spans with equal values keep one order.
- **Count.** A request with `totals` gets `total_rows`.
- **Time range.** A search for named trace IDs needs none (section 5.4).
- **Limits.** A time range or an `order_by` above its maximum is rejected (section 5.4). A search over a wide time range that works today therefore fails when it is wider than the configured maximum.

A search for "the 20 spans with the most input tokens, with all their attributes, and the number of spans that matched" is then one request of `FindSpans`.

`Query` has a request message of its own and does not extend `SpanQueryParameters`, the request of `FindSpans`. `FindSpans` returns spans in OTLP and `Query` returns rows, so the two requests differ in the clauses that describe a row: the columns, the key and the condition on a row. They share what describes the spans to read: the time range, the `filter` and its expression language, and the `Pagination` message. They order spans by the same values and count them the same way. The order of `Query` names a column by its alias, and the order of `FindSpans` states the expression. RFC 0016 reserves `projection`, `group_by` and `having` in `SpanQueryParameters` (§5.1) for a row-returning RPC that takes the same message (§4.4 and §5.2). This RFC does not use that reservation for `group_by` and `having`. RFC 0016 §5.2 also reserves a `projection` of plain references for `FindSpans`, which would return spans with fewer fields. No code serves it, and this RFC leaves that reservation as it is: a caller that wants a few values of each span asks `Query` for rows.

[RFC 0027](./0027-time-range-semantics.md) defines the time range, and this RFC adds no rule to it. Its §3.2 states the bounds, and its §3.5 states which spans a `Query` request covers, for both values of `aggregate_over`. This RFC states two exceptions: a row that a backend computed at ingestion (section 5.5), and a search for named trace IDs that has no time range (section 5.4).

The same method with the same messages is added to `tracestore.Reader` and to the remote storage API.

Five requests show what the method serves. Each expression is written as in SQL for brevity, and `expression AS alias` is one `Column`. A client of the API sends the request message, and section 5.7 states how the SQL dialect of RFC 0019 compiles to it.

| The caller wants | Request |
|---|---|
| The name and the duration of each span of service `checkout` with an error, as a table | `select`: `name AS name`, `duration AS duration`. `filter`: service is `checkout` and status is error. |
| The IDs of the traces that have a span of service `checkout` with an error, the latest first | `select`: `trace_id AS trace_id`, and `max(start_time) AS latest` as a hidden column. `group_by`: `trace_id`. `filter`: service is `checkout` and status is error. `order_by`: `latest`, `desc`. |
| A summary of each of those traces | `select`: `trace_id AS trace_id`, `min(start_time) AS start`, `max(end_time) AS end`, `count() AS spans`, and `count() AS errors` with the column `filter` "status is error". `group_by`: `trace_id`. The same `filter`. `aggregate_over`: `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`. |
| The sessions that called the model `m1`, with their tokens, the largest first | `select`: `attributes['gen_ai.conversation.id'] AS session`, `min(start_time) AS start`, `sum(attributes['gen_ai.usage.input_tokens']) AS input`. `group_by`: `session`. `filter`: `attributes['gen_ai.request.model']` is `m1`. `order_by`: `input`, `desc`. `aggregate_over`: `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`. |
| The number of spans with an error, by service | `select`: `service AS service`, `count() AS errors`. `group_by`: `service`. `filter`: status is error. `aggregate_over`: `AGGREGATE_OVER_MATCHING_SPANS`. |

### 5.2 The request

The comments of section 5.1 state what each field holds. This section gives the reasons and the rules that the comments leave out. Three terms are used from here on:

- "The receiving service" is the service that receives the request, which is the query service or the remote storage server.
- A service "rejects" a request that is invalid, with `InvalidArgument`.
- A service, a reader or the SQL compiler "refuses" a request that is valid and that it cannot serve, with `Unimplemented`.

The fields of the request follow these rules:

- **Columns.** `group_by`, `having` and `order_by` refer to a column by its alias and by nothing else. The receiving service therefore never has to decide whether two expressions are equal. It must reject a request in which two columns have one alias, and a request with an empty `select`.
- **Hidden columns.** "The ten sessions with the most tokens, IDs only" has the sum of tokens as a hidden column that `order_by` names.
- **What a row is.** A request has one of three forms, as a `SELECT` statement does:
  - *No `group_by` and no aggregate.* The method returns one row for each span that matches the filter, and each column is computed on that span. This is the search of `FindSpans` with a table as the result.
  - *A `group_by`.* The columns that `group_by` names are the key. The method returns one row for each distinct value of the key. The expression of a key column is computed on one span and must not hold a call of an aggregate function. The expression of every other column must be an "aggregate expression": a call of an aggregate function, or an arithmetic expression over such calls and constants.
  - *An aggregate and no `group_by`.* Every column must be an aggregate expression, and the method returns one row over all the spans that match, as `SELECT count(*) FROM spans` does.
- **Arithmetic.** The expression language gains four operators as `op` values of a call: `add`, `sub`, `mul` and `div`. The duration of a trace is `sub(max(end_time), min(start_time))`. A request can return that column, order by it, and compare it in `having`, which gives "the slowest traces first". The operands are numbers, timestamps and durations. The difference of two timestamps is a duration, a timestamp plus or minus a duration is a timestamp, and the receiving service must reject every other mix of a timestamp or a duration with another type. The operators are accepted in `select` and in the `order_by` of `FindSpans`, and the receiving service must reject one in a `filter`. A reader declares whether it serves arithmetic, and must refuse a request that has it when it does not.
- **Values inside JSON.** Some attributes hold a JSON document as a string, such as the messages of a model call. The expression language gains the `json_extract` operator that RFC 0005 §5.6 proposes: `json_extract(reference, path)`, or `json_extract(reference, path, type)`. The reference names an attribute, and the path is a constant. A step of the path is the name of a field of an object (`.finish_reason`, or `['b.c']` for a name with a dot), a position in an array counted from 0 (`[0]`), a position counted from the end (`[-1]` is the last element), or `[*]` for every element. The receiving service must reject any other syntax of JSONPath.

  The type of the result is the third argument, which is `string`, `int`, `double` or `bool`. The receiving service must reject a call without it in `order_by`, in arithmetic, and as the argument of `sum`, `avg`, `min`, `max` or `quantile`, and in a `gt`, `lt`, `gte` or `lte` whose other operand has no type. A column that `order_by` names counts as `order_by`. Elsewhere, a call without it takes the type of the constant that the result is compared with, and `string` when there is no such constant or the constant has no type. A `string` result is the text of a string value, and the JSON text of any other value. The call has no value on a span when the span lacks the attribute, the attribute is not JSON, the path leads nowhere, or the value cannot be read as the type. A comparison with no value is false, as it is for a missing attribute (RFC 0005 §5.3).

  `json_extract` is accepted in `filter`, the `filter` of a column and of `FindSpans` included, in the `order_by` of `FindSpans`, and in `select`: as a value of a span in a row of a span, a key column or the argument of an aggregate function, so a request can order and group by it. A path with `[*]` yields several values. It is accepted only in a `filter`, where the comparison holds when it holds for one element, and the receiving service must reject it in `select` and in `order_by`. A reader declares whether it serves `json_extract`, and must refuse a request that has it, or a step of a path, that it cannot serve.

  With the attribute `output` = `{"choices":[{"role":"user"},{"role":"assistant","tokens":12}]}`:

  | Expression | Result |
  |---|---|
  | `json_extract(output, "choices[-1].role")` | `assistant` |
  | `eq(json_extract(output, "choices[*].role"), "user")` | true, because one element has the role |
  | `json_extract(output, "choices[1].tokens", "int")` | 12 |
  | `json_extract(output, "choices[0].tokens", "int")` | no value |
- **The value of an attribute.** `select`, `order_by` and a key column need one value per span, and a condition of `filter` does not (RFC 0005 §5.1). In those three places, an attribute with no level has the value of the span, and the value of the resource when the span has none. The receiving service must reject an attribute of an event or of a link there, because a span can hold several. These rules also apply to the reference inside `json_extract`. One key can hold a number on one span and text on another (RFC 0005 §5.4). An ascending order puts numbers first, by value, then booleans, then text, and a descending order reverses the three.
- **Aggregates.** The functions are the `op` values that RFC 0016 §5.1 names, and three more:
  - `count_distinct` counts the distinct values of an expression. It gives the number of traces of a session.
  - `first` returns the value of an expression on one span: among the spans that the aggregate reads, the span with the earliest start time, and among spans with one start time the span with the lowest span ID.
  - `orphan_count` counts the spans that name a parent which is not among the spans that the aggregate reads. A span that names no parent is not counted.

  The argument of an aggregate function may be an arithmetic expression over values of one span, such as `sum(add(input_tokens, output_tokens))`. A span on which an operand has no value adds nothing to that aggregate. `count` returns 0 when it reads no span or no value. Every other aggregate function then returns no value.

  `first` and `orphan_count` return the values that `TraceSummary` holds for the root span and for `orphan_span_count`.
- **A condition on one aggregate.** An aggregate reads every span of its row unless its column has a `filter`. In a column that is an arithmetic expression, the `filter` applies to each aggregate call of the expression. A row that holds the values of a trace summary needs the column `filter`: the number of spans and the number of spans with an error are two counts over one trace, and the second has the column `filter` "status is error". The service of the root span is `first` of the service, with the column `filter` "the span has no parent". The name of the root span is `first` of the name with the same `filter`. `first` picks one span by a rule that does not depend on the expression, so both values come from one span. The `filter` of the request cannot state any of these, because it applies to every column. A reader declares in `SearchCapabilities` whether it serves a column `filter`, and must refuse a request that has one when it does not. Section 5.5 states one exception, for the columns of a trace summary.
- **The spans that the aggregates cover.** With `AGGREGATE_OVER_MATCHING_SPANS`, each aggregate covers the spans that match the filter, which is the `GROUP BY` of SQL. With `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`, the filter selects the keys, and each aggregate covers every span of the time range that has one of those keys. This is the two-phase search of section 3. The filter applies to the first phase only. A condition that must also hold in the second phase goes into the key: with the tenant or the project of a span as a second key column, the aggregates of a session cover only the spans of that session that have the same project. SQL writes it with a subquery, `SELECT k, … FROM spans WHERE k IN (SELECT k FROM spans WHERE …) GROUP BY k`. The request has no subquery, and `aggregate_over` stands for this one. The receiving service must reject `AGGREGATE_OVER_ALL_SPANS_WITH_KEY` with an empty `group_by`, because the request has no key. A span has no key when the expression of a key column has no value on it, and such a span is counted in no row. SQL would put those spans into one group with a null key.
- **Two levels of condition.** `filter` is a condition on a span, and `having` is a condition on the columns of a row, the key columns included. An entity search can carry both: "the sessions that called the model `m1` and used more than a million tokens" has the model in `filter` and the sum of tokens in `having`. The trace search of today has only the first level, because every field of `TraceQueryParameters` is a condition on a span. Section 7 lists what is open about the two levels.
- **Order.** `order_by` names columns by alias, so a row is ordered by a value that the row holds. With an empty `order_by`, a request with no `group_by` and no aggregate returns the rows in the default order of `FindSpans`, and a request with a `group_by` returns them in an order that the reader chooses and must keep from one page to the next. The reader must put a row that has no value in an `order_by` column after every row that has one, in both directions. In a request with a `group_by`, the reader must order the rows that `order_by` leaves equal by the key columns, ascending, in the order of `group_by`. In a request with none, it orders equal rows as `FindSpans` does. The receiving service must reject an `order_by` in a request that has an aggregate and no `group_by`, because that request returns one row. A reader that cannot return rows in the requested order must refuse the request and must not return them in another order. Section 5.5 states one exception, for the search for trace IDs.
- **What `having` refers to.** A span field or attribute has no single value over a group, which is why `having` takes only columns. An expression has no term that names a column, so this RFC adds one, `ColumnReference`, which holds the alias of an entry of `select`. "More than a million input tokens" is a comparison of the column `input` with a constant. SQL also accepts in `HAVING` an aggregate that is not selected. A request states such an aggregate as a hidden column.

  The receiving service must reject a `having` in a request that has no `group_by` and no aggregate, because such a request has no groups. It must reject a `ColumnReference` anywhere but in `having`, a request of `FindSpans` included.
- **Invalid requests.** The receiving service must also reject a request in which `group_by`, `order_by` or `having` names an alias that no column has, a column breaks the rule of the key or of the aggregates, a key column has a `filter`, or `having` holds a reference to a span field or attribute or a call of an aggregate function.
- **Pages.** `pagination` is the message of `FindSpans`. The reader must compute the fingerprint of the page token over every field of the request except `pagination` (RFC 0014 §3.2, R11).

### 5.3 The response

- **Columns.** The columns of a row are those of `select` that are not hidden, in their order. `ColumnInfo` gives each its alias as the name, and a type. The type distinguishes a timestamp and a duration from other integers, because `AnyValue` does not. M1 defines the values of the `ColumnType` enum.
- **Rows.** A row holds one `AnyValue` per column. The number of values in a row is bounded by the number of columns, which the request limits (section 5.4). The size of one value is not bounded (section 8).
- **Totals.** A caller that shows a page of rows often shows a line above it, such as "1,234 sessions, 5.6M tokens". The page holds, for example, 20 of the 1,234 rows, so the caller cannot compute that line from it. A request with `totals` asks the reader for it. The reader must return `total_rows`, the number of rows of the whole result, and the row `totals`. By default, each column of `totals` that is an aggregate expression is computed over every span that the aggregates of all the rows cover, as if the request had no `group_by`. A count or a sum in `totals` is therefore the sum of the column over all the rows, and an average or a count of distinct values is computed over the spans and not over the rows. That default does not give the mean of a value that belongs to a row. With one session from 10:00 to 10:10 and another from 15:00 to 15:20, the column `sub(max(end_time), min(start_time))` is 10 and 20 minutes in the rows, and 5 hours 20 minutes in `totals`. A column with a `totals_function` of `sum`, `avg`, `min` or `max` is combined from the values of the rows instead, and `avg` gives 15 minutes. A row with no value in the column is left out. The receiving service must reject a `totals_function` on a key column, in a request with no `group_by` or without `totals`, a `sum` or an `avg` of a column whose values are not numbers or durations, and any other function name. With a `having`, the totals cover only the rows that pass it. The reader must return the totals in the first message of the response to a request that has no page token, and must leave them out of every later page. In a request with no `group_by` and no aggregate, a row is a span, and the reader must return `total_rows`, the number of matching spans, and no row `totals`. The receiving service must reject `totals` in a request that has an aggregate and no `group_by`, because that request returns one row. A reader declares whether it serves totals, and must refuse a request that asks for them when it does not. The rules on `total_rows` and the capability also apply to `FindSpans`.
- **Cut results.** A reader that cannot page a result must return its first page with no page token. When it stopped at a limit of its own, and not at the page size of the request, it must set `truncated` in the last message of the stream (R6). The query service or a reader must set `Row.partial` on a row that it computed from fewer spans than the time range holds for the key, as the query service does at `max_trace_size` (section 5.5).

### 5.4 Limits

Each rule binds the receiving service. The query service and the remote storage server must run the same request checks for `FindSpans` and for `Query`, each through one function that the two services share, so that a direct client of the remote storage server is held to the same maxima (R2). Appendix A shows that most checks of today's searches run only in the query service.

- The receiving service must reject a request that has no time range, with one exception: a request whose `filter` can match only spans of the trace IDs that it names needs none. A backend finds a trace by its ID without a time range, and a caller that holds a trace ID does not always know when the trace started. The receiving service decides the exception from the filter alone:
  - A comparison of the trace ID with a constant, by `eq` or `in`, names trace IDs.
  - An `and` names trace IDs when one of its operands does: `trace_id = a AND service = x` is exempt, because every span that it matches is in trace `a`.
  - An `or` names trace IDs when every one of its operands does: `trace_id = a OR trace_id = b` is exempt, and `trace_id = a OR service = x` is not, because its second operand matches spans of any trace.
  - A `not` names no trace ID.

  Such a request covers every span of the named traces, in both phases of `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`. The maximum on the length of a list inside a filter bounds the number of trace IDs (R2). The same exception holds for `FindSpans`.
- The receiving service must reject a request whose time range is wider than a maximum, or whose `select`, `group_by`, `order_by` or a list inside a filter is longer than a maximum (R2). The operator configures each maximum, and the documentation states it. The maximum on the width of the time range is 30 days by default. The PR that adds it to `FindSpans` is a breaking change, because a wider search that works today then fails. The maxima on the time range, on `order_by` and on a list in a filter apply to `FindSpans` too. RFC 0025 §6 leaves a maximum on the time range out of its scope, because the deadline of a request already ends a search that runs too long, and a maximum also rejects a wide search that the backend answers quickly. This RFC requires the maximum all the same: R2 of RFC 0026 names the width of the time range, and an operator who wants no maximum sets a high one.
- The receiving service must reduce a `page_size` above its maximum to the maximum (R2).
- The receiving service must end the request at its time limit and report `DEADLINE_EXCEEDED` (R5). For the query service, M10 of RFC 0025 adds the limit as `request_timeout` in the HTTP and gRPC servers of the query extension, off by default, and leaves the status of such a request open (its question 4). The remote storage server has no time limit, and M2 of this RFC adds one.
- The reader must take the tenant from the context of the request, and must not compute a row over the spans of another tenant (R11, R12).

### 5.5 The storage API and backends that cannot aggregate

`tracestore.Reader` ends with two search methods, `FindSpans` and `Query`. Section 5.6 states when `FindTraceSummaries` leaves it.

A caller of `Query` always receives rows. Every reader has the method `Query` and declares which requests it serves (section 5.5.1). The query service must send a request to `Query` of the reader when the reader declares that it serves the request. For a request that the reader does not serve, the query service computes the rows itself from a method that the reader does serve, or refuses the request. The table states which of the three happens:

| Request | Reader of the level "any key" | Reader of the level "rows of traces" | Reader of the level "trace IDs" |
| --- | --- | --- | --- |
| No `group_by` and no aggregate: one row per span | The reader | The query service, from `FindSpans` of the reader (section 5.5.2) | The query service, from `FindSpans` of the reader (section 5.5.2) |
| The trace ID is the key and the only column | The reader | The reader | The reader |
| Rows of traces | The reader | The reader | The query service, from `GetTraces` of the reader (section 5.5.4) |
| Any other request with a `group_by` or an aggregate | The reader | Refused | Refused |

#### 5.5.1 The capabilities of a reader

A reader declares what it serves in `SearchCapabilities`. M1 adds nine fields to it:

- the level of `Query` that the reader serves, which has one of the three values below;
- whether the reader serves a column `filter` (section 5.2);
- whether the reader serves `having`;
- whether the reader serves a request that has no `filter` (section 7, question 1);
- whether the reader serves arithmetic (section 5.2), which applies to `FindSpans` too;
- whether the reader serves `totals` (section 5.3), which applies to `FindSpans` too;
- whether the reader serves `json_extract` (section 5.2), which applies to `FindSpans` too;
- whether `FindSpans` of the reader orders by an expression other than the four fields of RFC 0016 §6.3 (section 5.1);
- whether the reader serves a search for named trace IDs that has no time range (section 5.4). The query service must refuse such a search for a reader that does not, so that a storage plugin never receives an empty range that it would read as a range with no spans.

The three levels are:

- **Trace IDs.** The trace ID is the key and the only column that the response holds. The request states the order of RFC 0014 §3.3 with a hidden column, as the second example of section 5.1 does. Every reader must serve this search, with the code that backs its `FindTraceIDs`. A reader that returns a page token for this search must return the rows in that order, because its token is a position in it. A reader that returns one page returns the rows in the order of its `FindTraceIDs` (section 8), which is the one exception to the rule on order of section 5.2. `FoundTraceID` also holds a start and an end time, as hints that a reader may leave empty, and the memory reader leaves them empty. This level therefore does not include them as columns. The query service prepares the filter for a reader of this level as it does for `FindTraceIDs` today: it rewrites the filter into the fields that the reader supports, or refuses the request.
- **Rows of traces.** The first column of the key is the trace ID and `aggregate_over` is `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`. A row of a trace differs from a trace summary in the spans that it covers (section 5.6), so the code that backs `FindTraceSummaries` of a reader does not serve this level as it is. A reader of this level must serve the columns of a trace summary that have a column `filter`, which are the number of spans with an error and the name and the service of the root span, whether or not it declares that it serves a column `filter` in general. It must also serve the request that returns the services of each trace (section 5.6), whose key is the trace ID and the service.
- **Any key.** The reader serves every key and every aggregate, within the eight other fields. It also serves the request with no `group_by` and no aggregate, with an `order_by` on any column of `select`. M3 implements this level in the ClickHouse reader, with all eight other fields.

#### 5.5.2 Rows of spans from a reader below the level "any key"

A request with no `group_by` and no aggregate returns one row per span. A reader of the level "any key" serves it, and reads from the backend only the columns that the request names. A reader below that level has no code for this request, and the query service computes the rows from `FindSpans` of that reader. It calls `FindSpans` with the same filter and page and receives whole spans. It then computes the columns of each row from one span, arithmetic and `json_extract` included, and returns the rows to the caller. The cost is that the backend returns every field of each span for a request that names a few columns. The query service must refuse an `order_by` on a column that `FindSpans` of the reader cannot order by, and must refuse the request when the reader does not serve `FindSpans`. For `totals`, it takes `total_rows` from `FindSpans` when the reader declares totals, and must refuse the request otherwise. To count the spans itself, the query service would have to read every page of the search, with every matching span in full, and nothing limits their number except the time range. The page token of `FindSpans` does not cover `select`, so the query service must add a fingerprint of the request to that token and must reject a token whose fingerprint differs (R11).

#### 5.5.3 Rows computed when spans are written

A backend that cannot aggregate when a query runs can still serve rows. Its writer keeps one record per key and updates the aggregates of that record with each span that it stores, as the per-trace document of RFC 0014 §11 would for a trace. Its reader then serves an entity search in two steps: it runs `filter` over the spans to find the keys, and reads the row of each key from the records. `having` and `order_by` run over the records and need no span.

Such a backend differs from one that aggregates at query time in three ways. None of the three levels describes it, so the RFC that adds such a reader (section 7, question 3) must add a capability that states each of the three differences. That RFC must also state which timestamp of a record the reader compares with the time range when the request has no `filter` (RFC 0027 §3.5).

- The key, the aggregates and the `filter` of each aggregate are fixed when the spans are written, so the configuration of the backend defines them. The reader must refuse a key or an aggregate that it has no record for.
- A row covers every span of the entity, and not only the spans of the time range of the request. This is the exception that RFC 0027 §3.5 leaves to this RFC.
- `aggregate_over` is `AGGREGATE_OVER_ALL_SPANS_WITH_KEY` only.

The definition of an entity that section 5.8 leaves out of the API therefore exists for such a backend, as a setting of its writer. It stays out of the request: a client still sends the key and the aggregates as expressions.

#### 5.5.4 Rows of traces from a reader that returns only trace IDs

For a reader that declares "trace IDs", the query service computes the rows of traces itself. It asks the reader for a page of trace IDs, loads those traces with `GetTraces`, and computes the aggregates from the loaded spans, as it computes a trace summary for a request with pagination today. These rules bind the query service on this path:

- It must stop reading a trace at `max_trace_size` spans and must set `Row.partial` on the rows of that trace (principle 7). M3 of RFC 0025 passes that limit to the reader.
- It must leave out of the aggregates a loaded span that started outside the time range of the request (RFC 0027 §3.5), so that a row holds the same values as the row of a reader that aggregates.
- It must fail the request when it cannot load a trace of the page, and must not return the page without the row of that trace. R7 requires a response to name the part that is missing, and `QueryResponse` has no field for a missing row. A trace that `GetTraces` does not find gets no row and does not fail the request.
- It must refuse a `having`, any `order_by` and `totals`. It computes the rows of one page of trace IDs at a time, so it can neither drop rows from a page, nor order rows across pages, nor compute a value over all pages. It serves arithmetic, and `json_extract` in `select`, because it evaluates the columns itself. The rows come in the order of the reader's page of trace IDs.
- It must serve the request whose key is the trace ID and the service and whose `filter` names trace IDs (section 5.6). It loads those traces and counts the services from the loaded spans.
- It must add a fingerprint of the request, `pagination` excepted, to the page token of the reader, and must reject a token whose fingerprint differs, because the reader sees only the search for trace IDs (R11).
- It must refuse every other request that groups spans, because the reader cannot aggregate and the query service must not load every matching span.

### 5.6 The existing search methods

Each existing search method is deprecated and served on top of the two methods, first in the query service and then removed from the storage API.

| Method | API v3 | Storage API | Served by |
|---|---|---|---|
| `FindTraceIDs` | Does not exist. | Deprecated in the remote storage API, then removed from `tracestore.Reader`. | `Query` with the trace ID as the key and the only column, in the order of RFC 0014 §3.3. |
| `FindTraceSummaries` | Deprecated. | Deprecated in the remote storage API. Removed from `tracestore.Reader` together with the method of API v3. | `FindTraceSummaries` of a reader that has it, which searches and summarizes in one call, as today. For any other reader: the search for trace IDs through `Query`, followed by `GetTraces`, and the query service computes the summary from the loaded trace. |
| `FindTraces` | Deprecated. | RFC 0025 §3.6 removes it. | The search for trace IDs through `Query`, followed by `GetTraces`. RFC 0025 §3.6 defines the function of the query service that does this. In RFC 0025, that function and Jaeger's client of remote storage call `FindTraceIDs`. With this RFC both call `Query`. |

- **The request.** `FindTraceSummaries` and `FindTraces` take `TraceQueryParameters`. The query service converts it into a `QueryRequest`: the fields for the service, the operation, the attributes and the duration become a `filter`, and `search_depth` becomes the page size.
- **A summary covers the whole trace, and a row of a trace does not.** RFC 0027 §3.4 requires a trace summary to cover every span of the matched trace, and `FindTraceSummaries` does so today in the query service, and in the Elasticsearch/OpenSearch reader within `max_trace_duration` of the time range. RFC 0027 §3.5 limits a row of `Query` to the spans that start in the time range. The query service therefore must not fill a `TraceSummary` from a row of `Query`. `FindTraceSummaries` of a reader takes the whole search and cannot be given the trace IDs that `Query` found, so the query service keeps calling it where a reader has it. This is the one search method that is not served on top of `FindSpans` and `Query`. For any other reader, `FindTraceSummaries` uses `Query` only to find the trace IDs.
- **A client that moves to `Query` gets the columns of a summary from two requests.** The first has the trace ID as the key, the aggregates of section 5.2 and `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`. The `services` of a summary is a list of counts per service, and a row has one value per column. The second request therefore has the trace ID and the service as the key, and its filter names the trace IDs of the page. The number of those IDs is at most the page size of the first request, and section 5.4 sets a maximum on the length of a list in a filter. For a reader that declares "trace IDs", the query service serves both requests itself (section 5.5).
- **A summary of a cut trace is not marked.** `TraceSummary` has no field that says that the query service stopped reading a trace at `max_trace_size`, and a deprecated message gains none, as in RFC 0025 §3.4.
- **`FindTraceIDs` is removed from a reader when `Query` of that reader serves the search for trace IDs.** Until then the query service keeps calling the method of the reader. `FindTraceSummaries` of a reader serves no request of `Query`, so it stays until `FindTraceSummaries` of API v3 is removed.
- **A method is removed from API v3 when its last client is gone.** The UI and the MCP tools call `FindTraceSummaries` today, and M6 moves them to `Query`.

### 5.7 SQL

RFC 0019 §4.4 selects a method from the shape of a statement. With this RFC the compiler selects between `FindSpans` and `Query`:

| Statement shape | Method | Compiled fields |
|---|---|---|
| `SELECT * FROM spans WHERE …` | `FindSpans` | As in RFC 0019. |
| `SELECT a, b FROM spans WHERE …` | `Query` | `select`: `a`, `b`. The result is a table with one row per span. The compiler of today builds a projection for `FindSpans` from a list of columns, and the query service refuses the request. |
| `SELECT DISTINCT trace_id FROM spans WHERE …` | `Query` | `select` and `group_by`: `trace_id`. The compiler adds the hidden column and the `order_by` of the trace-ID search (section 5.5), so that every reader serves the statement. RFC 0019 maps it to `FindTraceIDs`. The MCP tools are the only callers of the compiler today, and the tool `find_traces` answers this statement with `FindTraceSummaries`. |
| `SELECT … FROM spans WHERE … GROUP BY …`, or an aggregate with no `GROUP BY` | `Query` | Each clause compiles to the field of its name, with `aggregate_over`: `AGGREGATE_OVER_MATCHING_SPANS`. RFC 0019 refuses it. |
| `SELECT a, b FROM traces WHERE trace_id IN (SELECT trace_id FROM spans WHERE …)` | `Query` | `select`: `trace_id` and the aggregates. `group_by`: `trace_id`. The inner `WHERE` is the `filter`, and `aggregate_over` is `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`. RFC 0019 §4.1 defines the relation `traces` and its columns. Each column is a name for an aggregate, and the compiler replaces the name with the expression. The column `duration` is the difference of two aggregates, `sub(max(end_time), min(start_time))`. `SELECT *` on `traces` stands for every column of `traces`. The compiler of today accepts only `SELECT *` on `traces` and maps it to `FindTraces`, and the MCP tool `find_traces` answers it with `FindTraceSummaries`. |
| `SELECT k, … FROM spans WHERE k IN (SELECT k FROM spans WHERE …) GROUP BY k` | `Query` | The same for another key `k`, such as the attribute of a session. |

Three rules of the compiler follow from the request.

- **The nested statement is the SQL form of `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`.** It is standard SQL, and the compiler of today parses it for `traces`. The dialect gains no keyword and no setting for `aggregate_over`. A relation without the nesting, `FROM traces WHERE` followed by conditions on spans, would be ambiguous, because `start_time`, `duration` and `trace_id` are columns of both `spans` and `traces`.
- **The compiler writes the aliases.** A statement names a column only where it has `AS`. The compiler gives every other column an alias, and matches an expression in `GROUP BY`, `HAVING` or `ORDER BY` with a column of the `SELECT` list. Where no column matches, it adds a hidden column.
- **`aggregate(…) FILTER (WHERE …)` compiles to the `filter` of the column.**

### 5.8 What the design leaves out

Each item below is a shorthand for a `Query` request that a client can write today. Each can be added later in the query service, which would replace the shorthand with the expressions before it calls the reader, with no change to `Query`. This RFC adds none of them, because the primitive has to be right first (principle 6), and whether they are needed is not known.

- **A view**, which is a preset list of values such as "IDs" or "summary". The list of columns in `select` answers the same question for any list.
- **A named kind of entity**, such as a relation `sessions` or `turns` in the SQL dialect, whose key the configuration of the query service would define.
- **A named value of an entity**, such as `input_tokens` for a sum over an attribute. The SQL dialect of RFC 0019 has one such shorthand already, the relation `traces` with its columns, and section 5.7 keeps it as a matter of the compiler.
- **A typed message per kind of entity**, such as a `SessionSummary`.

### 5.9 Binding decisions

1. API v3 and the storage API must have two search methods, `FindSpans` and `Query`. Every other search method is deprecated and is served on top of them, except `FindTraceSummaries` of a reader, which the query service calls until the method is removed (section 5.6).
2. A search method of API v3 or of the storage API must return spans or rows, and must not return the spans of an entity.
3. The query service and a reader that aggregates when the query runs must take the key and the aggregates from the expressions of the request, and must not depend on a kind of entity.
4. API v3 and the storage API must not have a request field that selects a different response message. A request field selects only the values of a row.
5. API v3 and the storage API must not gain a method or a message for a new kind of entity. Only a reader that computes rows when spans are written adds a capability for it (section 5.5).
6. The query service and a reader must set `Row.partial` on a row that they computed from fewer spans than the time range holds for the key.
7. The query service must compute aggregates only over the traces of one page of trace IDs, from at most `max_trace_size` spans of a trace.
8. The service that receives a search request must enforce its limits, the remote storage server included.

---

## 6. Implementation Plan

Each milestone is one or more PRs and leaves `main` working. M5 follows M1 of RFC 0025, which removes `FindTraces` from the storage API and from the query service.

- **M1 — IDL and storage interface.** M1 defines the messages of section 5.1, the new fields of `FindSpans` and the `json_extract` operator in the IDL of API v3 and of the remote storage API, corrects the two comments that describe a row-returning RPC which shares `SpanQueryParameters` (on fields 6 to 15 of that message and on `FindSpansResponse.spans`), and adds `Query` and the capabilities of section 5.5 to `tracestore.Reader` and to the client and the handler of the remote storage API. Every reader serves the search for trace IDs through `Query`: M1 adds shared code that converts the request and calls the `FindTraceIDs` of the reader, as a step that M7 removes.
- **M2 — Query service and API v3.** M2 adds `Query` to the query service and to the gRPC and HTTP handlers of API v3, with the limits of section 5.4, those on `FindSpans` included, the shared request checks, and a time limit in the remote storage server. It also serves the request with no `group_by` and no aggregate from `FindSpans` of the reader (section 5.5).
- **M3 — Readers that aggregate.** M3 implements every request of `Query`, and the order and the count of `FindSpans` of section 5.1, in the ClickHouse reader, where `json_extract` maps to the `JSONExtract` functions, whose array positions count from 1 and from -1 at the end, and rows of traces in the Elasticsearch/OpenSearch reader.
- **M4 — Rows of traces for a reader that cannot aggregate.** M4 adds the computation of section 5.5 to the query service. It depends on M2, and on M3 of RFC 0025 for the limit on the spans of a loaded trace.
- **M5 — The existing methods on top.** M5 serves the trace-ID search of `FindTraces`, and of `FindTraceSummaries` for a reader that has no `FindTraceSummaries` of its own, through `Query` in the query service, as section 5.6 describes, and marks both methods as deprecated in API v3. It depends on M2.
- **M6 — Clients.** M6 moves the search page of the UI and the MCP tools to `Query`, adds the SQL mappings of section 5.7, and adds one MCP tool that returns rows. It depends on M4.
- **M7 — Removal.** In each reader, M7 moves the code of `FindTraceIDs` under `Query`, and then removes that method from `tracestore.Reader`. It marks the RPCs of `FindTraceIDs` and of `FindTraceSummaries` in the remote storage API as deprecated, and puts `FindTraceSummaries` and `FindTraces` of API v3 behind a feature gate. `FindTraceSummaries` of `tracestore.Reader` is removed when the method of API v3 is. M7 depends on M5 and M6.

---

## 7. Open questions

Each question states the answer that this RFC recommends.

1. **Which conditions does an entity search take?** A condition is on a span (`filter`) or on the aggregates of a row (`having`). Three kinds of request follow:
   - *A span condition only*, such as the trace search of today. Every backend that searches spans can find the keys.
   - *Both*, as in the example of section 5.2.
   - *An entity condition only*, such as "the sessions with more than a million tokens". A backend that aggregates at query time has to read every span of the time range for it. A backend with records written at ingestion answers it from the records.

   Recommended: `Query` accepts all three, and a reader declares whether it serves `having` and a request without `filter`. The limit on the time range and the time limit of section 5.4 bound the third kind on a backend that aggregates at query time.
2. **Does a span condition have to hold on one span?** With two conditions in `filter`, "the model is `m1`" and "the tool is `search`", a session can match because one span satisfies both, or because one span satisfies the first and another span the second. `filter` is a condition on one span, so only the first reading is expressible. The trace search has the same question, and the capability `SameSpanConjunction` records which reading a reader implements for `TraceQueryParameters`. Recommended: `Query` has the one-span reading only. The second reading is a condition on the entity. A client writes it as two hidden columns, each a count with a column `filter`, and a `having` that requires both above zero.
3. **Which backends compute rows at ingestion?** Section 5.5 describes the mechanism and no milestone builds it. Recommended: a later RFC for each backend that needs it, because the record, its update on a late span, and its retention are storage design. The Elasticsearch/OpenSearch reader is the first candidate, since such records also give it pages of rows in the order of an aggregate (section 8).
4. **Does a search by trace ID with no time range need a capability?** RFC 0027 §3.7 exempts a span search by trace ID from the time range, and section 5.4 does the same for `Query`. A storage plugin written before the exemption expects a range on `FindSpans` and could return nothing for empty bounds. Section 5.5.1 therefore adds a capability, and the query service refuses the search for a reader that does not declare it. The alternative is no capability, which leaves such a plugin to answer with no spans. Recommended: the capability.

---

## 8. Limitations

- **Nothing new is served before M2, and sessions need a backend that aggregates.** In M3 only the ClickHouse reader serves every request. On every other backend `Query` serves rows of traces, and rows of spans where the reader serves `FindSpans`.
- **Every reader that serves rows of traces has to implement `first`, `orphan_count` and a column `filter` for the columns of a trace summary.** `orphan_count` exists only to return what `orphan_span_count` holds. The Elasticsearch/OpenSearch reader cannot compute it in an aggregation, and its `FindTraceSummaries` returns zero for it today. That reader must refuse a request that has `orphan_count`.
- **The expression language has no scalar function.** A request cannot group spans by a part of a timestamp, such as the minute. That needs a function that rounds a timestamp, which is left to a later RFC and needs no change to the request.
- **Only the ClickHouse reader serves arithmetic and totals itself.** Each is a capability (section 5.5). For another reader, the query service computes arithmetic in `select` on the rows that it computes. On such a reader a request cannot order traces by their duration and gets no totals, and `FindSpans` orders by the four fields of RFC 0016 §6.3 only. Ordering spans by an attribute or a value inside JSON has no index, so the database reads that value from every matching span. The SQL dialect of RFC 0019 gains no clause for totals in this RFC.
- **Totals read every span that the result covers.** A request with `totals` and a page size of 20 costs the reader the aggregation of all the rows. The maximum on the time range and the time limit of section 5.4 bound that work. RFC 0016 §5.3 keeps time-bucketed metrics out of the span query, and RFC 0027 (§3.5, binding decision 8) states how a grouping by a part of a timestamp must round.
- **`filter` and `having` are joined by "and".** "The sessions that called the model `m1`, or that used more than a million tokens" has no `filter`: both conditions go into `having`, the first as a count with a column `filter`. A backend that aggregates at query time then reads every span of the time range.
- **`filter` selects by the whole key.** With `AGGREGATE_OVER_ALL_SPANS_WITH_KEY`, a request cannot select traces by a condition and return one row per trace and service. A client asks for the services of each trace in a second request for this reason (section 5.6).
- **An aggregate of aggregates is limited to the totals row.** The request has no subquery. `totals` gives a sum, an average, a minimum or a maximum of a column over all the rows, such as the average number of spans per trace, and it gives nothing for each of several groups of rows, such as that average for each service.
- **A value inside JSON is parsed when the query runs.** `json_extract` reads the whole document of every span that the request covers, and no index narrows that work. The time range and the time limit of section 5.4 bound it. A backend that cannot parse a value when a query runs cannot filter or order by it.
- **Two fields of one element cannot be tied together.** "A choice whose role is `assistant` and whose finish reason is `length`" needs the `some` quantifier of RFC 0005 §5.5 over an array of the document. The request can state each condition, and each may then hold for a different element. A request also cannot turn each element of an array into a row, or ask for the length of an array.
- **Only the memory reader returns trace IDs in the order of RFC 0014 §3.3 today.** Section 5.5 requires that order of a reader that pages this search. The Elasticsearch/OpenSearch and ClickHouse readers declare `Paginated` for `FindSpans` and serve the search for trace IDs as one page. The other readers return these orders from `FindTraceIDs`:
  - Elasticsearch/OpenSearch: by the latest start time, descending, with no second term for equal times.
  - Badger: by a timestamp, descending. A search with a service orders equal timestamps by trace ID, descending, and a search without one has no second term.
  - ClickHouse: distinct trace IDs with no `ORDER BY`. M3 adds the order.
  - Cassandra: no order, because the reader collects the IDs in a Go map.
- **The size of a value in a row has no maximum.** A column that returns an attribute returns its whole value, and Appendix A shows that ingestion sets no maximum on the size of an attribute (R3, R4).
- **The query service gains code that evaluates aggregates over spans.** Section 5.5 needs it for a reader that cannot aggregate, and it is a second implementation of what a backend such as ClickHouse does.
- **The order of pages of rows on Elasticsearch/OpenSearch is not designed.** RFC 0014 §7.2 proposes to page the trace search with field collapse on the trace ID and `search_after`, sorted by start time. Whether that mechanism pages another key in the order of the latest span was not tested. The [Elasticsearch documentation of field collapse](https://www.elastic.co/docs/reference/elasticsearch/rest-apis/collapse-search-results) states: "Using `search_after` is only supported when sorting and collapsing on the same field." The OpenSearch documentation states the same restriction. Both rule out a search that collapses on one field and sorts by another, which includes the mechanism of RFC 0014 §7.2 itself.
- **A row covers the time range of the request (RFC 0027 §3.5).** A session or a trace that began before the range gets a row over a part of its spans, and the row does not say so. A client that moves from `FindTraceSummaries` to `Query` therefore gets another span count and another start time for a trace that has spans on both sides of a bound (section 5.6).
- **A session row covers the spans that have the key.** A deployment that sets the attribute of the session on the root span only gets rows over one span per trace. A row over the whole traces of a session needs a third phase that reads every span of every such trace.
- **A caller has to know the key.** With no named kind of entity (section 5.8), a client that searches for sessions has to know which attribute names a session in the deployment (section 3). Whether the OpenTelemetry attribute registry or the semantic conventions for GenAI define an attribute that names a turn is not known.
- **A row of a trace can still be computed from a whole trace.** `max_trace_size` is 0 by default, which means no limit, so the query service of a default deployment reads every span of a trace to compute its row (R4).
- **The tenant rule (R12) has no reader that satisfies it.** Appendix A shows that only the memory reader and the client of remote storage use the tenant. [RFC 0024](./0024-multi-tenancy.md) owns that work.
- **`Query` inherits two departures of the existing methods.** Neither service maps an outage of a backend to `UNAVAILABLE` (R8), and this RFC adds no such mapping. Section 5.4 does not state that authentication and the tenant check run before the request checks (R12), and Appendix A did not read that order in the HTTP server.
- **The rules outside search stay broken.** Neither this RFC nor RFC 0025 addresses the three list methods (R1), `Export` (R3, R9), the error codes (R8), authentication of the `remote-storage` binary (R12), the limit on requests in progress (R13) and the rate limit per client (R14).
- **RFC 0025 is not merged.** This RFC names its sections and milestones, and it has to follow them if they change.

---

## Appendix A. The existing methods compared with RFC 0026

The comparison covers two services: the query service behind API v3, which has a gRPC handler and an HTTP gateway, and the remote storage server with the `tracestore.Reader` that it serves. A backend is named in a cell only where its code was read for that cell.

| Rule | API v3 | Remote storage API |
|---|---|---|
| R1 response size | ❌ `GetServices`, `GetOperations` and `GetDependencies` return one message with no pages and no maximum. 🟨 `GetTrace` returns a stream, but the query service sends a whole trace as one message unless the request sets `raw_traces`. 🟨 `FindTraces` limits the number of traces (`search_depth`, default 100, maximum 10,000) and not the number of spans. 🟢 `FindTraceSummaries` and `FindSpans` return pages. | ❌ The same three methods. 🟨 `FindTraceIDs` is unary, and `search_depth` or `page_size` limits it. |
| R2 query sizes | 🟨 The query service rejects a `search_depth` above 10,000 and a filter nested deeper than 20 levels or ordered by more than 4 terms, and reduces a `page_size` above 10,000. It sets no maximum on the width of the time range, on the number of attributes, or on the length of a list inside a filter. | ❌ The reduction of `page_size`, the checks of the pagination fields and the validation of `order_by` run only in the query service, so a direct client of the remote storage server is not held to them. `GetTraces` accepts any number of trace IDs. |
| R3 ingestion | Not applicable. | ❌ `Export` enforces no maximum inside a span and reports no partial success: the list of spans that a writer did not store does not reach the client. |
| R4 memory | ❌ The query service collects each trace whole unless `raw_traces` is set, and `max_trace_size` is 0 by default, which means no limit. The HTTP gateway collects every trace of a response before it writes one. For a reader that cannot compute summaries, the query service loads every span of each matching trace to compute one summary (`computeSummaries`). | 🟨 A stream sends one chunk of the reader at a time, and the interface sets no maximum on a chunk. The handler of `FindTraceIDs` collects every ID before it answers. |
| R5 time | 🟨 The query service has no time limit of its own and passes the deadline of the client to the reader. A request that reaches that deadline fails with `DEADLINE_EXCEEDED` over gRPC when the error of the reader wraps the error of the context, and with status 500 over HTTP. | 🟨 The server has no time limit. Jaeger's client sets 5 s on a unary call and nothing on a stream. |
| R6 truncation | 🟨 A trace that `max_trace_size` cut carries a warning attribute on its first span. No response has a field for it. | ❌ Neither `PageChunk` nor a response message has a field for it. |
| R7 partial results | 🟨 A `FindTraces` search that matches nothing returns status 404 over HTTP. A page of summaries that the query service computes does not name a trace ID whose spans it could not load. | 🟨 `GetTraces` skips a trace ID that it does not find and does not name an ID that failed to load. |
| R8 error codes | 🟨 A request that is rejected, refused or not permitted maps to `InvalidArgument`, `Unimplemented` or `PermissionDenied`. Every other error is status 500 over HTTP. Over gRPC such an error keeps the code of a gRPC status or of a context error that it wraps, and is `Unknown` otherwise. The handlers of the three unary methods do not apply the mapping. | 🟨 The same mapping, which the handlers of `GetTraces`, `GetServices`, `GetOperations`, `GetDependencies` and `Export` do not apply. Neither service maps an outage of a backend to `UNAVAILABLE` itself. |
| R9 idempotency | Not applicable. | 🟨 The `Writer` interface states that a write is idempotent, and whether it is depends on the backend. |
| R10 retries | 🟢 The query service retries nothing. | 🟢 Neither the client nor the server retries a call. |
| R11 page tokens | 🟢 A token is opaque, holds a fingerprint of the query that produced it, and holds no tenant. The reader checks the fingerprint. | 🟢 The same. |
| R12 tenants | 🟨 Over gRPC, authentication and the tenancy check run before the handler. Of the readers, only the memory reader and the client of remote storage use the tenant. | 🟨 The same check. The standalone `remote-storage` binary cannot load an authenticator extension, so mutual TLS is its only means of authentication. |
| R13 overload | ❌ No limit on the requests in progress. | ❌ No limit. |
| R14 rate limits | ❌ No service can limit the rate of requests from one client (RFC 0026 §7.2.1). | ❌ The same. |

🟢 satisfied, 🟨 satisfied in part, ❌ not satisfied.

Two facts fit no row of the table. API v3 has no method that returns trace IDs. The HTTP gateway registers no route for `GetDependencies` and none of the `POST` bindings that the `.proto` file declares.

Three cells rest on a part of the code. The comparison did not read how each reader reports a timeout and an outage (R5, R8); the readers under `internal/storage/v2/` settle that. It read only the Elasticsearch/OpenSearch reader for a limit on the list methods, and that reader passes a maximum number of documents. It did not read in which order the HTTP server of the query service runs authentication and the tenancy check (R12).
