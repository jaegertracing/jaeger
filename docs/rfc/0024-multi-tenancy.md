# RFC 0024: Multi-Tenancy — One Owner for the Tenant List

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-12-11
- **Last Updated:** 2026-12-11
- **Issue:** [#9871](https://github.com/jaegertracing/jaeger/issues/9871)

---

## Abstract

Jaeger separates the data of tenants by a request header, `x-tenant` by default. A server checks the header and puts the tenant into the request context, and a storage backend that supports tenants reads it from there. The configuration of this feature, the `multi_tenancy` block, exists in four places, and none of them is the `jaeger_storage` extension, which builds the storage backends. The memory backend allocates storage per tenant and therefore needs the list of tenants, so the list is pushed from the servers into a backend that may already be running. The write path of the `jaeger` binary never sets a tenant at all.

This RFC gives the `multi_tenancy` block one owner, the `jaeger_storage` extension. The components that receive or send requests take the header name and the list of tenants from that owner, and the storage backends receive the list when they are built. The storage exporter starts to set the tenant on the write path. The memory backend then stores traces for the tenants in the list, and for no other.

## 1. Motivation

### 1.1 How tenancy works today

Tenancy was added in 2022 in [#3688](https://github.com/jaegertracing/jaeger/pull/3688) [\[1\]](https://github.com/jaegertracing/jaeger/pull/3688). Its configuration is the `tenancy.Options` struct [\[2\]](https://github.com/jaegertracing/jaeger/blob/da7e37d63/internal/tenancy/manager.go):

```yaml
multi_tenancy:
  enabled: true
  header: x-tenant        # the default
  tenants: [acme, globex] # optional
```

A `tenancy.Manager` is built from these options. When tenancy is enabled, the `Manager` accepts a request only if the request names a tenant. When `tenants` is not empty, the tenant must also be in that list. An empty list accepts every tenant. That was a deliberate choice in the review of [#3688](https://github.com/jaegertracing/jaeger/pull/3688) [\[1\]](https://github.com/jaegertracing/jaeger/pull/3688): a deployment can validate tenants in a proxy in front of Jaeger, and a list in the configuration would require a restart for each new tenant.

Two kinds of code use the tenant.

**Code at the edge of the process** translates between the header and the request context. The gRPC interceptors and the HTTP handler of `internal/tenancy` reject a request that the `Manager` does not accept, and call `tenancy.WithTenant(ctx, tenant)` for one that it accepts. The gRPC storage client does the reverse and copies the tenant from the context into the header of the outgoing call.

**Storage backends** read the tenant with `tenancy.GetTenant(ctx)`. Only one backend does: the memory store keeps a separate ring buffer of `max_traces` traces for each tenant. Every other backend ignores the tenant.

The `multi_tenancy` block appears in four places:

| Where the block is configured | What uses it |
| --- | --- |
| `extensions.jaeger_query` | the tenancy checks on the query gRPC, HTTP and MCP endpoints |
| `extensions.remote_storage` | the tenancy check on the remote storage gRPC server |
| `extensions.jaeger_storage.backends.<name>.grpc` | the gRPC storage client, to copy the tenant into outgoing calls |
| the configuration file of the `remote-storage` binary | the tenancy check on its gRPC server, and its memory backend |

### 1.2 The tenant list reaches the memory store by a detour

A ring of the memory store costs memory, so the store must not create one for every header value that a client sends. Issue [#9871](https://github.com/jaegertracing/jaeger/issues/9871) [\[3\]](https://github.com/jaegertracing/jaeger/issues/9871) asked for the store to refuse tenancy without a list of tenants, and [#9921](https://github.com/jaegertracing/jaeger/pull/9921) [\[4\]](https://github.com/jaegertracing/jaeger/pull/9921) implemented it. [#10426](https://github.com/jaegertracing/jaeger/pull/10426) [\[5\]](https://github.com/jaegertracing/jaeger/pull/10426) then made the storage extension validate a list that arrives for a memory store which already exists, and fail the start when the list is empty.

In the `jaeger` binary the list is configured on `jaeger_query` and `remote_storage`, and the `jaeger_storage` extension builds the store. The extension builds a backend when the first component asks for it ([ADR-003](../adr/003-lazy-storage-factory-initialization.md)), and that component can be one that has no tenancy configuration, such as `remote_sampling`. The implementation in `jaegerstorage/extension.go` [\[6\]](https://github.com/jaegertracing/jaeger/blob/da7e37d63/cmd/jaeger/internal/extension/jaegerstorage/extension.go) therefore has these parts:

- `ConfigureTenancy` and `SetTenancyOptions`, through which each server hands its tenancy options to the storage extension when it starts.
- A comparison of the lists of two servers that use the same memory backend, which fails the start when they differ.
- `memory.Factory.ApplyTenancy`, which replaces the list of a store that already exists and deletes the traces of the tenants that are not in the new list.
- A type assertion on `*memory.Factory` in the storage extension, which otherwise treats all backends alike.

Each part exists only because the list is configured in one component and needed in another.

### 1.3 The write path sets no tenant

In the `jaeger` binary, spans arrive at a receiver and reach storage through `jaeger_storage_exporter`. Its `WriteTraces` method passes the context to the storage writer unchanged [\[7\]](https://github.com/jaegertracing/jaeger/blob/da7e37d63/cmd/jaeger/internal/exporters/storageexporter/exporter.go). Nothing on that path calls `tenancy.WithTenant`, so the tenant in the context is empty:

- The memory store writes these spans into a ring for the empty tenant. When tenancy is enabled on `jaeger_query`, every query must name a tenant, and the `Manager` never accepts the empty one. The spans are stored and cannot be queried.
- The gRPC storage client has no tenant to copy into the outgoing call, so the remote storage server rejects the call when tenancy is enabled there.

The header itself does arrive. A receiver built on the collector's server configuration copies the request headers into the client metadata of the context when `include_metadata` is set (findings F6a and F6b of Appendix A), and the collector passes that metadata through the pipeline to the exporter (findings F1, F3 and F4). The missing step is the translation of the header into Jaeger's tenant.

## 2. Terms

- **Tenant.** The value of the tenancy header of a request. This RFC keeps the meaning that the code has.
- **Tenant list.** The `tenants` list of the `multi_tenancy` block. It is "open" when the list is empty, which means that every tenant is accepted.
- **Edge component.** A component that translates between the tenancy header and the tenant in the request context. There are four: `jaeger_query` and `remote_storage`, which receive requests from outside the process; the gRPC storage client, which sends them; and, with this RFC, `jaeger_storage_exporter`, which translates on behalf of the receivers of its pipeline.

## 3. Design

### 3.1 The `jaeger_storage` extension owns the tenant list

The `multi_tenancy` block moves to the top level of the `jaeger_storage` extension. It applies to every backend of that extension.

```yaml
extensions:
  jaeger_storage:
    multi_tenancy:
      enabled: true
      tenants: [acme, globex]
    backends:
      some_storage:
        memory:
          max_traces: 100000
```

The storage extension is the right owner for two reasons. It builds the backends, the gRPC storage client among them, so it can pass the tenancy options to a backend as an argument at the moment it builds one. And `jaeger_query`, `remote_storage` and `jaeger_storage_exporter` already depend on it, because each of them obtains its storage from it.

A collector configuration can declare several extensions of one type, such as `jaeger_storage/a` and `jaeger_storage/b`, but Jaeger does not accept that for this extension. The `findExtension` function, through which every component obtains its storage, returns the error "multiple 'jaeger_storage' extensions are configured; declare all storage backends in a single 'jaeger_storage' extension" [\[6\]](https://github.com/jaegertracing/jaeger/blob/da7e37d63/cmd/jaeger/internal/extension/jaegerstorage/extension.go). A process can have several pipelines and several backends, and all of them use the one storage extension. Until milestone M6, a block at the top level of that extension is therefore a block for the process.

The design does not depend on that restriction. The tenant list belongs to a storage extension, and an edge component takes the tenancy options from the extension that its storage comes from. Milestone M6 lets a configuration declare several storage extensions. Each component that uses storage gains an optional `storage_extension` setting, which holds the ID of its extension, such as `jaeger_storage/a`. A component without the setting behaves as before M6: it uses the only storage extension of the process, and in a process that has several it fails with an error that names the setting. `jaeger_query`, `remote_storage` and `remote_sampling` are extensions themselves, and `remote_sampling` uses storage only with an `adaptive` block. Without the setting, each of them that uses storage tells the collector, as before M6, that it starts after the extension with the bare ID `jaeger_storage`. A configuration in which every storage extension has a name, such as `jaeger_storage/a`, therefore has to set the setting on each of them, or the collector rejects the configuration with its own error about the missing `jaeger_storage` extension. Each extension then has its own tenant list and header name, and the only part of this design that changes is the lookup of the extension.

The extension returns the block from a new function, `jaegerstorage.GetTenancyOptions(host)`, and an edge component builds its `tenancy.Manager` from those options. A component that still has a block of its own (section 3.2) calls `jaegerstorage.GetTenancyOptionsWithFallback` with its own block instead, which returns the component's block when the block of the extension is not enabled. M6 replaces both functions with methods of the extension that `GetExtension` returns.

The cost of this choice is that one storage extension, and so until M6 one process, has one tenant list and one header name. Two backends of the same extension cannot have different lists, and the gRPC storage client cannot send the tenant under a different header than the one that `jaeger_query` accepts, which the separate blocks allow today.

### 3.2 Edge components take the tenancy options from the owner

The tenancy checks stay where they are: a request without a valid tenant is rejected at the endpoint that received it, with the status code of that protocol. Only the source of the options changes.

| Edge component | Direction | Change |
| --- | --- | --- |
| `jaeger_query` (gRPC, HTTP, MCP) | header to context | takes the options from `jaeger_storage` |
| `remote_storage` | header to context | takes the options from `jaeger_storage` |
| gRPC storage client | context to header | receives the options from `jaeger_storage` when the backend is built |
| `jaeger_storage_exporter` | header to context | new, section 3.4 |

The `multi_tenancy` blocks of `jaeger_query`, of `remote_storage` and of the gRPC backend are deprecated. This RFC calls them the "legacy blocks". A feature gate, `jaeger.tenancy.config.rejectLegacyLocations`, controls the deprecation in the way that `jaeger.es.config.rejectLegacyTagsAsFields` does for a deprecated Elasticsearch setting [\[8\]](https://github.com/jaegertracing/jaeger/blob/da7e37d63/internal/storage/elasticsearch/config/config_legacy.go):

| Stage of the gate | Default | A legacy block that is enabled |
| --- | --- | --- |
| Alpha | disabled | is accepted with a warning that names the new location and the pipeline settings of section 3.4 |
| Beta | enabled | fails the validation of the configuration, unless the operator disables the gate |
| Stable | enabled, cannot be disabled | fails the validation of the configuration |

While the gate is disabled, a component uses its legacy block only when the block of `jaeger_storage` is not enabled. When both are enabled, the block of `jaeger_storage` is used and the warning says that the legacy block is ignored. The Elasticsearch gate has the opposite precedence, in which the legacy setting wins while the gate is disabled. Here the new location wins, because the storage backends read only the block of `jaeger_storage`, and an edge component that preferred its legacy block would check requests against a different tenant list than the backend holds. After the Stable stage the legacy blocks and the gate are removed from the code.

The `remote-storage` binary has no storage extension. The `multi_tenancy` block at the top level of its configuration file already serves its server and its memory backend, and it takes the place that the block of `jaeger_storage` has in the `jaeger` binary. A gRPC backend of that binary now receives the top-level block as well, and the block inside the gRPC backend is a legacy block there too.

### 3.3 A backend receives the tenant list when it is built

`storageconfig.CreateTraceStorageFactory` already takes the tenancy options as a parameter. The storage extension passes its own options there, in the same function that builds the backend. `ConfigureTenancy`, `SetTenancyOptions`, `ApplyTenancy` and the type assertion of section 1.2 are deleted, because no component hands a list to the storage extension any more.

The memory store follows two rules.

- **Tenancy is not enabled.** The store has one ring, for the empty tenant. A call with a non-empty tenant returns an error.
- **Tenancy is enabled.** The tenant list must not be open: the store fails to start with the error that [#9921](https://github.com/jaegertracing/jaeger/pull/9921) [\[4\]](https://github.com/jaegertracing/jaeger/pull/9921) introduced. The store accepts exactly the tenants in the list. It creates the ring of a tenant on the first call for that tenant. A call with any other tenant, the empty one included, returns an error and creates nothing. A list that holds an empty string fails the start as well.

Under these rules the store holds at most `max_traces` traces for each tenant in the list, and the list cannot change while the store runs.

The gRPC backend uses the options to send the tenant to the remote storage (section 3.2). Badger, Cassandra, ClickHouse, Elasticsearch and OpenSearch ignore the options, as they ignore the tenant today.

### 3.4 The storage exporter sets the tenant on the write path

`jaeger_storage_exporter` builds a `Manager` from the options of `jaeger_storage` when it starts. When tenancy is enabled, `WriteTraces` calls `tenancy.GetValidTenant(ctx, manager)` and then calls the storage writer with `tenancy.WithTenant(ctx, tenant)`. The `GetValidTenant` function looks for the tenant in three places, in this order: the tenant that the context already holds, the tenancy header in the client metadata of the context, and the tenancy header in the metadata of an incoming gRPC call. It then checks the tenant against the `Manager`. When no tenant is found or the `Manager` does not accept it, `WriteTraces` returns a permanent error, which tells the collector not to retry the batch.

The sender of the spans sees that error only when the exporter has no queue, or when its queue has `wait_for_result: true`. A queue in its default mode acknowledges a request when it accepts it into the queue, so the receiver has already answered the sender with success when `WriteTraces` rejects the batch. The spans are then dropped, and the drop shows in the log and in the failure metrics of the exporter. The connector form of the exporter requires `wait_for_result`, so it always returns the error to its caller. It does not send the spans to its dead-letter pipeline, which takes only spans that the storage itself rejected.

The translation happens in `WriteTraces` and not earlier, because `WriteTraces` runs after the queue of the exporter. A context value that Jaeger sets before the queue does not survive it: a batch gets a new context that holds only the selected client metadata (finding F3), and a persistent queue saves a request to disk with only a few fields of its context, of which the client metadata is one (finding F4).

The client metadata is the only one of the three places that survives the queue and the batchers, so the pipeline has to be configured to carry the header in it:

| Setting | Without it | Finding |
| --- | --- | --- |
| `include_metadata: true` on each protocol of the receiver | the header is not copied into the client metadata | F6a to F6d |
| the header in `queue.batch.partition.metadata_keys` of the exporter, when `queue.batch` is enabled | The batcher merges requests into one batch, and the context of that batch has no client metadata. A request that is flushed alone keeps its header. | F2, F2b, F3 |
| the header in `metadata_keys` of a `batch` processor, when the pipeline has one | The processor sends every batch with a context that has no client metadata, also when the batch holds one request. | F5a, F5b |
| the header in `batch.partition.metadata_keys` of a `queue_batch` processor, when the pipeline has one | The processor uses the queue and the batcher of the exporter, so it merges requests into a batch whose context has no client metadata. | F2, F3 |

Jaeger checks none of these settings when it starts. A pipeline that lacks one of them starts, and its exports then fail with the error "missing tenant header". A missing `metadata_keys` entry in the queue of the exporter does not fail every export: under low traffic most requests are flushed alone and succeed, and the exports start to fail when traffic grows and requests are merged. The documentation of the feature states these settings. One pipeline works without `include_metadata`: an OTLP receiver over gRPC, with no `batch` or `queue_batch` processor, and with no batching and no persistent storage in the queue of the exporter. In that pipeline the context of the incoming gRPC call reaches `WriteTraces` unchanged, and `GetValidTenant` finds the header in the third place.

### 3.5 Binding decisions

1. A `jaeger_storage` extension owns the `multi_tenancy` configuration of its backends: one tenant list and one header name per extension. An edge component takes the tenancy options from the extension that its storage comes from.
2. A storage backend receives the tenancy options when it is built, and never afterwards.
3. An edge component translates between the tenancy header and the context. A storage backend reads the tenant only from the context.
4. The tenancy checks on a request stay in the edge component that received it.
5. The memory store with tenancy enabled accepts exactly the tenants of the tenant list and has no ring for the empty tenant. Without tenancy it accepts only the empty tenant.
6. A legacy `multi_tenancy` block configures only the component that it belongs to. A legacy block never reaches the memory store.
7. The legacy blocks are retired through the feature gate `jaeger.tenancy.config.rejectLegacyLocations` and its stages, not by a removal in one release.
8. `jaeger_storage_exporter` translates the header in `WriteTraces`, after its queue, and never earlier in the pipeline.
### 3.6 Implementation principles

The binding decisions state the design. When the implementation has to choose between two ways to build it, and no binding decision settles the choice, these principles do.

1. **A consumer of tenancy makes one call.** A component asks the owner of the block for its options and receives options that it can use. The choice between the block of the owner and a legacy block happens behind that call, and never at the call site.
2. **The new location wins, and the block that loses is logged.** When the block of the owner and a legacy block are both enabled, the block of the owner is used and a warning names the legacy block that is ignored. No block is ignored without a warning.
3. **A behavior ships with its signal.** A change to which configuration is used lands in the same pull request as the warning or the error that tells the operator about it.
4. **No binary is exempt.** The `remote-storage` binary follows the same rules as the `jaeger` binary, with the block at the top level of its configuration as the owner. Every message is true in the binary that prints it.
5. **Jaeger validates only its own configuration.** A requirement on a setting of the collector, such as `include_metadata` or `metadata_keys`, is documented and listed as a limitation. No component inspects such a setting.
6. **An error names its fix.** A rejection that the configuration causes says which block to move or which setting to add.
7. **A legacy field is named as one.** The Go field of a legacy block has the suffix `Legacy`, and its YAML key does not change.
8. **A backend receives what it needs through its constructor.** There is no setter, no type assertion on a concrete backend, and no access to the logger or the state of another component.
9. **Each pull request leaves a working system.** Code that exists only to connect two pull requests of a stack is the minimum that connects them, and it is deleted within the stack.

### 3.7 A complete configuration

```yaml
extensions:
  jaeger_storage:
    multi_tenancy:
      enabled: true
      tenants: [acme, globex]
    backends:
      some_storage:
        memory:
          max_traces: 100000
  jaeger_query:
    storage:
      traces: some_storage

receivers:
  otlp:
    protocols:
      grpc:
        include_metadata: true
      http:
        include_metadata: true

exporters:
  jaeger_storage_exporter:
    trace_storage: some_storage
    queue:
      batch:
        partition:
          metadata_keys: [x-tenant]

service:
  extensions: [jaeger_storage, jaeger_query]
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [jaeger_storage_exporter]
```

An application sends spans with the header `x-tenant: acme`, and a query with the same header returns them. A query with `x-tenant: globex` does not. A request with any other tenant, or with none, is rejected. `jaeger_query` rejects the query with an error to the caller. `jaeger_storage_exporter` rejects the spans after the queue, so with this configuration the spans are dropped and the application is not told (section 3.4).

## 4. Alternatives considered

### 4.1 Where the tenant list is configured

The matrix compares four options:

- **Per component, passed to the store.** The design of today, described in section 1.2.
- **A limit on the memory store.** The store ignores the tenant list and gets a `max_tenants` option. It creates a ring for each new tenant until it has that many, and refuses the next one. The blocks stay where they are.
- **A wrapper in `jaeger_storage`.** The extension owns the block and wraps every storage reader and writer that it hands out. The wrapper finds the header in the context, checks it, and sets the tenant. The edge components have no tenancy code.
- **Owned by `jaeger_storage`.** The design of section 3.

| Criterion | Per component, passed to the store | A limit on the memory store | A wrapper in `jaeger_storage` | Owned by `jaeger_storage` (proposed) |
| --- | --- | --- | --- | --- |
| The memory store holds a bounded number of rings | 🟢 | 🟢 | 🟢 | 🟢 |
| The rings belong to the configured tenants | 🟢 | ❌¹ | 🟢 | 🟢 |
| A backend never changes after it is built | ❌² | 🟢 | 🟢 | 🟢 |
| One tenant list for a backend and the components that use it | ❌³ | ❌³ | 🟢 | 🟢 |
| A request is rejected at the endpoint, with the status of its protocol | 🟢 | 🟢 | ❌⁴ | 🟨⁶ |
| No change to existing configuration | 🟢 | 🟢 | ❌ | 🟨⁵ |

🟢 good · 🟨 partial · ❌ poor

- ¹ A limit on the number of rings says how many tenants fit and not which ones. With an open tenant list, the tenants that send data first take the rings, and a tenant that arrives later is refused.
- ² `ApplyTenancy` replaces the list of a running store and deletes traces.
- ³ `jaeger_query` and `remote_storage` each have a list, and the storage extension has to compare them.
- ⁴ The wrapper sits behind the in-process storage interface. It sees neither the HTTP request nor the gRPC call, so it finds the header only when `include_metadata` is set on every server, and each API handler has to map its error back to a status code.
- ⁵ The legacy blocks keep working with a warning while the feature gate of section 3.2 is disabled, except with the memory backend (section 4.2).
- ⁶ A query is rejected at its endpoint. Spans are rejected in the exporter, and their sender sees the rejection only without an exporter queue or with `wait_for_result: true` (section 3.4). The first two options do not check spans at all.

This RFC recommends the last column. The third and fourth rows rule out the design of today: a backend that is built once from one tenant list needs none of the code that section 1.2 lists. The second row rules out the limit, which bounds the memory and does not say whose data the store holds. The fifth row rules out the wrapper, which loses the status code for queries as well as for spans. The recommended option is partial on that row for spans only, and it loses the last row, a cost that section 4.2 limits to one configuration.

### 4.2 The memory backend while the tenant list is still in a legacy block

This section is about one configuration: an operator upgrades Jaeger, uses the memory backend, and has not yet moved the `multi_tenancy` block.

```yaml
extensions:
  jaeger_query:
    multi_tenancy:          # the legacy block
      enabled: true
      tenants: [acme]
    storage:
      traces: some_storage
  jaeger_storage:           # no multi_tenancy block here
    backends:
      some_storage:
        memory:
          max_traces: 100000
```

While the feature gate is disabled, this configuration is accepted, and three things follow from sections 3.2 and 3.3:

1. `jaeger_query` logs the deprecation warning and uses its legacy block for its own tenancy check.
2. The storage extension has no block, so it builds the memory store with tenancy not enabled. That store has one ring, for the empty tenant.
3. A query with the header `x-tenant: acme` passes the check of `jaeger_query` and reaches the store with the tenant `acme`. The store has no ring for it.

The question is what the store does in step 3. The other backends do not have this question, because they ignore the tenant. There are two answers:

- **The component passes its legacy block to `jaeger_storage`.** `jaeger_query` hands its block to the storage extension when it starts, as `ConfigureTenancy` does today. The store then has a ring for `acme`, and the query works.
- **The store returns an error.** No block is passed. The query fails with an error that tells the operator to move the block.

| Criterion | The component passes its block to `jaeger_storage` | The store returns an error (proposed) |
| --- | --- | --- |
| The configuration above keeps working after the upgrade | 🟢 | ❌ |
| A backend never changes after it is built | ❌¹ | 🟢 |
| The code of section 1.2 is deleted in M1 | ❌² | 🟢 |

🟢 good · ❌ poor

- ¹ `jaeger_query` can start after another component has already caused the store to be built. The block then arrives at a running store, which is the case that `ApplyTenancy` exists for.
- ² The code that passes a block and applies it to a running store has to stay until the legacy blocks are removed in M5.

This RFC recommends the second answer, and binding decision 6 records it. The first answer keeps one configuration working through the deprecation, and for that it keeps all the code that this RFC sets out to delete. The second answer breaks that configuration at the upgrade, with an error that names the fix: "tenant "acme" received, but multi_tenancy is not enabled in jaeger_storage; move the multi_tenancy block there". The break is cheap to repair, because the fix is to move one block and restart, and the memory backend holds no data that a restart would have kept.

The break has no feature gate, which is an exception to the rule of `CONTRIBUTING.md` that a breaking change keeps the old behavior behind a gate. There are two earlier behaviors that a gate could keep, and neither is kept. The first is `ConfigureTenancy`, which was added after v2.23.0 and is in no release. The second is the behavior of v2.23.0, where the memory store knows no tenant list and creates a ring for every tenant name that an edge component lets through. That behavior is the defect that the tenant list of the store removes, because the store grows by one ring for each name. A gate that kept it would keep a memory store without a tenant list. Against v2.23.0, the configuration above therefore changes from a store that accepts any tenant to a store that returns the error.

## 5. Compatibility

- **Tenancy not enabled.** Nothing changes.
- **A legacy block, once the feature gate is Beta.** The process fails to start with an error that names the new location. Disabling the gate restores the behavior of the next two items until the gate is Stable.
- **A legacy block on `jaeger_query`, `remote_storage` or a gRPC backend, with a backend other than memory, while the gate is disabled.** The component works as before and logs a deprecation warning.
- **A legacy block on `jaeger_query` or `remote_storage`, with the memory backend, while the gate is disabled.** The process starts, and every request that names a tenant fails with the error of section 4.2 until the block moves to `jaeger_storage`.
- **The `remote-storage` binary.** Its top-level block does not change, and a gRPC backend of that binary now sends the tenant in the header that this block names. Where the legacy block of that gRPC backend named a different header than the top-level block, the backend now sends the header name of the top-level block, and the server that it calls has to expect that name. With tenancy enabled, its memory backend no longer accepts a call without a tenant; its server already rejects such a call.
- **A block on `jaeger_storage`, with any backend.** The exporter requires a tenant, so the pipeline needs the settings of section 3.4 and spans without the tenancy header are rejected. Today such spans are stored: by the memory backend in a ring that no query can reach, and by Badger, Cassandra, ClickHouse, Elasticsearch and OpenSearch together with the spans of all tenants. With a gRPC backend the storage client now sends the header, so a remote storage server that has tenancy enabled accepts the call, provided that it expects the same header name. A deployment whose gRPC backend had a legacy block with a different header name than `jaeger_query` has to change the header name of the remote server in the deployment that moves the block to `jaeger_storage`, because the client now sends the tenant in the header that the block of `jaeger_storage` names. A legacy block does not make the exporter require a tenant, because the exporter reads only the block of `jaeger_storage`.

## 6. Limitations

- **Most backends do not separate tenants.** Badger, Cassandra, ClickHouse, Elasticsearch and OpenSearch ignore the tenant. With tenancy enabled, the edge components check the header and all tenants then share one dataset. This RFC does not change that. A backend adds separation by storing the tenant and filtering on it, which needs no change to the design here.
- **The header is not authentication.** A client that can reach an endpoint and knows the name of a tenant can read and write that tenant's data. A deployment has to put an authenticating proxy in front of Jaeger, as the threat model [\[9\]](https://github.com/jaegertracing/jaeger/blob/da7e37d63/docs/security/threat-model.md) says. Deriving the tenant from an authenticated identity is a possible later source for the edge components and is not designed here.
- **Two storage extensions can disagree, and Jaeger does not check it.** From M6 a process can have several `jaeger_storage` extensions, each with its own tenant list and header name (section 3.1). A `jaeger_query` that names one extension and an exporter that names another can then accept different tenants under different headers. That is the purpose of a second extension, so no component compares the two blocks.
- **The tenant list is static.** A new tenant in a configured list requires a change of configuration and a restart. A deployment with a backend other than memory can avoid that with an open list.
- **A processor that sends spans under its own context loses the tenant.** The `tail_sampling` processor is one: it forwards the spans that it keeps with a new context, which has no client metadata, so every export after it fails with "missing tenant header". No setting of section 3.4 changes that.
- **A `batch` processor limits the number of tenants.** With the header in its `metadata_keys`, the processor keeps one batcher for each header value up to `metadata_cardinality_limit`, 1000 by default, and rejects requests with further values. It counts values before the exporter checks them, so the values of unknown tenants count as well.
- **A legacy block that is present and not enabled gets no warning.** The gate looks only at an enabled block. Such a block fails the start when M5.2 removes the key, with the error for an unknown key.
- **`header_forwarding` must not carry the tenancy header.** With tenancy enabled, the gRPC storage client sends the tenant itself. If `header_forwarding` of `jaeger_query` also captures the tenancy header and a gRPC backend forwards captured headers, the call carries the header twice, and a remote storage server rejects it with "extra tenant header". The same happens today with a legacy block on the gRPC backend. Jaeger does not check for this combination; the operator removes the tenancy header from `header_forwarding`.
- **The pipeline settings are not checked at start.** Section 3.4 lists them and the error that shows a missing one.
- **Spans without a tenant are dropped, the binary's own included.** With tenancy enabled, a `jaeger` binary that sends its own traces to its own OTLP receiver has to send them with the tenancy header, like any other application. Without the header the exporter rejects them.
- **Kafka is not covered.** A deployment that puts Kafka between two Jaeger processes has to carry the header through the Kafka exporter and receiver. Where it does not, the connector form of the exporter returns a permanent error for the record, and the Kafka receiver then stops reading that partition. This RFC does not design that path.
- **Metric and sampling storage are not separated by tenant.** Both are outside `tracestore`, and nothing reads the tenant there.

## 7. Implementation Plan

The milestones are delivered in the order M1, M2, M3. M2 needs the `GetTenancyOptions` function of M1, and M3 needs the tenant that M2 puts on the write path. The three milestones ship in one release. The reason is that the warning of M1 tells an operator to move the block to `jaeger_storage`, and from M2 a block there makes the exporter require the pipeline settings of section 3.4. An operator who followed the warning in a release that had M1 and not M2 would have a pipeline that the next release rejects. Each milestone lists its pull requests in the order in which they merge. Where a milestone has several, they form a stack: each one builds on the one before it.

- **M1 — `jaeger_storage` owns `multi_tenancy`.** One pull request, which delivers both parts.
  - ✅ **M1.1 — the extension gains the block, and the edge components read it.** Delivered in [#10436](https://github.com/jaegertracing/jaeger/pull/10436). `jaeger_storage` gains the `multi_tenancy` block and passes its own options to `CreateTraceStorageFactory` when the block is enabled. `jaeger_query`, `remote_storage` and the gRPC storage client take the options from the extension. The feature gate `jaeger.tenancy.config.rejectLegacyLocations` is registered at the Alpha stage, so each of them falls back to its legacy block with a warning.
  - ✅ **M1.2 — the code of section 1.2 is deleted.** Delivered in [#10436](https://github.com/jaegertracing/jaeger/pull/10436), together with M1.1. `ConfigureTenancy`, `SetTenancyOptions` and `ApplyTenancy` are deleted. The memory store returns the error of section 4.2 for a tenant that it receives while tenancy is not enabled. The threat model loses its sentence about a tenant list that reaches a store which already exists. This pull request breaks the configuration of section 4.2.
- **M2 — the storage exporter sets the tenant.** A stack of three pull requests. Section 7.1 describes the tests.
  - ✅ **M2.1 — the end-to-end client can send a header.** Delivered in [#10438](https://github.com/jaegertracing/jaeger/pull/10438). The client of the end-to-end tests gains an optional header for the spans that it sends and for its queries. The change is in test code only.
  - ✅ **M2.2 — the exporter sets the tenant.** Delivered in [#10439](https://github.com/jaegertracing/jaeger/pull/10439). `jaeger_storage_exporter` implements section 3.4. The pull request documents the pipeline settings and adds the two end-to-end tests on the memory backend, without and with batching.
  - ✅ **M2.3 — the test across two processes.** Delivered in [#10440](https://github.com/jaegertracing/jaeger/pull/10440). The pull request adds the end-to-end test with a gRPC backend and `remote_storage`. The change is in test code only.
- ✅ **M3 — the memory store has no ring for the empty tenant.** Delivered in [#10441](https://github.com/jaegertracing/jaeger/pull/10441). One pull request. The store implements the second rule of section 3.3; M1.2 delivers the first. This milestone depends on M2, because without M2 the write path of the `jaeger` binary has no tenant and every export would fail. The threat model is updated in the same pull request, because it states the bound of the store.
- **M4 — the feature gate becomes Beta.** One pull request. A legacy block fails the validation of the configuration unless the operator disables the gate.
- **M5 — the feature gate becomes Stable and the legacy blocks are removed.** Two pull requests in two releases, which do not form a stack.
  - **M5.1 — the gate becomes Stable.** The gate can no longer be disabled, so the pull request deletes the fallback to a legacy block and the tests that disabled the gate. An enabled legacy block still fails the validation of the configuration.
  - **M5.2 — the legacy blocks are removed.** A later release deletes the `multi_tenancy` settings of `jaeger_query`, `remote_storage` and the gRPC backend, their validation and the registration of the gate.
- ✅ **M6 — a component names its storage extension.** Delivered in [#10454](https://github.com/jaegertracing/jaeger/pull/10454). One pull request, which does not depend on M4 or M5. Each component that uses storage gains the optional `storage_extension` setting of section 3.1: `jaeger_query`, `remote_storage`, `jaeger_storage_exporter`, `remote_sampling` and the `storage_cleaner` extension of the end-to-end tests. One function, `jaegerstorage.GetExtension(id, host)`, finds the extension, and a component calls the methods of the extension that it returns. The functions that looked the extension up for one purpose each, `GetTenancyOptions` among them, are deleted. While a legacy block exists, its component passes the options of the extension, its own block and the name of its location to `tenancy.ResolvedOptions`, which makes the choice between them, so the choice stays out of the call site (principle 1).

### 7.1 End-to-end tests

No test in the repository runs the `jaeger` binary with tenancy enabled today. The end-to-end tests in `cmd/jaeger/internal/integration` start the `jaeger-e2e` binary, which is the `jaeger` binary with one more extension that cleans the storage between tests. They start it from a configuration file, send spans to its OTLP receiver and query them back through the API. Tenancy needs two additions to that harness: a configuration with tenancy enabled, and a client that sends the tenancy header with the spans and with the queries.

M2 is the first milestone in which a span can be written and queried under a tenant, so it adds the tests. M2.2 adds the first two and M2.3 adds the third:

| Test | Configuration | What it asserts |
| --- | --- | --- |
| Tenancy with the memory backend | the configuration of section 3.7 without the `queue` section, with tenants `a` and `b` | Spans sent as `a` are returned to a query as `a` and not to a query as `b`. A query and an export without the header, or with a tenant outside the list, are rejected. |
| Tenancy with batching | the same, with `queue.batch` enabled in the exporter and the header in `metadata_keys` | Spans of `a` and `b` that are sent together are returned to their own tenant only. |
| Tenancy across two processes | a `jaeger` binary with a gRPC backend, and a second process with `remote_storage` and the memory backend, both with tenants `a` and `b` | The same assertions as the first test. The test shows that the gRPC storage client sends the header and that the remote storage server accepts it. |

The first and the third test run in the CI jobs that already run the end-to-end tests of the memory backend and of the gRPC backend.

The other milestones change the tests as follows:

- **M1** has no end-to-end test, because the write path has no tenant yet. Unit tests cover the fallback to a legacy block, the warning, and the error of the memory store.
- **M3** adds a test to the storage integration tests in `internal/storage/integration`. It builds a memory store with the tenants `a` and `b`, and asserts that a trace written as `a` is not returned to `b`, and that the store rejects a call without a tenant and a call with a tenant outside the list.
- **M4** adds a test that the `jaeger` binary fails to start with a legacy block, and that it starts when the gate is disabled.
- **M5** removes the second half of that test and the unit tests of the fallback in M5.1, and the rest of the test in M5.2.
- **M6** adds unit tests of the lookup: without an ID and with one, for one extension and for two.

## Appendix A. How the collector carries the header

The design of section 3.4 depends on how the OpenTelemetry Collector treats a request header on its way from a receiver to an exporter. Each finding below was observed in a Go test that sends requests with the header `x-tenant` through the component and records the context that the next component receives. The tests ran against the collector modules that Jaeger uses at commit `da7e37d63`: `exporterhelper`, `batchprocessor` and `otlpreceiver` v0.166.0, with `client`, `configgrpc` and `confighttp` v1.72.0. They are not part of the repository.

| Finding | What the collector does |
| --- | --- |
| F1 | The exporter queue in memory, without batching, delivers the client metadata of the request to the exporter. |
| F2 | The exporter queue with batching and without `metadata_keys` merges requests of two tenants and delivers a context without the header. |
| F2b | With the configuration of F2, a request that is flushed alone is delivered with its header. |
| F3 | The exporter queue with batching and the header in `metadata_keys` delivers one batch per tenant, each with its own header value and only its own spans. |
| F4 | A persistent exporter queue delivers the client metadata after the request was written to storage and read back. |
| F5a | The `batch` processor without `metadata_keys` delivers a context without the header. |
| F5b | The `batch` processor with the header in `metadata_keys` delivers one batch per tenant. |
| F6a, F6b | The OTLP receiver with `include_metadata: true` puts the header of a gRPC and of an HTTP request into the client metadata. |
| F6c, F6d | The OTLP receiver without `include_metadata` does not. |

## References

1. [#3688: Allow Jaeger's GRPC handler to flow the tenant from an HTTP header](https://github.com/jaegertracing/jaeger/pull/3688)
2. [`internal/tenancy/manager.go`](https://github.com/jaegertracing/jaeger/blob/da7e37d63/internal/tenancy/manager.go)
3. [#9871: Memory storage must refuse to start when tenancy is enabled with an empty tenant list](https://github.com/jaegertracing/jaeger/issues/9871)
4. [#9921: fix(memory): Require tenant list for multi-tenancy](https://github.com/jaegertracing/jaeger/pull/9921)
5. [#10426: fix(memory): Address follow-ups to the memory tenant allow-list](https://github.com/jaegertracing/jaeger/pull/10426)
6. [`cmd/jaeger/internal/extension/jaegerstorage/extension.go`](https://github.com/jaegertracing/jaeger/blob/da7e37d63/cmd/jaeger/internal/extension/jaegerstorage/extension.go)
7. [`cmd/jaeger/internal/exporters/storageexporter/exporter.go`](https://github.com/jaegertracing/jaeger/blob/da7e37d63/cmd/jaeger/internal/exporters/storageexporter/exporter.go)
8. [`internal/storage/elasticsearch/config/config_legacy.go`](https://github.com/jaegertracing/jaeger/blob/da7e37d63/internal/storage/elasticsearch/config/config_legacy.go)
9. [`docs/security/threat-model.md`](https://github.com/jaegertracing/jaeger/blob/da7e37d63/docs/security/threat-model.md)
