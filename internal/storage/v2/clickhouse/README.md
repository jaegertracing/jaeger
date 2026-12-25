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
while the deployment is up, but the collectors must be stopped before the swap, and the copy
must be complete as of that moment: a span written after the copy exists only in the old
table and disappears from the public name after the swap. Either stop the collectors before
the copy, or after stopping them — and after draining the Distributed insert queues, see
step 4 — repeat the count check of step 3 and, if it no longer matches, drop `spans_new`
and copy again while the collectors stay stopped. The window is as long as the copy and the
verification, not the whole retention period.

1. Create the new tables with the current schema, in the same database and under the same
   names plus a suffix, or in a scratch database and then move them. The DDL is what
   `create_schema: true` renders against an empty database.
2. Copy the rows. Name the old table's columns explicitly on both sides and leave
   `span_hash` out, so its per-row default gives every old row its own hash and no two old
   spans collapse. Leave out every `MATERIALIZED` column of the new table as well — the
   hoisted attribute columns: ClickHouse rejects explicit values for a `MATERIALIZED`
   column on insert, and recomputes it from the typed attribute groups, which the copy
   does carry:
   `INSERT INTO spans_new (<old columns>) SELECT <old columns> FROM spans`, with
   `<old columns>` naming neither `span_hash` nor a `MATERIALIZED` column.
   Do not use `SELECT *`: the new table has `span_hash` before the hoisted columns, so a
   positional copy would shift the hoisted values into the wrong columns.
   Under the Distributed layout the new tables are `Distributed` tables too, so the
   copy queues inserts on the nodes that received them: after the copy, wait until
   the nodes that received the copy through the `Distributed` `spans_new` table have
   empty insert queues before the count check of step 3, or a queued row can reach
   `spans_new` after the check and be left behind by the swap.
3. Verify the copy before the swap: the row count of `spans_new` must equal the row count of
   `spans`, the set of `id` values of `spans_new` must equal the set of `id` values of
   `spans`, and `SELECT count() FROM spans_new FINAL` must be at least the number of
   distinct spans you expect. Read one known trace ID from each table and compare it.
   The `id` set is the content check: equal row counts do not prove the copy, because
   with TTL enabled the old table can expire a copied row while accepting a different
   span after the copy. If TTL is enabled, wait until no row of either table is
   pending expiry before this check, because a row that expires in the old table
   between the copy and the check makes the sets differ even though the copy is
   correct.
4. Stop the collectors. Under the Distributed layout, stopping them does not drain the
   inserts ClickHouse already acknowledged: a `Distributed` table acknowledges an insert
   once the block is queued on the node that received it, and the block is delivered to
   the shards in the background. On every node that received inserts through the
   `Distributed` `spans` table, wait until that node's queue for the shards is empty
   before the final copy check, or a queued span can reach the old table after the check
   and be left behind by the swap. Then repeat the count check of step 3; if it no longer
   matches, drop `spans_new` and copy again while the collectors stay stopped, and verify
   again. Drop the materialized views, swap the tables, and start Jaeger with
   `create_schema: true` so it recreates the views over the new table. On an
   `Atomic` database, `EXCHANGE TABLES spans AND spans_new` swaps the names
   atomically, after which `spans_new` holds the old table (rename it to
   `spans_old` separately if you want to keep that name). On an `Atomic`
   database the views must also be recreated on every node that ran them:
   that layout keeps `create_schema` disabled and assigns DDL on every node to
   the operator, so starting Jaeger on one node does not recreate the views
   on the others.
   A multi-table `RENAME TABLE spans TO spans_old, spans_new TO spans` is
   not atomic in ClickHouse: it can execute partially, so if you use it,
   inspect the table names afterwards and finish or undo a partial swap
   before starting Jaeger.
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
* *Schema rollback* restores the pre-migration table, and it must not be a plain reverse
  rename once new spans have been written: the rows written since the migration live in the
  replacement table, which a reverse rename would push aside, so they would become
  invisible. Stop all writers, drain the Distributed insert queues as in step 4 above, and
  copy those rows from the replacement table back into a staging table that
  matches the pre-migration table (matching its columns explicitly, leaving out
  `span_hash`, which the restored table does not have, and every `MATERIALIZED`
  column, which ClickHouse recomputes on insert), reading the replacement
  table with `FINAL` so the rows of a retried span collapse to one before
  they are copied, verify the counts and the set of `id` values against the
  rows of the pre-migration table and the replacement table, and only then
  swap the names back (with `EXCHANGE TABLES` where possible) and recreate
  the views. Keep the replacement table until that recovery is verified.
  Restart
  every Jaeger query process after the swap back, before it serves queries again: a
  process that started against the replacement table keeps using `FINAL`, which the
  restored plain `MergeTree` table rejects. Do not resume the current writers against the
  restored table — they write `span_hash`, which it does not have, so their inserts fail.
  Resume only writers that do not write `span_hash`, that is, a release from before the
  migration, or keep the replacement schema instead.

