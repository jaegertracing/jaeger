# ADR-008: ClickHouse Storage Schema

* **Status**: Implemented
* **Date**: 2026-04-25 (limitations extended 2026-10-08; operations sort key extended 2026-11-07; hoisted attributes added 2026-11-10; text index of a hoisted attribute added 2026-12-13; idempotent writes added 2026-12-19)

## Context

ClickHouse has been one of the most-requested storage backends for Jaeger. This ADR documents the native ClickHouse backend for Jaeger v2 — covering schema design, primary-key choice, secondary indexes, and the materialized views that support Jaeger's query API. It also documents the alternatives we considered and why we rejected them.

The implementation lives in:

* [`internal/storage/v2/clickhouse/sql/`](../../internal/storage/v2/clickhouse/sql/) — table and materialized-view DDL
* [`internal/storage/v2/clickhouse/`](../../internal/storage/v2/clickhouse/) — reader, writer, and config

### Why ClickHouse?

ClickHouse is a column-oriented analytical database optimized for high-throughput ingest and fast queries over large datasets. The properties that make it a strong fit for trace storage:

* **Column-oriented compression.** Telemetry data is highly repetitive across rows (service names, attribute keys, status codes), and column-major layout compresses such data far better than row-major formats. Less data on disk means less I/O and faster queries.
* **`MergeTree` engine.** Inserts produce immutable parts that are combined and transformed by background merges, keeping the write path lightweight. Specialized engines (`AggregatingMergeTree`, `ReplacingMergeTree`) push deduplication and aggregation off the write path.
* **Vectorized query processing.** Operators process columnar batches with SIMD instructions and parallelize across cores.

### Relevant ClickHouse Concepts

* **`Nested` data type** — stores arrays of structured values aligned within each row, behaving like a sub-table per row. Used here for per-span collections (events, links, attributes).
* **Primary key** — does *not* enforce uniqueness in ClickHouse. It defines the on-disk sort order and powers a sparse index that stores one entry per granule (by default about 8,192 rows). Filtering by the primary key turns into a fast in-memory binary search over granules.
* **Skip indexes (data-skipping indexes)** — secondary indexes that store small per-granule summaries (`minmax`, `set`, `bloom_filter`). Before reading a granule, the engine consults the index; if it can prove no row in the granule matches the filter, the granule is skipped entirely.
* **Materialized views** — server-side triggers that transform rows on insert into a source table and write the result to a target table.

### Existing Implementations

