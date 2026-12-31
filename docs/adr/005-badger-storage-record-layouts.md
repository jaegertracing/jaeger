# Badger Storage Record Layouts

* **Status**: Documented existing implementation
* **Date**: 2026-03-12; extended 2026-10-30 for operation span kinds

## Context

Jaeger supports [Badger](https://github.com/dgraph-io/badger) as an embedded, local key-value store backend. Badger is primarily intended for all-in-one deployments where a lightweight storage solution is desirable without an external database dependency. Because Badger is a generic sorted key-value store, Jaeger must impose its own logical record structure on top of it.

This ADR documents the record layouts used in the Badger storage implementation as they exist today, covering key formats, value formats, and the overall design rationale. The intent is to make the storage design visible to contributors and to serve as a reference when reasoning about query behavior or considering future changes.

The implementation lives in:
- [`internal/storage/v1/badger/spanstore/writer.go`](../../internal/storage/v1/badger/spanstore/writer.go) — key generation and span writes
- [`internal/storage/v1/badger/spanstore/reader.go`](../../internal/storage/v1/badger/spanstore/reader.go) — query execution and span reads
- [`internal/storage/v1/badger/spanstore/cache.go`](../../internal/storage/v1/badger/spanstore/cache.go) — in-memory service/operation cache
- [`internal/storage/v1/badger/samplingstore/storage.go`](../../internal/storage/v1/badger/samplingstore/storage.go) — sampling data storage
- [`internal/storage/v1/badger/config.go`](../../internal/storage/v1/badger/config.go) — configuration and defaults

### Design Principles

All keys are encoded in **big-endian** byte order. This ensures that integer values sort lexicographically in the same order as their numeric values, which is a prerequisite for the range-scan and reverse-iteration queries used throughout the implementation.

All span-related records (primary span records and all secondary indexes) share a common property: **the most significant bit of the first byte is always set** (`0x80` or higher). This cleanly separates span data from sampling data (prefixes `0x08` and `0x09`) in the keyspace.

A single Badger database instance holds all record types. There is no separate "index store" — different logical tables are distinguished solely by the prefix byte of their keys.

---

## Record Layouts

### Key Prefix Summary

| Record type            | Prefix byte | Used by          |
|------------------------|-------------|------------------|
| Span (primary record)  | `0x80`      | Span store       |
| Service name index     | `0x81`      | Span store       |
| Operation name index   | `0x82`      | Span store       |
| Tag index              | `0x83`      | Span store       |
| Duration index         | `0x84`      | Span store       |
| Throughput             | `0x08`      | Sampling store   |
| Probabilities/QPS      | `0x09`      | Sampling store   |

---

### 1. Primary Span Record (`0x80`)

Each span is stored as a single key-value entry.

**Key** (33 bytes, fixed size):
```
[0x80][traceID.High: 8B][traceID.Low: 8B][startTime: 8B][spanID: 8B]
```

- `traceID.High` and `traceID.Low` — the 128-bit trace ID split into two `uint64` values
- `startTime` — `uint64`, microseconds since Unix epoch (via `model.TimeAsEpochMicroseconds`)
- `spanID` — `uint64`

**Value**: the serialized span, encoded as either:
- Protobuf (`proto.Marshal`, encoding type `0x02`) — the default
- JSON (`json.Marshal`, encoding type `0x01`) — available as an alternative

**`UserMeta` byte**: stores the encoding type in the lower 4 bits. Reads use `item.UserMeta() & 0x0F` to determine how to deserialize the value.

**TTL**: all entries expire after the configured span TTL (default 72 hours). The expiry is set as `uint64(time.Now().Add(ttl).Unix())` (seconds since Unix epoch) in the Badger entry's `ExpiresAt` field.

**Sorting behavior**: because all three components after the prefix byte are encoded in big-endian, all spans belonging to the same trace cluster together, and within a trace they are sorted by start time and then span ID. This allows `GetTrace` to retrieve all spans of a trace via a single prefix scan without any additional filtering.

---

### 2. Service Name Index (`0x81`)

An index entry is written for each span, keyed by the service name of the span's process.

**Key** (variable size):
```
[0x81][serviceName: variable][startTime: 8B][traceID.High: 8B][traceID.Low: 8B]
```

- `serviceName` — UTF-8 bytes of the service name, no length prefix or separator
- `startTime` — `uint64`, microseconds since Unix epoch
- `traceID` — the 16-byte trace ID (High then Low, big-endian)

**Value**: empty (`nil`)

**Purpose**: enables scanning all trace IDs associated with a given service within a time range. The reader seeks to `[0x81][serviceName]` and iterates in reverse (latest first), extracting the trailing 16 bytes of each key as the trace ID.

**TTL**: the later of the existing service entry's expiry and the merged operation entry's expiry. Zero means no expiry and takes precedence over finite expiries. This keeps the service discoverable while any operation sharing this service-index key remains unexpired.

---

### 3. Operation Name Index (`0x82`)

An index entry is written for each span, keyed by the concatenation of service name and operation name.

**Key** (variable size):
```
[0x82][serviceName + operationName: variable][startTime: 8B][traceID.High: 8B][traceID.Low: 8B]
```

- `serviceName + operationName` — the two strings concatenated directly, no separator

**Value**: versioned list of splits, one per service/operation split of the key:
```
[version: 1B = 0x01]
repeated: [serviceLength: 4B][expiresAt: 8B][kindCount: 4B]
          repeated kindCount: [kindLength: 4B][spanKind: kindLength bytes]
```

All integers are big-endian. Splits are sorted by `serviceLength` and appear once. Kinds in a split are distinct and sorted by their raw string bytes. The first span-level `span.kind` tag supplies the kind; non-string values use `KeyValue.AsString()`. An absent or empty tag is encoded as a zero-length kind. Legacy entries with `nil` values mean the historical kinds are unknown. When a new write merges with a legacy entry, it is kept as the unknown split (`serviceLength = 0xFFFFFFFF`, no kinds, sorted last) with the old entry's expiry. A value that cannot be decoded is replaced the same way, so the write never drops the span.

**Purpose**: enables finding trace IDs for a specific service + operation pair within a time range and rebuilding operation/kind discovery after restart. Trace searches still read only the unchanged keys, so older readers can search entries with the new values.

**Note**: because the service name and operation name are concatenated without a separator, a service named `"foo"` with operation `"bar"` produces the same prefix as a service named `"foobar"` with operation `""`. Exact-prefix checks reject longer concatenations but cannot distinguish two service/operation combinations with the same concatenation. `serviceLength` records which split wrote each part of the value. A write for one split keeps the other splits with their own kinds and expiry, so both operations stay discoverable. Prefill loads only the split whose `serviceLength` matches the service being loaded. The unknown split lists the operation name for every matching service prefix, as before, without kinds or changes to the service's expiry. Trace searches still match both splits.

**TTL and collisions**: the key has no span ID, so a transaction merges all kinds of a split at the same key and retains the split's later expiry, with zero meaning no expiry. The key's Badger expiry is the latest split expiry, and expired splits are dropped on rewrite. The write also extends the corresponding service entry from its own split when necessary. Conflicting transactions retry from a fresh read. Caches update only after a successful commit and never shorten an existing expiry. One expiry covers a split's kind set, so a kind may remain discoverable after its own spans expire.

---

### 4. Tag Index (`0x83`)

For each searchable tag key-value pair associated with a span, a separate index entry is written. Tags are indexed from three sources: `span.Tags`, `span.Process.Tags`, and `log.Fields` for each log entry.

**Key** (variable size):
```
[0x83][serviceName + tagKey + tagValue: variable][startTime: 8B][traceID.High: 8B][traceID.Low: 8B]
```

- `serviceName + tagKey + tagValue` — all three strings concatenated directly, no separators
- Tag values are converted to their string representation via `kv.AsString()` before being embedded in the key

**Value**: empty (`nil`)

**Purpose**: enables finding trace IDs for spans that carry a specific tag key-value pair within a given service.

**TTL**: same as the corresponding primary span record.

---

### 5. Duration Index (`0x84`)

One index entry is written per span, encoding the span's duration.

**Key** (variable size, fixed numeric portion):
```
[0x84][duration: 8B][startTime: 8B][traceID.High: 8B][traceID.Low: 8B]
```

- `duration` — `uint64`, span duration in microseconds (via `model.DurationAsMicroseconds`)
- `startTime` — `uint64`, microseconds since Unix epoch
- `traceID` — 16-byte trace ID

**Value**: empty (`nil`)

**Purpose**: enables range scans over span duration. A duration query scans forward from `[0x84][minDuration]` to `[0x84][maxDuration]`, collecting trace IDs. The result is used as a hash-set filter (`hashOuter`) that is intersected with results from other indexes before final trace retrieval.

**Key design rationale**: by placing `duration` before `startTime`, all keys for a given duration value are contiguous in the sorted keyspace, making range scans efficient. The time range filter is applied as a secondary check during the scan.

**TTL**: same as the corresponding primary span record.

---

### 6. Sampling Throughput Record (`0x08`)

Written by the adaptive sampling component to record observed request throughput.

**Key** (16 bytes allocated, 9 bytes used):
```
[0x08][startTime: 8B][0x00 × 7]
```

- `startTime` — `uint64`, microseconds since Unix epoch
- The remaining 7 bytes of the 16-byte allocation are implicitly zero

**Value**: JSON-encoded `[]*model.Throughput`

**No TTL**: sampling entries do not have an explicit expiry set via Badger's `ExpiresAt`. Cleanup relies on explicit deletion or Badger's value-log GC.

---

### 7. Sampling Probabilities/QPS Record (`0x09`)

Written by the adaptive sampling component to record computed sampling probabilities and QPS estimates.

**Key** (16 bytes allocated, 9 bytes used):
```
[0x09][startTime: 8B][0x00 × 7]
```

**Value**: JSON-encoded `ProbabilitiesAndQPS` struct:
```go
type ProbabilitiesAndQPS struct {
    Hostname      string
    Probabilities model.ServiceOperationProbabilities  // map[service]map[operation]float64
    QPS           model.ServiceOperationQPS             // map[service]map[operation]float64
}
```

**No TTL**: same as throughput records.

---

## Query Execution

The reader builds an *execution plan* that describes how to combine index results:

1. **Duration filter** (if present): scanned via `scanRangeIndex` using the duration index. Results are stored in `plan.hashOuter` (a set of trace IDs) for subsequent intersection.

2. **Index seeks** (service, operation, tags): for each index key prefix derived from the query parameters, `scanIndexKeys` iterates in reverse order (latest first) within the time range, extracting the trailing 16 bytes of each matching key as a trace ID.

   - When multiple index seeks are needed (e.g., tag + operation), all but the last are scanned first and their results are combined via `mergeJoinIds` (a sorted merge intersection). The final seek then filters against this merged set.

3. **Full table scan** (fallback, when no service name is specified): `scanTimeRange` iterates all primary span keys (`0x80` prefix) within the time range, sorted descending by start time.

4. **Trace hydration**: the resulting trace ID list is resolved to full `*model.Trace` objects by prefix-scanning primary span records for each trace ID.

---

## Service and Operation Discovery

Service names and operation names are not queried directly from Badger on every request. Instead, they are maintained in an **in-memory cache** (`CacheStore`) that mirrors the TTL semantics of the underlying index entries:

- `services: map[string]uint64` — maps service name to its expiry time (Unix seconds)
- `operations: map[string]map[tracestore.Operation]uint64` — maps service → (operation name, span kind) → expiry time; zero means no expiry

The cache is populated in two ways:
1. **On write**: after a successful commit, all merged kinds and expiries update the cache. Older cache updates arriving later cannot shorten expiries.
2. **On startup**: the factory completes service and operation prefill once before exposing writers. It scans all unexpired operation entries for legacy, partially known, and invalid values. Read failures or incomplete coverage prevent span-kind queries for that database until a later restart passes the check. The result and entry counts are logged per database; primary and archive stores are independent.

The alpha feature gate `jaeger.badger.operationIndex` is disabled by default. With the gate enabled and startup coverage complete, operation discovery returns distinct name/kind pairs, sorted by name then kind, and applies an optional kind filter. Otherwise it returns distinct names with empty kinds and ignores the filter, preserving legacy behavior. Writers store kinds in both gate states. Readiness is never persisted or reused after rollback or backup restore; legacy entries must expire before a subsequent startup can pass, and rewriting a partial entry keeps its unknown split with the old expiry.

Expired entries are lazily removed from the cache when `GetServices` or `GetOperations` is called.

---

## Storage Configuration

Key operational parameters (from [`config.go`](../../internal/storage/v1/badger/config.go)):

| Parameter              | Default          | Notes                                       |
|------------------------|------------------|---------------------------------------------|
| `TTL.Spans`            | 72 hours         | Expiry for all span-related Badger entries  |
| `Ephemeral`            | `true`           | Uses a temp directory; data lost on restart |
| `SyncWrites`           | `false`          | Async writes for performance                |
| `MaintenanceInterval`  | 5 minutes        | Frequency of value-log GC runs              |
| `MetricsUpdateInterval`| 10 seconds       | Frequency of metric collection              |
| `Directories.Keys`     | `<exe>/data/keys`| Directory for LSM key index (SSD preferred) |
| `Directories.Values`   | `<exe>/data/values` | Directory for value log (HDD acceptable) |

The separation of key and value directories allows placing the key index on faster SSD storage while the value log (which is written sequentially) can reside on slower spinning disk.

---

## Decision

The record layouts described above were chosen to satisfy the following requirements:

1. **Lexicographic range scans**: all time-based queries rely on big-endian encoding of timestamps so that key iteration maps directly to time-range iteration.
2. **Single-instance simplicity**: all record types share one Badger database, distinguished by prefix byte. This avoids the complexity of managing multiple database handles.
3. **Index-only trace searches**: secondary index keys identify traces without reading their values. Service, tag, and duration indexes carry no values; the operation index stores kind sets for discovery. The full span data is fetched from the primary record after the index identifies the relevant trace IDs.
4. **TTL-driven expiry**: Badger's native per-entry TTL mechanism is used for automatic data expiration, eliminating the need for a background deletion job.
5. **Embedded operation**: Badger requires no external process, making the Badger backend suitable for single-binary, all-in-one deployments.

## Consequences

### Positive

- Simple deployment: no external storage infrastructure required.
- Automatic expiry via native Badger TTL.
- Efficient prefix and range scans over sorted keys.
- Duration queries can be intersected with other query criteria (contrast with Cassandra; see [ADR-001](001-cassandra-find-traces-duration.md)).

### Negative / Limitations

- **Not distributed**: Badger is a single-node store. It is not suitable for high-throughput or multi-instance deployments.
- **Legacy span-kind coverage**: older operation entries lack kinds. Without backfill, kind-aware discovery must wait until incomplete entries expire and a startup check passes. New writes do not extend the unknown split. A split's shared expiry can retain kinds longer than their individual spans.
- **String concatenation without separators**: different combinations of service name, operation name, tag key, and tag value can produce identical concatenations. Exact-prefix length checks do not resolve that ambiguity.
- **No dependency index**: the dependency store computes dependency links via a full trace scan on every request rather than maintaining a dedicated index, which may be slow for large datasets.
- **Sampling entries have no TTL**: throughput and probabilities records are not automatically expired and accumulate indefinitely unless explicitly pruned.
- **Ephemeral by default**: the default configuration (`Ephemeral: true`) stores data in a temporary directory that is deleted on process exit, which may surprise users who expect data to persist across restarts.

## References

- [`internal/storage/v1/badger/spanstore/writer.go`](../../internal/storage/v1/badger/spanstore/writer.go) — `createTraceKV`, `createIndexKey`, `WriteSpan`
- [`internal/storage/v1/badger/spanstore/reader.go`](../../internal/storage/v1/badger/spanstore/reader.go) — `FindTraceIDs`, `scanIndexKeys`, `scanRangeIndex`, `scanTimeRange`, `getTraces`
- [`internal/storage/v1/badger/spanstore/cache.go`](../../internal/storage/v1/badger/spanstore/cache.go) — `CacheStore`
- [`internal/storage/v1/badger/samplingstore/storage.go`](../../internal/storage/v1/badger/samplingstore/storage.go) — `createThroughputKV`, `createProbabilitiesKV`
- [`internal/storage/v1/badger/config.go`](../../internal/storage/v1/badger/config.go) — `Config`, `DefaultConfig`
- [Badger documentation](https://dgraph.io/docs/badger/)
- [ADR-001: Cassandra FindTraceIDs Duration Query Behavior](001-cassandra-find-traces-duration.md)