A failed copy is harmless: the pre-migration table is untouched, so drop the partly filled staging table and retry. A multi-table `RENAME` can execute partially, so after a failed swap inspect the table names and finish or undo the swap before starting Jaeger; `EXCHANGE TABLES` is atomic and avoids that.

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

### Attribute metadata

The backend keeps a list of the attribute keys that spans were inserted with. For each key the list holds the type of the values, such as string or int, and the level where the key appears: resource, scope, span, event or link. The list is the `attribute_metadata` table. ClickHouse adds rows to it on every insert through three materialized views: `attribute_metadata_mv`, `event_attribute_metadata_mv` and `link_attribute_metadata_mv`. The views see only the spans that are inserted after the views are created. A key, type and level found only in spans inserted before the views were created is therefore absent from the list.

The `spans` table stores the values of each type in a separate typed group, so a search for a key must know which typed groups to search. When a comparison states the type of its value, such as `eq` with an int, a structured filter takes the typed group from that type and does not use the list. `exists`, `ne` and `not_in` always use the list, and every other comparison uses it when its value is given without a type.

For a comparison that uses the list, the filter looks the key up in it. It then searches the typed groups of the types that the list holds for the key, at the levels that the filter names. `exists`, `ne` and `not_in` test the presence of the attribute in those groups. If the list holds no type for the key at those levels, they have no typed group to test, and the condition matches no span. A filter that negates the condition with `not` then matches every span.

A value given without a type is compared in the group of each listed type, read as that type. The value is read as an int only when it is written as a decimal integer, so the value `200.0` equals a double `200.0` and does not equal an int `200`. Bytes, a map and a slice equal no such value, and an attribute that holds one still counts as present for `exists`, `ne` and `not_in`. When no listed type at the levels that the filter names reads the value, which includes a key that the list does not hold, `eq` and `in` compare the value with the string group at each of those levels.

A key, or one type or level of a key, is missing from the list in two situations:

- The deployment sets `create_schema: false`, and the schema that it manages has the table but not the three views. The list then stays empty. A schema without the table itself fails differently: every search that looks a key up in the list returns an error.
- Only spans older than the views store the key with that type at that level.

A span that stores a key that the list does not hold is therefore found by `eq` and `in` with a value given without a type when the span stores the attribute as a string. It is not found when it stores the attribute as another type, and `exists`, `ne` and `not_in` do not find it at all.

The reader caches the list entry of a key for the time set by `attribute_metadata_cache_ttl`, which is one hour by default. A type at a level that first appears for a key after its entry was cached is not among the groups that the filter takes from the list until the entry expires. During that time `exists`, `ne` and `not_in` do not find a span that holds the key only in the new group, because their presence test reads only the listed groups. A span that also holds the key in a listed group, at another level or in another event or link, passes the presence test. `ne` and `not_in` then return that span even when it holds the excluded value in the new group, because the filter does not compare that group.

