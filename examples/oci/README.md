# Hosted demo (moved)

The hosted Jaeger demo at https://demo.jaegertracing.io (Jaeger, HotROD and
Grafana on Oracle Kubernetes Engine) is configured and operated from
[jaegertracing/jaeger-demo](https://github.com/jaegertracing/jaeger-demo).
Its Helm values, ingress, load generator and deployment workflow are no longer
in this repository.

This repository builds and publishes the Jaeger and HotROD images and owns
product releases and integration tests. jaegertracing/jaeger-demo owns the
hosted configuration and its deployment releases.

- [Public endpoints](https://github.com/jaegertracing/jaeger-demo#public-endpoints)
- [OCI stack](https://github.com/jaegertracing/jaeger-demo/blob/main/examples/oci/README.md)
- [Releases, verification and rollback](https://github.com/jaegertracing/jaeger-demo/blob/main/docs/releases.md)
- [Migration record](https://github.com/jaegertracing/jaeger-demo/blob/main/docs/MIGRATION.md)

To run Jaeger and HotROD yourself, use the [HotROD example](../hotrod/README.md)
with Docker Compose, or the [HotROD Kubernetes test fixture](../hotrod/kubernetes/README.md)
on a disposable Kind cluster. For Jaeger with Prometheus and Service Performance
Monitoring, see [docker-compose/monitor](../../docker-compose/monitor/README.md).