* **`jaeger-clickhouse` gRPC plugin.** The original ClickHouse integration was an out-of-process gRPC plugin. Plugin-based storage was deprecated in [#4647](https://github.com/jaegertracing/jaeger/pull/4647) and removed in subsequent releases, so this plugin no longer works with current Jaeger versions.
* **OpenTelemetry `clickhouseexporter`.** OTel provides an exporter for sending telemetry to ClickHouse, but it only handles writes. Jaeger needs to read trace data as well, so we cannot depend on it directly.
* **GSoC 2024 (Jaeger v1).** A GSoC mentee benchmarked both implementations and proposed a v1 schema in [this blog post](https://medium.com/jaegertracing/jaeger-clickhouse-storage-implementation-comparison-b756dafde114). The proposed design — single spans table, materialized views for services/operations and trace-id timestamps, attributes stored with `Nested`, client-side batching — informs much of the v2 design here.

---

## Decision

The ClickHouse backend is built around a single `spans` table (storing one row per span with all attached metadata as `Nested` columns) plus a small number of `AggregatingMergeTree` derived tables maintained by materialized views. The `spans` table is sorted to optimize trace search, `GetTraces` is made viable by a Bloom filter on `trace_id`, and a precomputed time-bounds table lets `FindTraceIDs` populate the optional `(start, end)` hint on each result so the follow-up `GetTraces` call can prune partitions and granules.

The remainder of this section walks through the schema and the alternatives that were considered.

---

## Storing Typed Attributes

Jaeger v1 span tags were typed, although v1 query filters were often represented as strings. The Jaeger v2 reader API accepts a `pcommon.Map`, so an attribute value can be one of `Bool`, `Int64`, `Float64`, `String`, `Bytes`, `Slice`, or `Map`. The storage layer must support filtering by all of these types, not just round-tripping them.

In every option below, complex types (`Bytes`, `Slice`, `Map`) are encoded to strings and stored alongside other strings in a `complex_*` group. Their keys are prefixed with a type tag (`@bytes@`, `@slice@`, `@map@`) on ingest and stripped on read so the original key and type can be recovered.

Several representation options were considered and option 2 was selected for implementation.

### Option 1: Parallel Arrays

Each attribute type is represented by a pair of arrays. Both arrays must always be the same length; the element at index `i` in the keys array corresponds to the value at index `i` in the values array.

```sql
bool_keys     Array(String), bool_values     Array(Bool),
double_keys   Array(String), double_values   Array(Float64),
int_keys      Array(String), int_values      Array(Int64),
str_keys      Array(String), str_values      Array(String),
complex_keys  Array(String), complex_values  Array(String),
```

### Option 2: Nested ✅ (chosen)

Each attribute type is represented by a `Nested(key, value)` column. ClickHouse stores `Nested` columns as a pair of aligned arrays under the hood, but the engine guarantees the arrays stay the same length and gives us natural `ARRAY JOIN` semantics over them.

```sql
bool_attributes    Nested(key String, value Bool),
double_attributes  Nested(key String, value Float64),
int_attributes     Nested(key String, value Int64),
str_attributes     Nested(key String, value String),
complex_attributes Nested(key String, value String),
```

### Option 3: Map

Each attribute type is represented as a `Map(String, T)`. Because `Map` requires a single value type, we still need one column per primitive type.

```sql
bool_attrs    Map(String, Bool),
double_attrs  Map(String, Float64),
int_attrs     Map(String, Int64),
str_attrs     Map(String, String),
complex_attrs Map(String, String),
```

### Comparative Analysis

|Criterion|Parallel Arrays|**Nested ✅**|Map|
|---|---|---|---|
|Compression|🟢|🟢|🔴|
|Filtering ergonomics|🟡|🟢|🔴|
|Schema clarity|🔴|🟢|🟢|

`Map` was rejected because its on-disk representation as `Tuple(Array, Array)` compresses poorly compared to the array-based options. Parallel arrays match `Nested` in compression, but the engine does not enforce that the `*_keys` and `*_values` columns stay the same length, and filter expressions are noisier.

The `Nested` representation is reused at every level — span, event, link, resource, scope — to keep the attribute query path uniform.

---

## Resolving Attributes at Query Time

Storing typed attributes is only half the problem. The other half is figuring out, *at query time*, which typed column and which level to filter against for any given user-supplied attribute filter.

### The Query-Time Type Problem

The Jaeger query API surfaces attribute filters as a `pcommon.Map`, but in practice every value the UI sends arrives as a **string**: the user typed it into a search box, and there is no way for the client to know whether `200` is an integer status code, a string label, or a span attribute vs. a resource attribute. Two pieces of information are missing for every search:

* **Which typed column** to filter? The same logical key (e.g. `http.status_code`) might be stored in `int_attributes` for one service and `str_attributes` for another, depending on which SDK emitted it.
* **At which level** does the attribute live? A given key might appear as a span attribute, a resource attribute, a scope attribute, or inside an event/link.

Without that information, the only safe query is "search every typed column at every level," which fans the filter out across ten or more `arrayExists` predicates per attribute — wasted work in the common case where the key only ever shows up in one place at one type.

### A Dedicated `attribute_metadata` Table

The schema maintains a small, dedicated table that records every `(attribute_key, type, level)` triple ever seen, populated by materialized views off `spans`. The `type` column takes one of `bool`, `double`, `int`, `str`, `bytes`, `map`, or `slice`; `level` is one of `resource`, `scope`, `span`, `event`, or `link`.

DDL: [`create_attribute_metadata_table.sql`](../../internal/storage/v2/clickhouse/sql/create_attribute_metadata_table.sql), populated by [`create_attribute_metadata_mv.sql`](../../internal/storage/v2/clickhouse/sql/create_attribute_metadata_mv.sql) (span/resource/scope), [`create_event_attribute_metadata_mv.sql`](../../internal/storage/v2/clickhouse/sql/create_event_attribute_metadata_mv.sql), and [`create_link_attribute_metadata_mv.sql`](../../internal/storage/v2/clickhouse/sql/create_link_attribute_metadata_mv.sql).

Splitting events and links into their own views avoids forcing one large `ARRAY JOIN` across all nested collections in a single view, which would multiply the work per insert (a span with 10 attributes and 5 links would otherwise cause 50 rows to be processed instead of 15).

### How the Reader Uses It

The lookup only runs for **string-typed** attribute filters. When the API client supplies `Bool`/`Int`/`Double`/`Bytes`/`Slice`/`Map` directly (e.g., from a programmatic caller, not the search UI), the type is already unambiguous and the query builder goes straight to the matching typed column. The ambiguity-resolution path is reserved for the case the table was built for: a string from the UI search box that could plausibly be any type at any level.

For each string-typed key in the request, the reader looks the key up in `attribute_metadata`:

```sql
SELECT attribute_key, type, level FROM attribute_metadata
WHERE attribute_key IN (?, ?, ...)
GROUP BY attribute_key, type, level
```

The result tells the query builder, for each requested string key, exactly which `(type, level)` combinations have ever been observed. The builder then:

1. Parses the user-supplied string into each observed type (`strconv.ParseBool`, `strconv.ParseInt`, `strconv.ParseFloat`, …).
2. For every `(type, level)` pair that parses successfully, emits one `arrayExists(...)` predicate against the corresponding column (e.g. `int_attributes` at the span level, `resource_str_attributes` at the resource level).
3. `OR`s the predicates together inside a single `AND ( ... )` block per attribute key.

If `attribute_metadata` has no entry for a key (newly-seen key, or the materialized view hasn't caught up yet), or if the supplied value can't be parsed as any of the observed types, the builder falls back to "string at every level" — preserving correctness at the cost of a wider scan. The fallback path is in [`query_builder.go`](../../internal/storage/v2/clickhouse/tracestore/query_builder.go), in `buildStringAttributeCondition`.

### Hoisted Attributes

The typed groups make every attribute searchable, at the cost of reading a group's whole key and value arrays for each span. A deployment that searches a few attributes far more often than the rest can list them in `hoisted_attributes` ([RFC 0017 §5.2](../rfc/0017-clickhouse-schema-vs-clickstack.md)). For each entry, identified by level, key and stored type, the `spans` table has a `MATERIALIZED` column that ClickHouse computes from the typed group on insert:

```sql
input_tokens Nullable(Int64) MATERIALIZED
    if(has(int_attributes.key, 'gen_ai.usage.input_tokens'),
       int_attributes.value[indexOf(int_attributes.key, 'gen_ai.usage.input_tokens')],
       NULL) CODEC(ZSTD(1))
```

The typed groups remain the source of truth. The column is a copy: traces are read from the groups, and `attribute_metadata` is filled from them. Only the span and resource levels and the four scalar types can be hoisted.

The column holds one value per span, so hoisting treats the attributes of a level as a map with unique keys, as OTLP requires. If a span carries the same key twice in one typed group, the column holds the first value, and a search for the second value finds that span only while the attribute is not hoisted.

The reader resolves an attribute's type exactly as before, and then, for each level and type it would search, compares the dedicated column when one is configured and the typed group otherwise. A key hoisted at one level or type is still searched in the groups at the others. The condition on the column is `(column IS NOT NULL AND column = ?)`, not a bare equality: a bare equality is `NULL` on a span without the attribute and stays `NULL` under `NOT`, which would drop a span that the array condition keeps.

At startup the backend compares every configured column with `system.columns` and refuses to start on a missing or different column, because a reader that compared a column holding another attribute would return wrong results without an error. It adds the columns only to a table it creates, and it never rewrites existing parts; the operator runs the `ALTER TABLE` and the optional `MATERIALIZE COLUMN` (see the [backend README](../../internal/storage/v2/clickhouse/README.md#hoisted-attributes)). The backend treats the text index of a hoisted string attribute that has a `text_index` section in the same way. It declares the index only in a table that it creates, and the operator adds it to an existing table. The backend refuses to start when the table that stores the spans has no text index on the lowercased column, because a `fulltext` condition then reads every value. It also refuses to start when that index has a tokenizer other than `splitByNonAlpha`, or a `preprocessor` or `postprocessor` argument, because the condition then returns other rows than a scan. When `spans` is a `Distributed` table and the server that the backend connects to has no `spans_local` table, the backend cannot see the table that stores the spans and does not check the index.

---

#### Naming the Hoisted Columns

The operator names each hoisted column, and the columns share the `spans` table with the backend's own. A later release can therefore add a column whose name an operator already gave to a hoisted column. Three ways to name the columns were compared (🟢 good, 🟨 partial, ❌ poor):

| Criterion | No prefix ✅ (chosen) | Required prefix, such as `mat_` | Prefix recommended, not enforced |
| --- | --- | --- | --- |
| A name is short in SQL written by hand and in a UI that lists columns | 🟢 | ❌ | 🟨¹ |
| An upgrade that adds a column cannot collide with a hoisted column | ❌² | 🟢 | 🟨¹ |
| A collision is reported, not silent | 🟢³ | 🟢 | 🟢³ |
| The rule can change after a release without breaking a configuration | 🟨⁴ | 🟢 | 🟨⁴ |

- ¹ It holds only for the operators who follow the recommendation.
- ² The collision needs the operator to have chosen exactly the name of the new column. A name derived from the attribute key, such as `gen_ai_request_model`, is unlikely to be one.
- ³ The backend compares the configured names with the columns of its table template at startup, refuses to start on a match and names the entry. A test pins the list of columns that this comparison reads from the template.
- ⁴ A prefix required later would invalidate every configuration written without one.

The columns have no prefix. The first row decided it: the name is typed in every query against the table and shown wherever columns are listed, while a collision needs a specific coincidence, is reported at startup, and is repaired by dropping the hoisted column and adding it under another name, which rewrites that one column. The cost accepted is that such an upgrade does not start until the operator renames the column.

## Table Schema

### `spans` Table

The `spans` table holds one row per span with all attached metadata. The full DDL is in [`create_spans_table.sql`](../../internal/storage/v2/clickhouse/sql/create_spans_table.sql).

### Partitioning

The `spans` table is partitioned by day on `toDate(start_time)`. Most trace queries are time-bounded, and partition pruning is the cheapest form of pruning available — entire days can be excluded from a query before any granule-level work happens.

### Primary Key (Sort Order)

Two candidate orderings were considered for the `spans` table.

#### Option A: Optimize for Trace Retrieval

Sort by `trace_id`. Every span belonging to the same trace lands in one contiguous block, so `GetTrace` becomes a single seek and one sequential read.

The cost is that search queries (`FindTraces`/`FindTraceIDs`) become expensive. Spans for any given service are scattered across the entire keyspace, so filters on `service_name`, `name`, or `start_time` cannot use the primary-key index — they degrade to scans, mitigated only by skip indexes on those columns (`set` on `service_name` and `name`, `minmax` on `start_time`).

#### Option B: Optimize for Search ✅ (chosen)

Sort by `(service_name, name, toDateTime(start_time))`. Search queries — the dominant interaction in Jaeger — become direct primary-key lookups. The cost is that spans for a single trace are no longer co-located; `GetTraces` for a single trace ID must locate the matching rows by other means.

We chose Option B because the trade-off is asymmetric. Sorting by `trace_id` (Option A) makes search performance terrible — `service_name` and `name` filters degrade to scans across the entire keyspace, mitigated only by skip indexes that still need to read every granule's index entry. Sorting by `(service_name, name, start_time)` (Option B) hurts trace retrieval much less: the `bloom_filter` skip index on `trace_id` (see below) lets `GetTraces` skip the vast majority of granules, and the per-trace time-bounds hint that `FindTraceIDs` returns alongside each candidate ID further narrows the partitions and granules that need to be consulted. In benchmarks, Option B's hit on retrieval was small, while Option A's hit on search was severe.

The same workload measured under both sort orders (10M spans / 1M traces, single-node) bears this out:

|Query|Option A (sort by `trace_id`)|Option B (sort by `(service_name, name, start_time)`)|
|---|---|---|
|Trace retrieval by ID|~27 ms|~100 ms|
|Multi-filter search|~880 ms|~140 ms|

### Secondary (Skip) Indexes

Two skip indexes are defined on the `spans` table:

|Column|Index type|Justification|
|---|---|---|
|`trace_id`|`bloom_filter` (granularity 1)|Trace IDs are high-cardinality "needle in a haystack" lookups — the Bloom filter sweet spot. This is what makes `GetTraces` viable despite sorting by `(service_name, name, start_time)`.|
|`duration`|`minmax` (granularity 1)|The query API exposes `DurationMin`/`DurationMax` filters; `minmax` lets the engine skip granules whose duration range falls entirely outside the query bounds.|

`start_time` does not need a separate `minmax` index: daily partitioning provides coarse time pruning, and the third component of the primary key provides fine-grained pruning within each partition.

The backend also declares a text index on the lowercased column of each [hoisted attribute](#hoisted-attributes) of type string that has a `text_index` section. ClickHouse answers a `fulltext` condition on that attribute from the index.

### Idempotent Writes

The `tracestore.Writer` contract says that `WriteTraces` is idempotent. A collector can receive the same batch twice: an OTLP exporter retries after an ambiguous error, when ClickHouse may already have committed the insert, and a batch that failed halfway is retried whole.

`spans` is a `ReplacingMergeTree` (or `ReplicatedReplacingMergeTree`, or a `Distributed` table over one), and its sort key ends with `trace_id`, `id` and `span_hash`. `span_hash` is a 128-bit hash of the whole span row, computed by the writer. A retried span carries the same hash and therefore the same sort key as the original, so `ReplacingMergeTree` collapses the two on merge. Two spans of one trace that share a span ID — a client and a server span of one request, which OTLP allows — differ in content and therefore in hash, so they stay two rows. The hash identifies content, not `(trace_id, span_id)`, which is not unique.

`FINAL` is what makes a read see the collapsed rows before a background merge has run. Every query over `spans` carries it when the table supports it. At startup the backend probes `SELECT 1 FROM spans FINAL LIMIT 0`, because `CREATE TABLE IF NOT EXISTS` does not convert a table, and plain `MergeTree` rejects `FINAL` outright. The probe reads no rows but is validated against every table the query reaches, which covers a `Distributed` table whose storage table exists only on remote shards. An existing table of the old schema keeps serving reads without deduplication, and the backend logs a warning until it is migrated (see the [backend README](../../internal/storage/v2/clickhouse/README.md#upgrading-an-existing-schema)).

Insert-block deduplication was rejected as the fix. ClickHouse matches an insert block by its hash (or an `insert_deduplication_token`) against a finite window of recent blocks: it does not match the same spans in different batch boundaries, a partial-batch retry, or a retry after the window has passed, and a token reused for different content silently drops the second block. It is a retry optimization, not logical idempotency.

The cost is that `FINAL` runs on search and metric queries too, where duplicates would otherwise change span counts, quantiles and rates. It is the price of a correct read before merges.

The `span_hash` column has a per-row default (`generateUUIDv4`) so that a writer of an earlier version, which does not send the column, cannot make two of its spans collapse into one. Its rows are not deduplicated.

### TTL

The `spans` and `trace_id_timestamps` tables accept an optional TTL on their time columns (`start_time` and `end`, respectively). When configured, ClickHouse automatically deletes rows past the TTL during background merges, so retention has no separate write path.

The remaining tables (`services`, `operations`, `attribute_metadata`, `dependencies`) do not carry a TTL. They are small relative to `spans` — they accumulate at most one row per unique `(service)`, `(service, span_kind, name)`, or `(attribute_key, type, level)` triple — and `AggregatingMergeTree` deduplicates them in the background, so unbounded growth is not a practical concern in the alpha. If a service or attribute key permanently disappears from the workload, its row in these tables will linger; that is an accepted trade-off for the simpler write path. Adding TTL (or a periodic compaction step) to these tables is something we may revisit if long-running deployments accumulate enough stale entries to hurt query-builder performance.

---

## Derived Tables

A few queries don't fit the `spans` sort order or would require expensive scans. These are precomputed by materialized views into dedicated `AggregatingMergeTree` tables that the reader queries directly.

### `services`

Used by `GetServices`. Stores one row per unique service name.

DDL: [`create_services_table.sql`](../../internal/storage/v2/clickhouse/sql/create_services_table.sql), populated by [`create_services_mv.sql`](../../internal/storage/v2/clickhouse/sql/create_services_mv.sql).

### `operations`

Used by `GetOperations`. The composite key `(service_name, span_kind, name)` deduplicates each unique operation while covering both query patterns supported by the API: filtering by service alone, or by service + span kind.

DDL: [`create_operations_table.sql`](../../internal/storage/v2/clickhouse/sql/create_operations_table.sql), populated by [`create_operations_mv.sql`](../../internal/storage/v2/clickhouse/sql/create_operations_mv.sql).

#### Upgrading Existing Schemas

Schema creation uses `CREATE TABLE IF NOT EXISTS`, so existing deployments with the old `(service_name, span_kind)` sorting key must rebuild the storage table and materialized view manually. With `table_engine.cluster` configured, the storage table is `operations_local`; leave the public `Distributed` table `operations` in place because its columns and target do not change.

Run the rebuild in the Jaeger database during an off-peak maintenance window. Pause span ingestion and let any queued `Distributed` writes finish before taking the backup. Operation lookups may be unavailable or incomplete during the rebuild, and the backup scans all retained spans. The rebuild does not modify the span storage table.

Before dropping anything, save the storage table definition with `SHOW CREATE TABLE operations` (or `SHOW CREATE TABLE operations_local` for the `Distributed` layout) and the view definition with `SHOW CREATE TABLE operations_mv`.
If the database uses `Atomic` and the replicated storage table's Keeper path contains `{uuid}`, either in its engine arguments or in `default_replica_path`, plan the `CREATE TABLE` before dropping the old table. Run a single `CREATE TABLE ... ON CLUSTER` covering all replicas, or specify the same new table `UUID` in the `CREATE TABLE` on every replica. Separate creates with no explicit UUID can fail or put replicas on different Keeper paths.

Before any `DROP`, export the result of the following query to a backup outside the tables being rebuilt. The operations table has no TTL and may still contain names whose source spans have expired. Conversely, retained spans may contain names already lost from `operations` due to the old sorting key. Exporting both sources before the rebuild preserves the names visible in either source at export time, even if those spans expire before the restore.

```sql
SELECT service_name, name, span_kind FROM operations
UNION DISTINCT
SELECT service_name, name, kind AS span_kind FROM spans;
```

In the `Distributed` layout, query `operations_local` and `spans_local` instead of the public tables. In a replicated or `Distributed` deployment, run the export once per shard on an up-to-date replica and keep the exports separate by shard. Verify the backup before proceeding.

For single-node deployments using `AggregatingMergeTree` without a `Distributed` table, edit the saved `CREATE TABLE` statement before dropping anything. Change only `ORDER BY` to `(service_name, span_kind, name)` and keep all other clauses, including any custom `storage_policy`. After verifying the backup, drop the view and table:

```sql
DROP VIEW IF EXISTS operations_mv;
DROP TABLE IF EXISTS operations;
```

Run the edited `CREATE TABLE` statement to recreate `operations`, then recreate the materialized view:

```sql
CREATE MATERIALIZED VIEW IF NOT EXISTS operations_mv TO operations AS
SELECT
    name,
    kind AS span_kind,
    service_name
FROM spans
GROUP BY
    service_name,
    name,
    kind;
```

Restore the saved tuples into `operations (service_name, name, span_kind)`.

For replicated or `Distributed` deployments, use `operations_local` and `spans_local` in the `Distributed` layout, or `operations` and `spans` otherwise. The view is always named `operations_mv`. Complete each DDL step on all nodes before starting the next. With an `Atomic` database, run the statements on each node, except when using the cluster-wide `CREATE TABLE` described above. With a `Replicated` database, submit each DDL statement once to the database and verify it has taken effect on all nodes before proceeding. Jaeger does not emit `ON CLUSTER` DDL.

1. Drop `operations_mv` with `DROP VIEW IF EXISTS operations_mv`.
2. Drop the storage table with `DROP TABLE IF EXISTS operations_local SYNC` (or `DROP TABLE IF EXISTS operations SYNC` without the `Distributed` layout). When reusing the Keeper path for a replicated table, wait for the synchronous drops to finish on every replica before recreating the table anywhere. Otherwise old metadata in Keeper can reject the new sorting key.
3. Recreate the storage table from its saved definition with `ORDER BY (service_name, span_kind, name)`. Preserve the existing engine and any configured Keeper path and replica arguments. If the original DDL used `ReplicatedAggregatingMergeTree` without arguments, keep that form so ClickHouse uses its defaults.
4. Recreate `operations_mv` using the `GROUP BY` in the snippet above. In the `Distributed` layout, the view must read from `spans_local` and write to `operations_local`.
5. Restore each shard's saved tuples **once per shard**, directly into that shard's rebuilt storage table (`operations_local` in the `Distributed` layout). For a replicated storage table, confirm the replicas in each shard share the expected Keeper path before restoring on one replica; the inserted rows replicate within the shard.

Verify that the restore succeeded before resuming ingestion. Operation names absent from both sources at export time cannot be recovered by the rebuild or by rolling back the Jaeger binary.

### `trace_id_timestamps`

Stores `min(start_time)` and `max(start_time)` per `trace_id`, keyed on `trace_id`.

DDL: [`create_trace_id_timestamps_table.sql`](../../internal/storage/v2/clickhouse/sql/create_trace_id_timestamps_table.sql), populated by [`create_trace_id_timestamps_mv.sql`](../../internal/storage/v2/clickhouse/sql/create_trace_id_timestamps_mv.sql).

This table exists to make the search → fetch handoff cheap. `FindTraceIDs` returns each matching trace ID together with an optional `(start, end)` time range — documented in the v2 reader API as "an optimization hint for some storage backends that can perform more efficient queries when they know the approximate time range." The hint is optional, but populating it lets `GetTraces` skip a large amount of work on the ClickHouse backend specifically:

* **Partition pruning.** `spans` is partitioned by `toDate(start_time)`. Without a time bound, `GetTraces` has to consult every partition still on disk; with one, it touches only the days the trace actually spans (typically one, occasionally two).
* **Primary-key range narrowing.** `spans` is sorted by `(service_name, name, toDateTime(start_time))`. A time range lets the engine restrict the granules it considers within each partition before the `bloom_filter` on `trace_id` is even consulted.

Computing those bounds inside `FindTraceIDs` on the fly would be expensive — `min`/`max` of `start_time` over the matching spans of every candidate trace would scan a large slice of the search window. Instead, the search runs against `spans` to get the candidate trace IDs, then `LEFT JOIN`s `trace_id_timestamps` to attach the precomputed bounds:

The join is cheap because the candidate set is bounded by the search depth (typically a few hundred IDs) and `trace_id_timestamps` is keyed on `trace_id`. If the materialized view hasn't yet observed a freshly-ingested trace, the `LEFT JOIN` simply yields `NULL` bounds and `GetTraces` falls back to the unbounded `bloom_filter` lookup — correct, just slower.

### `attribute_metadata`

Populates the query-time attribute-resolution path. The schema, the role it plays during search, and the rationale for splitting events/links into separate materialized views are covered in [Resolving Attributes at Query Time](#resolving-attributes-at-query-time).

### `dependencies`

A simple `MergeTree` table holding precomputed service-dependency graphs as JSON, partitioned by day on `timestamp`. Populated externally (e.g., by a scheduled job) rather than by a materialized view.

DDL: [`create_dependencies_table.sql`](../../internal/storage/v2/clickhouse/sql/create_dependencies_table.sql).

---

## Consequences

### Positive

* **Search-optimized layout.** Filters on service, operation, and time range are direct primary-key lookups, satisfying the latency target for the dominant interaction.
* **Compact storage.** The `Nested`-based attribute layout, combined with column-oriented compression, delivers high compression ratios on real trace data.
* **Background-driven derived state.** All ancillary tables (`services`, `operations`, `trace_id_timestamps`, `attribute_metadata`) are maintained by materialized views; the writer only inserts into `spans`.
* **Cheap attribute resolution.** The `attribute_metadata` table lets the query builder resolve user-supplied string filters to the correct typed columns and levels without ever scanning `spans`.
* **TTL-driven retention.** Retention is enforced by ClickHouse during background merges; no separate cleanup process is needed.

### Negative / Limitations

* **Trace retrieval is slower than search.** Sorting `spans` by `(service_name, name, start_time)` means spans for a single trace are scattered across the keyspace. `GetTraces` cannot use the primary-key index and instead relies on the `bloom_filter` on `trace_id` plus the time-bounds hint from `FindTraceIDs` to skip granules. This is a deliberate trade-off — the search path benefits much more from primary-key alignment than the retrieval path loses from it — but it does mean retrieval latency is higher than a `trace_id`-sorted layout would deliver.
* **Search depends on a derived table for fast follow-up reads.** `FindTraceIDs` joins against `trace_id_timestamps` to populate the optional time-bounds hint on each result. If the materialized view falls behind under sustained heavy load, freshly-ingested traces come back with `NULL` bounds and the subsequent `GetTraces` call falls back to an unbounded `bloom_filter` scan — correct, but slower until the view catches up.
* **Attribute filters cost more than flat-column filters.** Because attribute keys aren't fixed up-front, every key shares one `Nested` column per type. Filtering by an attribute therefore turns into an `arrayExists(...)` over that row's `Nested` slice rather than a direct comparison on a dedicated column. ClickHouse runs `arrayExists` per row, so it can't be SIMD-vectorized or skip-indexed the way a flat column can. In practice the cost is small (the arrays are short and heavily compressed, and earlier filters usually shrink the row set first), but it is strictly more work than filtering on a dedicated column would be.
* **No TTL on the small derived tables.** Only `spans` and `trace_id_timestamps` carry a TTL. `services`, `operations`, `attribute_metadata`, and `dependencies` accumulate one row per unique entry indefinitely, so a service or attribute key that permanently disappears from the workload will leave a stale row behind.
* **Single-node benchmarks.** The benchmarks in this document were run on a single ClickHouse node. The schema itself is created with either engine family: `create_schema: true` requires a `table_engine` block naming `merge_tree` for local tables or `replicated` for `ReplicatedMergeTree` and `ReplicatedAggregatingMergeTree` tables, and the factory composes the engine per table from that choice (RFC 0017 §5.5). A cluster with more than one replica needs `replicated`, because a local table holds only the rows its own server received.