The tag search also looks the key up in the list. For a key that the list does not hold, or whose listed types cannot parse the value, the tag search compares the value with the string group at every level. For a key that the list holds, the tag search searches the listed types at every listed level, and the structured filter searches them only at the levels that it names.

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
| `text_index` | `{}` | Optional section that puts a text index on the column, for the `fulltext` and `phrase` operators. It is valid for the type `string` only. See [Text index on a hoisted attribute](#text-index-on-a-hoisted-attribute). |

The column is `MATERIALIZED`: ClickHouse computes it from the typed attribute group when a span is inserted. Its type is `Nullable`, so a span without the attribute holds `NULL` and not zero, `false` or an empty string. The typed groups stay the source of the attribute; a trace is still read from them, and `attribute_metadata` still records the attribute.

An equality search on a hoisted attribute compares the column instead of scanning the key and value arrays, in both the tag search and the structured filter. The same key at another level or with another type, and every attribute that is not hoisted, is searched as before. The copy costs the storage of a second copy of the value and the CPU to compute it on insert.

Three properties of the column matter to an operator:

- The column shares the `spans` table with the backend's own columns and has no prefix. If a later release adds a column with the same name, the backend refuses to start and names the entry; the remedy is to remove the hoisted attribute and add it under another name, as described below. A name derived from the attribute key, such as `gen_ai_request_model`, is unlikely to collide.
- If a span carries the same key twice in one typed group, which OTLP forbids, the column holds the first value, and a search for the second finds the span only when the attribute is not hoisted.
- The backend creates one index on the column, and only on request: the text index of an entry that has a `text_index` section. An operator who wants granule pruning for another kind of search adds a skip index (`bloom_filter`, `minmax`, or another type that suits the values) and materializes it for existing parts.

An instance that serves queries logs the line `hoisted columns that the trace reader searches` when it starts, and an instance that only writes spans does not log it. The `hoisted_columns` field of the line lists every configured column with the attribute that it copies. The `text_index` field of an entry reports whether the configuration declares the index and not whether the table has one, so an index that stays in the table after its section is removed is logged as `false` (see the removal of the index under [Text index on a hoisted attribute](#text-index-on-a-hoisted-attribute)).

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

#### Text index on a hoisted attribute

The `fulltext` operator of a structured filter finds the spans in which the value of an attribute contains every listed word. Without an index, ClickHouse splits into words the value of every span that passes the other conditions of the filter. A hoisted attribute of type `string` can have a text index, which records for each word the rows that contain it, so that ClickHouse reads only the granules that hold the listed words. An entry gets the index with a `text_index` section:

```yaml
hoisted_attributes:
  - key: gen_ai.prompt
    level: span
    type: string
    column: gen_ai_prompt
    text_index: {}
```

The section has no parameters, so it is written `text_index: {}`. `text_index: {enabled: true}` means the same for an operator who prefers to spell it out, and `enabled: false` turns the index off. A bare `text_index:` with no value is read as an absent section: the index is off, and the backend reports no error. The backend refuses to start when an entry of a type other than `string` has the section.

The index is defined on the lowercased column, with the tokenizer that `fulltext` splits a value with:

```sql
INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha')
```

Both parts of the definition are fixed. ClickHouse uses a text index only for a condition on exactly the indexed expression, and `fulltext` reads the lowercased column. An index with another tokenizer splits a value into other words, and `fulltext` then returns other spans than it returns without the index.

The `phrase` operator finds the spans in which the value contains the listed words next to each other and in the listed order. A `phrase` on an attribute whose entry has the section is narrowed by the index too, although ClickHouse answers no `phrase` condition from a text index: the backend sends the `fulltext` condition over the same words together with the `phrase` condition. The index selects the granules that hold every word, and ClickHouse tests the order of the words in those granules only. What this section says about `fulltext` and an index with another tokenizer therefore holds for `phrase` as well.

The index costs the storage of the words of every value, and CPU on every insert into the table.

The index does not serve every text search:

- It narrows a search only when the filter names the level of the attribute, `span` or `resource`, and joins the `fulltext` condition to its other conditions with AND. A filter that names no level searches the attribute at the span level and at the resource level, and an index on the column of one level does not narrow that search. A `fulltext` condition under OR is narrowed only when a text index answers the other operand of the OR too, and a condition under NOT is not narrowed. [RFC 0005 §5.3](../../../../docs/rfc/0005-structured-query-filters.md#53-operators-and-value-typing) states the rule and the tests behind it.
- A `phrase` condition has the same limits, because the index narrows it only through the `fulltext` condition that the backend sends with it.

A search that the index does not narrow reads every value, as it does without the index, and returns the same spans.

With `create_schema: true`, a table that the backend creates has the index. On an existing table, and always with `create_schema: false`, the operator adds the index before the section goes into the configuration, as for the column:

```sql
ALTER TABLE spans ADD INDEX idx_gen_ai_prompt_text lower(`gen_ai_prompt`) TYPE text(tokenizer = 'splitByNonAlpha');
```

At startup the backend looks in `system.data_skipping_indices` for a text index on that expression, under any name, and refuses to start when the table has none, when the index has another tokenizer, or when the index has a `preprocessor` or a `postprocessor` argument. The error for a missing index contains the `ALTER TABLE` statement to run. Either argument can change the words that the index holds, and `fulltext` and `phrase` would then return other spans through such an index than they return without it. The definition that the backend prints has neither argument.

The index covers only the parts that are written after it is added. A search reads every value of an older part and returns correct results. To build the index for the existing parts, run the mutation, which reads the column in every part, and wait for it to finish with the query for `system.mutations` above:

```sql
ALTER TABLE spans MATERIALIZE INDEX idx_gen_ai_prompt_text;
```

The backend never starts this mutation itself.

In the Distributed layout the index goes on `spans_local` on every shard and not on `spans`, because a `Distributed` table stores no rows and has no indexes. The statements above then name `spans_local`, they reach the nodes as the statements for the column do, and the startup check reads the index of `spans_local` on the server it connects to. If that server has no `spans_local` table, the check cannot see the storage table and does not check the index, as it cannot check the column there either. A storage table without the index then lets the backend start, and `fulltext` and `phrase` read every value. A storage table whose index has another tokenizer, a `preprocessor` or a `postprocessor` lets the backend start too, and `fulltext` and `phrase` can then return other spans.

To remove the index, remove the `text_index` section from the configuration and drop the index with `ALTER TABLE spans DROP INDEX idx_gen_ai_prompt_text`. The drop loses no span data, and `fulltext` reads every value again. A release that does not have the `text_index` key refuses a configuration that sets it, so the section is removed before a rollback to such a release. The index can stay in the table, and ClickHouse keeps using it for `fulltext`, because a release that has the `fulltext` operator sends the same condition with or without the key. A `phrase` uses the index only while the entry has the section.

#### Removing or changing a hoisted attribute

Removing an entry from the configuration makes searches use the typed groups again. The column stays in the table until the operator drops it, and the drop comes after every Jaeger instance whose configuration lists the entry has restarted without it. An instance checks its columns only at startup, so one that still runs with the entry keeps searching the column, and its searches for that attribute fail once the column is gone.

In the Distributed layout the operator drops the column from both `spans` and `spans_local`.

Changing the key, level, type or codec of an entry is a schema change, and the startup check refuses a column that does not match its entry. A running instance does not repeat the check, so the steps go in this order:

1. Remove the entry and restart every instance whose configuration lists it.
2. Drop the column and add it again with the new definition.
3. Restore the entry with the new definition and restart the instances.

An instance that kept the old entry while the column was reassigned to another key or level would search the new attribute under the old key and return wrong results without an error. Adding the changed attribute under a new column name is the safer path: an instance with the old entry keeps searching the old column and stays correct, and the old column is dropped once no instance lists it.
