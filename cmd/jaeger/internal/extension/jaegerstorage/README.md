# jaeger_storage

This module implements an extension that allows to configure different storage backends that implement Jaeger Storage API. The usual OpenTelemetry Collector's pipeline of receiver-processor-exporter does not require this because each exporter can be supporting just one storage backend, and many of then can be wired up via the pipeline. But in order to run `jaeger-query` service, which is not a part of the pipeline, we need the ability to access shared storage backend implementations, and this extension serves as such shared container.

See also https://www.jaegertracing.io/docs/latest/storage/.

## Several `jaeger_storage` extensions

A configuration can declare several `jaeger_storage` extensions, each under its own ID. A component that uses storage names its extension in its `storage_extension` setting:

```yaml
extensions:
  jaeger_storage/a:
    multi_tenancy:
      enabled: true
      tenants: [tenant-a]
    backends:
      some_storage:
        memory:
          max_traces: 100000
  jaeger_storage/b:
    multi_tenancy:
      enabled: true
      tenants: [tenant-b]
    backends:
      another_storage:
        memory:
          max_traces: 100000
  jaeger_query:
    storage_extension: jaeger_storage/a
    storage:
      traces: some_storage
  remote_storage:
    storage_extension: jaeger_storage/b
    storage: another_storage

exporters:
  jaeger_storage_exporter:
    storage_extension: jaeger_storage/a
    trace_storage: some_storage
```

The setting holds the ID of the `jaeger_storage` extension. `jaeger_query`, `remote_storage` and `jaeger_storage_exporter` have it at their top level, and `remote_sampling` has it inside `adaptive`, beside `sampling_store`. The names of the storages in the same component, such as `storage.traces` or `trace_storage`, are then looked up in that `jaeger_storage` extension.

A component without the setting uses the only `jaeger_storage` extension of the configuration. When the configuration declares several, a component without the setting fails to start, and the error names the setting.

`jaeger_query`, `remote_storage` and `remote_sampling` are extensions themselves. `jaeger_query` and `remote_storage` always use storage, and `remote_sampling` uses it only with an `adaptive` block. Without the setting, each of them that uses storage tells the collector that it starts after the extension with the ID `jaeger_storage`. When every `jaeger_storage` extension of the configuration has a name, such as `jaeger_storage/a`, the collector does not find that ID and fails with `unable to find extension jaeger_storage on which extension jaeger_query depends`, so such a configuration has to set `storage_extension` on each of them. `jaeger_storage_exporter` is not an extension, and `remote_sampling` with a `file` block uses no storage, so neither of them declares this dependency, and neither needs the setting for this reason.

Each `jaeger_storage` extension has its own `multi_tenancy` block (next section), and a component takes the tenant list and the name of the tenancy header from the `jaeger_storage` extension that it names. Two `jaeger_storage` extensions can therefore have different tenant lists and header names, and Jaeger does not compare them. In the example above, `jaeger_query` and `jaeger_storage_exporter` accept `tenant-a`, and `remote_storage` accepts `tenant-b`.

## Multi-tenancy

The `multi_tenancy` block of this extension holds the tenant list and the name of the tenancy header for every backend of the extension:

```yaml
extensions:
  jaeger_storage:
    multi_tenancy:
      enabled: true
      header: x-tenant        # the default
      tenants: [acme, globex]
    backends:
      some_storage:
        memory:
          max_traces: 100000
```

The block applies to the backends that the extension builds and to the components that use them:

- With multi-tenancy enabled, `jaeger_query` and `remote_storage` require a tenancy header on each request. The [tenant check](../../../../../internal/tenancy/manager.go) accepts any non-empty name if `tenants` is omitted or empty. In this example, only `x-tenant: acme` and `x-tenant: globex` are valid.
- `jaeger_storage_exporter` writes each batch under the tenant of its tenancy header, and rejects a batch without a valid tenant. The pipeline has to carry the header to the exporter, as [the README of the exporter](../../exporters/storageexporter/README.md#multi-tenancy) describes.
- The memory backend requires a non-empty `tenants` list with no empty names. It [allocates a separate trace buffer](../../../../../internal/storage/v2/memory/tenant.go) for each tenant, so `max_traces` applies per tenant. In this example, `acme` and `globex` can each store up to 100,000 traces.
- A gRPC backend sends the tenant to the remote storage server in the tenancy header.

A `multi_tenancy` block on `jaeger_query`, on `remote_storage` or inside a gRPC backend is deprecated. Such a block is still used, with a warning in the log, while the block of this extension is not enabled. It configures only the component that it belongs to: a memory backend does not receive it, and returns an error for every call that names a tenant until the block moves to this extension. When both blocks are enabled, the block of this extension is used, and the deprecated block is ignored with a warning.

The feature gate `jaeger.tenancy.config.rejectLegacyLocations` turns the warning into an error: with `--feature-gates=jaeger.tenancy.config.rejectLegacyLocations`, a configuration that enables a deprecated block fails validation.
