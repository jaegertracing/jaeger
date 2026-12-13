## Clickhouse

### Differences from the implementation in [otel collector contrib](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/exporter/clickhouseexporter)

#### Trace Storage Format

The most significant difference lies in the handling of **Attributes**. In the OTel-contrib implementation, everything within the Attributes is converted to [strings](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/80b3df26b7028a4bbe1eb606a6142cd4df9c3c74/exporter/clickhouseexporter/internal/metrics_model.go#L171-L177):

```golang
func AttributesToMap(attributes pcommon.Map) column.IterableOrderedMap {
	return orderedmap.CollectN(func(yield func(string, string) bool) {
		for k, v := range attributes.All() {
			yield(k, v.AsString())
		}
	}, attributes.Len())
}
```

The primary reason for this is that it leads to the loss of the original data types and \~\~cannot be used directly as query parameters\~\~ (Clickhouse provides casting functions). For example, if an attribute has an `int64` value, we might want to perform the following operation:

```sql
SELECT * FROM test WHERE resource.attributes['container.restart.count'] > 10
```

To address the above issues, the following improvements have been implemented:

  * Instead of directly using a Map for storage, the key and value are split into two separate arrays.
  * More Columns are used to store values of different types:
      * For basic types like bool, double, int, and string, corresponding type array columns are used for storage: `Array(Int64)`, `Array(Bool)`, etc.
      * For complex types like slice and map, they are serialized into JSON format strings before storage: `Array(String)`.

The `Value` type here actually refers to the `pdata` data types from the `otel-collector` pipeline. In our architecture, the `value_warpper` is responsible for wrapping the Protobuf-generated Go structures (which are the concrete implementation of `pdata`) into the `Value` type. Although `pdata` itself is based on the OTLP specification, encapsulating it into `Value` via the `value_warpper` creates a higher-level abstraction, which presents some challenges for directly storing `Value` in ClickHouse. Specifically, when deserializing `Slice` and `Map` data contained within the `Value`, the fact that JSON cannot natively distinguish whether a `Number` is an integer (`int`) or a floating-point number (`double`) leads to a loss of type information. Furthermore, directly handling the potentially dynamically nested `pdata` structures within the `Value` can also be quite complex. Therefore, to ensure the accuracy and completeness of data types in ClickHouse, and to effectively handle these nested telemetry data, we need to convert the `pdata` data inside `Value` into the standard `OTLP/JSON` format for storage.

#### Data Read and Write Methods

The OTel-contrib implementation uses `database/sql` for writing data. Using the provided generic interface is unnecessary; using the client provided by Clickhouse is a better choice.
For write operations, `ch-go`'s `chpool` is used in batch mode. For read operations, `clickhouse-go` is used.

### Distributed layout

A `table_engine.cluster` block, beside `merge_tree` or `replicated`, additionally shards the
schema across a named ClickHouse cluster. See
[RFC 0022 §6](../../../../docs/rfc/0022-clickhouse-schema-migrations.md#6-cluster-setups) for
the full set of cluster setups this selects and the ClickHouse administrator steps each
requires; this is a summary.

```yaml
table_engine:
  replicated: {}
  cluster:
    name: my_cluster
```

Setting `cluster` creates every table twice: once under its name with a `_local` suffix as
the storage table, using the engine `table_engine` otherwise selects, and once under the
public name as a `Distributed` table over the storage table, with a sharding key for each
table whose rows belong to one trace or one point in time. Application reads and writes
against the public name are routed and fanned out across the cluster's shards. Materialized
views attach to the storage tables, never to a `Distributed` table.

Jaeger inserts with the ClickHouse default for `distributed_foreground_insert`: a
`Distributed` table acknowledges an insert once the rows are queued on the node that received
them, and forwards them to their shards in the background, so the rows become readable shortly
after the insert returns. An operator who needs an acknowledged insert to be stored on its
shard sets `distributed_foreground_insert = 1` in the settings profile of the ClickHouse user
that Jaeger connects as, at the price of slower inserts that fail while a shard is unreachable.

A multi-node deployment needs a `Replicated` database: with `create_schema: true`, Jaeger
issues its schema statements once, and the database itself delivers them to every node. An
`Atomic` database delivers nothing to other nodes, so `cluster` with an `Atomic` database and
`create_schema: true` is only correct on a single node; a genuine multi-node `Atomic`
deployment needs `create_schema: false`, with the operator running the rendered statements on
every node directly. The named cluster in `remote_servers` must also set
`internal_replication: true` when `replicated` is used with `cluster`; without it, each
replica of a shard keeps a copy of every insert in addition to the one replication makes, so
rows are stored once per replica rather than once per shard.

`merge_tree` with `cluster` is accepted, with a startup warning: this shards without
replicas, so the data has no second copy, and a node that is down affects every shard, not
only its own.

### Idempotent writes

The `tracestore.Writer` contract says that `WriteTraces` is idempotent, and a collector can
receive the same batch twice: an exporter retries after an ambiguous error, and a batch that
failed halfway is retried whole.

The `spans` table is a `ReplacingMergeTree` (or `ReplicatedReplacingMergeTree`, or a
`Distributed` table over one), sorted by `(service_name, name, toDateTime(start_time),
trace_id, id, span_hash)`. `span_hash` is a 128-bit hash of the whole span row, computed by
the writer. A retried span has the same hash and the same sort key, so the engine collapses
it on merge; two spans that share a span ID but differ in content (a client and a server span
of one request) have different hashes and stay apart. Reads carry `FINAL` to see the
collapsed rows before a merge runs.

Insert-block deduplication is not a substitute. ClickHouse matches an insert block by its
hash or `insert_deduplication_token` against a finite window: the same spans in another batch
boundary, a partial-batch retry, or a retry after the window are not matched, and a token
reused for different content silently drops the second block.

### Upgrading an existing schema

`create_schema` only creates missing tables (`CREATE TABLE IF NOT EXISTS`); it never
converts an existing one. A table created by an earlier version stays a plain `MergeTree`
without `span_hash`.

* **Reading** keeps working. At startup the backend probes whether the `spans` table
  accepts `FINAL` (see below) and leaves it out when the engine does not support it. The
  backend logs a warning, and retried writes are stored more than once until the table is
  migrated.
* **Writing** needs the `span_hash` column. A writer against an old table fails on insert
  with an unknown-column error, so migrate before upgrading the collectors.

The probe is `SELECT 1 FROM spans FINAL LIMIT 0`: it reads no rows, but ClickHouse validates
`FINAL` against every table the query reaches, so it also covers a `Distributed` table whose
storage table exists only on remote shards. A result that is neither success nor
`ILLEGAL_FINAL` stops startup, because the backend will not guess whether deduplication is
available.

The migration needs a maintenance window at least for the final swap. The copy can run
while the deployment is up, but the collectors must be stopped before the swap so no span is
written to the table that is being renamed. The window is as long as the copy and the
verification, not the whole retention period.

1. Create the new tables with the current schema, in the same database and under the same
   names plus a suffix, or in a scratch database and then move them. The DDL is what
   `create_schema: true` renders against an empty database.
2. Copy the rows. `span_hash` is not selected, so the per-row default gives every old row
   its own hash and no two old spans collapse:
   `INSERT INTO spans_new SELECT *, reinterpretAsFixedString(generateUUIDv4()) FROM spans`.
3. Verify the copy before the swap: the row count of `spans_new` must equal the row count of
   `spans`, and `SELECT count() FROM spans_new FINAL` must be at least the number of distinct
   spans you expect. Read one known trace ID from each table and compare it.
4. Stop the collectors. Drop the materialized views, swap the tables, and start Jaeger with
   `create_schema: true` so it recreates the views over the new table:
   `RENAME TABLE spans TO spans_old, spans_new TO spans`.
5. Restart every Jaeger query process. A query process probes the `spans` table only at
   startup, so a process that started before the swap keeps omitting `FINAL` and can return
   duplicate rows for retried spans. The metric backend is a query process too.
6. Validate after the swap: write one trace, read it back, and confirm that
   `SELECT count() FROM spans FINAL` does not grow when the same trace is written again.

Under the Distributed layout, repeat the swap for `spans_local` on every shard and recreate
the public `Distributed` tables, because a `Distributed` table mirrors the storage table's
columns at creation time. Existing duplicates are not removed by the copy; only writes after
the migration are deduplicated.

**Rollback.** There are two different rollbacks:

* *Binary rollback* keeps the migrated schema and runs the previous Jaeger release against
  it. This is safe: the old binary ignores `span_hash` and reads the table, and its writes
  get the per-row default. It does not deduplicate, and its rows are never collapsed, so
  duplicate spans can reappear until the binary is upgraded again. A query process of the
  old release also does not use `FINAL`.
* *Schema rollback* restores `spans_old`, and it must not be a plain reverse rename once
  new spans have been written: those rows live in the table now called `spans_old` after
  the rename and would become invisible. Stop all writers, copy the rows written since the
  migration from the current `spans` back into the pre-migration table (matching its
  columns explicitly), verify the counts, and only then rename the tables back and recreate
  the views. Keep the replacement table until that recovery is verified.

A failed copy is harmless: the pre-migration table is untouched, so drop the partly filled new table and retry. `RENAME TABLE a TO b, c TO d` is atomic, so a failed swap changes neither table.

### Attribute layout

The `spans` table stores the attributes of each level in typed groups, such as `str_attributes` and `resource_int_attributes`. The `attribute_layout` setting selects the ClickHouse type of every group:

| `attribute_layout` | Type of a group | Equality search |
| --- | --- | --- |
| `nested` (default) | `Nested(key String, value T)`, which is two parallel arrays | `arrayExists` over the keys and the values |
| `map` | `Map(String, T)` | `mapContains(group, key) AND group[key] = value` |

The setting changes how ClickHouse stores and searches the groups, and nothing else. A trace read from a table in either layout is the same, including the order of its attributes, and hoisted attributes work in both. The `map` layout is experimental.

Three properties of the setting matter to an operator:

- The layout belongs to the table. `create_schema` creates a new table in the configured layout and leaves an existing table as it is, and the backend does not convert spans from one layout to the other. At startup the backend reads the layout of the `spans` table and refuses to start when it differs from `attribute_layout`. A deployment that changes the layout therefore creates its tables again, for example in a new database, and the spans of the old tables are not searched from the new ones.
- Every backend entry that opens the database states the layout. A ClickHouse entry under `metric_backends` reads the same `spans` table and runs the same check, so it needs the same `attribute_layout` as the entry under `backends`.
- If a span carries the same key twice in one typed group, which OTLP forbids, a search in the `map` layout compares the first value only, and a search in the `nested` layout matches either value. Both layouts store and return both values.

### Hoisted attributes

A deployment can copy attributes that it searches often into dedicated columns of the `spans` table. The backend calls such an attribute "hoisted". Each entry of `hoisted_attributes` names one attribute by its key, level and stored type, and the column that receives the copy:

```yaml
hoisted_attributes:
  - key: gen_ai.request.model
    level: span
    type: string
    column: gen_ai_request_model
  - key: gen_ai.usage.input_tokens
    level: span
    type: int
    column: input_tokens
    codec: ZSTD(3)
```

| Field | Values | Meaning |
| --- | --- | --- |
| `key` | any non-empty string | The attribute key. It is an opaque string, never a column name or an expression. |
| `level` | `span`, `resource` | Where the attribute is stored. |
| `type` | `string`, `int`, `double`, `bool` | The stored type of the attribute. It selects the typed group to copy from and converts nothing: a value stored under the same key with another type is not copied. The same key may be listed once per type. |
| `column` | `[a-z][a-z0-9_]*` | The name of the dedicated column. It must not be a column the table already has. |
| `codec` | `ZSTD(1)` to `ZSTD(22)` | Optional compression codec of the column. The default is `ZSTD(1)`. |

The column is `MATERIALIZED`: ClickHouse computes it from the typed attribute group when a span is inserted. Its type is `Nullable`, so a span without the attribute holds `NULL` and not zero, `false` or an empty string. The typed groups stay the source of the attribute; a trace is still read from them, and `attribute_metadata` still records the attribute.

An equality search on a hoisted attribute compares the column instead of scanning the key and value arrays, in both the tag search and the structured filter. The same key at another level or with another type, and every attribute that is not hoisted, is searched as before. The copy costs the storage of a second copy of the value and the CPU to compute it on insert.

Three properties of the column matter to an operator:

- The column shares the `spans` table with the backend's own columns and has no prefix. If a later release adds a column with the same name, the backend refuses to start and names the entry; the remedy is to remove the hoisted attribute and add it under another name, as described below. A name derived from the attribute key, such as `gen_ai_request_model`, is unlikely to collide.
- If a span carries the same key twice in one typed group, which OTLP forbids, the column holds the first value, and a search for the second finds the span only when the attribute is not hoisted.
- The backend creates no index on the column. An operator who wants granule pruning adds a skip index (`bloom_filter`, `minmax`, or another type that suits the values) and materializes it for existing parts.

#### Adding a hoisted attribute to an existing table

With `create_schema: true`, a table that the backend creates has the columns. `CREATE TABLE IF NOT EXISTS` never changes an existing table, so on an existing table, and always with `create_schema: false`, the operator adds each column before the entry goes into the configuration:

```sql
ALTER TABLE spans ADD COLUMN IF NOT EXISTS input_tokens Nullable(Int64)
    MATERIALIZED if(has(int_attributes.key, 'gen_ai.usage.input_tokens'),
                    int_attributes.value[indexOf(int_attributes.key, 'gen_ai.usage.input_tokens')],
                    NULL)
    CODEC(ZSTD(3));
```

At startup the backend reads every configured column from `system.columns` and refuses to start when a column is missing or its type, expression or codec differs from what the configuration renders. The error for a missing column contains the exact `ALTER TABLE` statement to run. The check runs at startup and does not validate every configured server. The backend assumes that every server listed under `addresses` holds the same schema, the hoisted columns included, so the operator runs the `ALTER` on each of them; after a failover to a server without the column, searches for the attribute fail.

Parts written before the `ALTER` do not store the column, and ClickHouse computes it from the attribute groups each time such a part is read, which returns correct results at the old cost. To store the column in existing parts, run the mutation and wait for it to finish:

```sql
ALTER TABLE spans MATERIALIZE COLUMN input_tokens;
SELECT mutation_id, parts_to_do, is_done FROM system.mutations WHERE database = currentDatabase() AND table = 'spans' AND NOT is_done;
```

The backend never starts this mutation itself.

#### Hoisted attributes in the Distributed layout

With a `table_engine.cluster` block, `spans` is a `Distributed` table and the rows are stored in `spans_local` on each shard. A search on a hoisted attribute goes to the `Distributed` table, which forwards it to `spans_local`, so both tables need the column on every node. The statements above name only `spans`. If only `spans` has the column, every search on the attribute fails on the shards with `UNKNOWN_IDENTIFIER` (code 47).

When `spans` is a `Distributed` table, the startup check therefore reads the column from both `spans_local` and `spans`, and its error gives an `ALTER TABLE` statement for each table that lacks the column. The check reads both tables on the server it connects to, not on every shard. The check finds the storage table by the name `spans_local` on that server. If the server has no table of that name, because an operator created the storage table under another name or the server holds only the `Distributed` table, the check reads `spans` alone. In both cases the check cannot see the storage table, so a storage table without the column lets the backend start, and every search on the attribute fails.

The operator adds the column to both tables with the same definition:

```sql
ALTER TABLE spans_local ADD COLUMN IF NOT EXISTS input_tokens Nullable(Int64)
    MATERIALIZED if(has(int_attributes.key, 'gen_ai.usage.input_tokens'),
                    int_attributes.value[indexOf(int_attributes.key, 'gen_ai.usage.input_tokens')],
                    NULL)
    CODEC(ZSTD(3));
ALTER TABLE spans ADD COLUMN IF NOT EXISTS input_tokens Nullable(Int64)
    MATERIALIZED if(has(int_attributes.key, 'gen_ai.usage.input_tokens'),
                    int_attributes.value[indexOf(int_attributes.key, 'gen_ai.usage.input_tokens')],
                    NULL)
    CODEC(ZSTD(3));
```

How a statement reaches every node depends on the database. A `Replicated` database executes a statement that one node receives on all of its nodes, and it rejects `ON CLUSTER` (code 80), so the operator sends each statement as written to one node. An `Atomic` database delivers nothing, so the operator adds `ON CLUSTER my_cluster` after the table name, which executes the statement on every node of the cluster.

The mutation that stores the column in existing parts runs on `spans_local` only, because a `Distributed` table stores no parts and rejects a mutation with `NOT_IMPLEMENTED` (code 48). It reaches the nodes the same way as the statements above. Each node records its own mutation, so the progress query reads `system.mutations` on all of them:

```sql
ALTER TABLE spans_local MATERIALIZE COLUMN input_tokens;
SELECT hostName(), mutation_id, parts_to_do, is_done FROM clusterAllReplicas('my_cluster', system.mutations) WHERE database = currentDatabase() AND table = 'spans_local' AND NOT is_done;
```

#### Removing or changing a hoisted attribute

Removing an entry from the configuration makes searches use the typed groups again. The column stays in the table until the operator drops it, and the drop comes after every Jaeger instance whose configuration lists the entry has restarted without it. An instance checks its columns only at startup, so one that still runs with the entry keeps searching the column, and its searches for that attribute fail once the column is gone.

In the Distributed layout the operator drops the column from both `spans` and `spans_local`.

Changing the key, level, type or codec of an entry is a schema change, and the startup check refuses a column that does not match its entry. A running instance does not repeat the check, so the steps go in this order:

1. Remove the entry and restart every instance whose configuration lists it.
2. Drop the column and add it again with the new definition.
3. Restore the entry with the new definition and restart the instances.

An instance that kept the old entry while the column was reassigned to another key or level would search the new attribute under the old key and return wrong results without an error. Adding the changed attribute under a new column name is the safer path: an instance with the old entry keeps searching the old column and stays correct, and the old column is dropped once no instance lists it.
