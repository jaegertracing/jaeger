# Remote Storage Backend Extension

The Remote Storage Backend Extension exposes any Jaeger-supported storage backend through a gRPC API by
implementing the gRPC Storage API. The gRPC API currently consists of the following services:

* [TraceReader](https://github.com/jaegertracing/jaeger-idl/blob/main/proto/storage/v2/trace_storage.proto)
* [DependencyReader](https://github.com/jaegertracing/jaeger-idl/blob/main/proto/storage/v2/dependency_storage.proto)

## Overview

This extension allows you to make Jaeger storage backends accessible remotely over gRPC.
For example, you can expose the in-memory storage backend like this:

```yaml
extensions:
  jaeger_storage:
    backends:
      memory-storage:
        memory:
          max_traces: 100000
  remote_storage:
    endpoint: localhost:17271
    storage: memory-storage
```

The optional `storage_extension` setting holds the ID of the `jaeger_storage` extension in which `storage` is looked up, such as `jaeger_storage/a`. The extension also provides the `multi_tenancy` block that this server checks calls against. Without the setting the server uses the extension with the ID `jaeger_storage`, which then has to be the only `jaeger_storage` extension of the configuration. The setting is needed when the configuration declares several `jaeger_storage` extensions, or one that has a name. [The README of the extension](../jaegerstorage/README.md#several-jaeger_storage-extensions) has an example.

## Trust boundary

This port is a trusted interface. It is the same gRPC server as [`jaeger-remote-storage`](../../../../remote-storage/README.md#trust-boundary). The extension's default endpoint is `:17271`, which listens on every interface. Unless `auth` names an authenticator, a caller who can reach the port can read and write the storage backend named by `storage`.

The tenant header is not authentication. `multi_tenancy` identifies the tenant for the call (header default `x-tenant`). It does not authenticate the caller. A client that can reach the port and present a tenant name the server accepts is served.

When `storage` names a memory backend, `multi_tenancy` is configured on the `jaeger_storage` extension, with a non-empty tenant allow-list. The memory backend allocates one trace ring for each tenant and therefore cannot safely accept an unbounded tenant list. It receives only the `multi_tenancy` block of `jaeger_storage`: when that block is not enabled and this extension enables a `multi_tenancy` block of its own, the memory backend returns an error for every call that names a tenant.

```yaml
extensions:
  jaeger_storage:
    multi_tenancy:
      enabled: true
      tenants: [tenant1, tenant2]
    backends:
      memory-storage:
        memory:
          max_traces: 100000
  remote_storage:
    endpoint: localhost:17271
    storage: memory-storage
```

Deployments must protect the port with mTLS and network policy, so only the Jaeger processes that use the backend can open it. Set `tls` on this extension. `client_ca_file` makes the server require and verify a client certificate.

grpc-go's receive limit applies to every request before decode. It is 4 MiB by default, and it is configurable on this server with `max_recv_msg_size_mib` (unset means the grpc-go default). It bounds payload size. It is not a substitute for mTLS or network policy.

The structure of an OTLP trace `Export` request is also checked before decode, against fixed limits: 100,000 resource spans, 100,000 scope spans, 300,000 spans, 400,000 span events, 400,000 span links, and 2,000,000 elements in total, including attributes and the values of arrays. The encoding of an attribute can nest 100 messages, which is 32 maps or 49 arrays. A request over a limit, or one that cannot be decoded, fails with `InvalidArgument`. When you raise the receive limit, also set `queue.batch.max_size` of the `jaeger_storage_exporter` that writes to this server: it can merge requests, by default without a maximum. `--feature-gates=-jaeger.otlp.boundTraceRequests` turns the check off; an attribute that nests deeper then still fails, with `Internal`, because pdata has the same limit. Every other request has only the receive limit before decode: the gogo codec, which decodes the Jaeger types, does not limit nesting depth, and the query expression depth limit is checked only after decode.
