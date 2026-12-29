# RFC 0023: Service Hops — One Rule for Collapsing a Trace into a Service Graph

- **Status:** Draft
- **Author:** Yuri Shkuro
- **Created:** 2026-11-30
- **Last Updated:** 2026-12-28

---

## Abstract

Several Jaeger views show a trace, or many traces, as a graph of services: the Trace Graph and Trace Diff pages, the Deep Dependency Graph, and the dependency graph on the System Architecture page. Each view has to decide which spans belong to one call that a service handles and where the next call starts. Separate implementations make that decision today, in three languages and four repositories. They follow different rules, and none of the rules is written down.

This RFC defines the decision once. A "service node", or "node" for short, is the set of spans that one service instance produces while it handles one inbound call. A "service hop", or "hop" for short, is the call that leads from one service node to another. A chain of spans in services `A-A-A-B-B-B-B-B-C-D` is four nodes, `A-B-C-D`, joined by three hops. The RFC gives the rule that splits a trace into nodes, the rule that adds a node for a callee that reports no spans, and the way each view groups the nodes and hops into what it draws. It also plans a reference implementation in Go and test fixtures that every other implementation runs.

## 1. Motivation

### 1.1 What the views are for

A service graph answers two questions that a span timeline answers poorly: how a request flows through the services of a system, and how that flow differs between two requests. The second question is how a regression is found: the Trace Diff page overlays the graphs of a slow trace and a fast one.

Both questions need a graph in which one node stands for the handling of one inbound call by a service. The span through which the call enters the service is enough to draw that node. The other spans that the service produces during the call, its client spans included, make the graph larger when they are drawn separately, and they add no information about the flow.

### 1.2 The existing implementations

The table lists every place in the Jaeger repositories that derives service-level structure from spans. Its last row is the service graph connector of the OpenTelemetry Collector, which is not part of Jaeger and solves the same problem.

| Implementation | A boundary is | Parent and child in the same service | Callee that reports no spans |
| --- | --- | --- | --- |
| Trace Graph and Trace Diff in jaeger-ui [\[1\]](https://github.com/jaegertracing/jaeger-ui/blob/a6933fb3/packages/jaeger-ui/src/model/trace-dag/denseTransforms.ts) | every span, minus the spans that heuristics hide | separate nodes, unless a heuristic hides one | some leaf client spans are relabelled with `peer.service` |
| Deep Dependency Graph in jaeger-ui [\[2\]](https://github.com/jaegertracing/jaeger-ui/blob/a6933fb3/packages/jaeger-ui/src/model/ddg/transformTracesToPaths.ts) | a change of service name, or any `SERVER` span | merged, unless the child is a `SERVER` span | not shown |
| Memory storage [\[3\]](https://github.com/jaegertracing/jaeger/blob/582fa31de/internal/storage/v2/memory/tenant.go) | a change of service name | no edge | not shown |
| Badger storage [\[4\]](https://github.com/jaegertracing/jaeger/blob/582fa31de/internal/storage/v1/badger/dependencystore/storage.go), a copy of the Memory rule | a change of service name | no edge | not shown |
| spark-dependencies [\[5\]](https://github.com/jaegertracing/spark-dependencies/blob/f61c81d/jaeger-spark-dependencies-common/src/main/java/io/jaegertracing/spark/dependencies/SpansToDependencyLinks.java) | every parent-child pair | an edge `A→A` for every pair | an edge from any leaf span that carries the configured peer-service tag |
| Flink dependencies job [\[6\]](https://github.com/jaegertracing/jaeger-analytics-flink/blob/2e7d9a3/dependencies-job/src/main/java/io/jaegertracing/dependencies/TraceToDependencies.java) | every parent-child pair among `CLIENT` and `SERVER` spans | an edge `A→A` for every pair | not shown |
| Flink deep-dependencies job [\[7\]](https://github.com/jaegertracing/jaeger-analytics-flink/blob/2e7d9a3/deep-dependencies-job/src/main/java/io/jaegertracing/dependencies/TraceToPathMapper.java) | every `SERVER` span | merged, unless the child is a `SERVER` span | not shown |
| Service graph connector of the OpenTelemetry Collector [\[8\]](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/6478ad5ba/connector/servicegraphconnector/connector.go) | a `CLIENT` or `PRODUCER` span directly followed by a `SERVER` or `CONSUMER` span | an edge `A→A` when the two spans are such a pair, otherwise nothing | a "virtual node", named by the first attribute found from a configured list, or `unknown` |

The differences are visible to users:

- The same traces produce a different dependency graph on Badger than on Elasticsearch, where the Spark job computes the graph. The Spark job counts one call for every parent-child pair of spans, so a service whose request passes through ten spans of its own reports calls to itself.
- One of the Trace Graph heuristics hides a span only when the span has no attributes. Adding an attribute to such a span adds a node, and Trace Diff reports the new node as a change in behavior.
- A call between two instances of one service happens, for example, when a member of a hash ring forwards a request to the member that owns the key. The Memory and Badger stores drop such a call. The two Deep Dependency Graph implementations show it only when the callee starts with a `SERVER` span, and then in the same way as a nested `SERVER` span. The remaining Jaeger implementations show it in the same way as any two spans of one instance.
- No implementation reads `service.instance.id`.

The connector is the closest to this RFC. It treats a client span followed by a server span as a call, also inside one service. It names a callee that reports no spans from the attributes of the client span. It counts a request as failed when either of the two spans has an error status. It differs because it reads one span at a time as spans arrive, and never a whole trace. A `SERVER` span whose parent is not a `CLIENT` span therefore produces no edge, and the connector has no unit like a service node, from which the paths of the Deep Dependency Graph or the graph of one trace could be built. It also adds a node named `user` as the caller of every `SERVER` span without a parent. This RFC adds no such node, because a span without a parent carries no data about what called it.

No implementation in the Jaeger repositories has a written definition. The comments in the jaeger-ui heuristics restate the conditions of the code, and one of them contradicts the code it describes. A new implementation has nothing to follow: no code computes dependency links for the ClickHouse backend today, and whoever writes it would add one more rule.

## 2. Terms

- **Service instance.** One running copy of a service, identified by the `service.name` and `service.instance.id` of the resource of a span. Two spans are in different service instances when their service names differ, or when both have an instance ID and the IDs differ. Otherwise they are treated as being in the same service instance.
- **Service node**, or "node" for short. The set of spans that one service instance produces while it handles one inbound call. A service that another service calls twice in one trace has two service nodes. The existing terms do not cover it: a "path element" of the Deep Dependency Graph names a service and operation pair without saying which spans it covers.
- **Entry span.** The first span of a node: the span through which the call entered the service instance. It is usually a `SERVER` or `CONSUMER` span.
- **Inner span.** Any span of a node other than its entry span, whatever its kind.
- **Service hop**, or "hop" for short. The call that leads from one service node to another: the edge between a node and its parent node. A request "hops" from service to service, and the Deep Dependency Graph page already counts the distance from its focal node in hops. A node whose entry span has no parent in the trace has no hop that leads to it. A "dependency link" is the aggregate of the hops between two services.
- **Caller span.** The span from which a hop was made: the parent of the entry span of the node that the hop leads to, whatever its kind. A hop therefore joins a caller span in one node to the entry span of the next.
- **Node endpoint.** The name of the entry span of a node, which for a `SERVER` span names the endpoint that was called. The Jaeger UI and API call every span name an "operation"; the node endpoint is the operation of one particular span, the entry span.
- **Synthetic service node**, or "synthetic node" for short. A service node that stands for a callee that reported no spans. It has no entry span and no inner spans. A hop leads to it from the caller span that section 3.3 gives it.
- **Node key.** The value that a view compares to decide which units it draws as one. The units are service nodes, or spans at the Span level of the Trace Graph (section 4.1).
- **Merged node.** What the Trace Graph and Trace Diff draw for the units with equal node keys that either have parents in one merged node or all have no parent. The units are the "members" of the merged node, and a merged node can have a single member.

A hop is an edge, and a service node is what the edge connects, so it is called a node. The word "service" separates it from a merged node, which is what the Trace Graph and Trace Diff draw. Other names for a service node do not fit: a "service call" is the hop and not one of its ends, a "segment" suggests a line between two points, which describes a hop, and a "transaction" can mean the whole trace.

## 3. Splitting a trace into nodes

### 3.1 Input

The rule reads four things from each span: the parent span ID, the span kind, and the `service.name` and `service.instance.id` of its resource. It reads nothing else: span links do not start or join nodes, and the order in which the spans are stored or returned does not change the result, except for the malformed traces that section 8 lists.

### 3.2 The rule

A node starts where a request enters a service instance. A span carries two facts about where it ran: its resource says which service instance produced it, and its kind says which side of a call it is on. A span starts a new node when either fact shows that the span received a call from its parent:

- **The resource changes.** The span and its parent are in different service instances.
- **The kinds form a call.** The span is a `SERVER` or `CONSUMER` span, and its parent is a `CLIENT` or `PRODUCER` span.

A span whose parent is not in the trace also starts a node, because nothing in the trace precedes it. Every other span belongs to the node of its parent. The instance of a node is the instance ID of its entry span, which can be absent. The nodes form a forest: the parent of a node is the node that contains the parent of its entry span, and a hop joins the two.

The rule uses both facts because real traces often lack one of them:

- **The resource does not change** when one instance of a service calls another and the service reports no `service.instance.id`, which is an optional attribute. Only the kinds show that call.
- **The kinds do not form a call** when the caller has no client span, or when the instrumentation of the callee sets no span kind. Only the resource shows that call.

A `SERVER` span alone is not taken as a call, because a framework can nest two `SERVER` spans in one service instance.

| Case | Result | Shown by |
| --- | --- | --- |
| `A-A-A-B-B-B-B-B-C-D` | four nodes, `A-B-C-D` | the resource |
| Callee whose first span is `INTERNAL`, in a different service | two nodes | the resource |
| Call between two instances of `A`, both report an instance ID | two nodes | the resource |
| Call between two instances of `A`, no instance ID, a `CLIENT` span followed by a `SERVER` span | two nodes | the kinds |
| A service instance that calls itself through its own RPC endpoint | two nodes | the kinds |
| Two nested `SERVER` spans in one service instance | one node, named by the outer span | neither |
| Call between two instances of `A`, no instance ID, no such pair of spans | one node (section 8) | neither |

### 3.3 Synthetic nodes

A `CLIENT` or `PRODUCER` span adds a synthetic node when both of these hold:

1. No span below it in the trace, at any depth, is an entry span.
2. No span above it in the same node is a `CLIENT` or `PRODUCER` span.

Such a span is a call whose callee reported nothing: the callee is not instrumented, or its spans were not sampled or were lost. The span becomes the caller span of the synthetic node, and the synthetic node is a child of the node that contains the span, so that the graph shows the dependency.

The first condition looks at every span below, and not only at the children, because a client span can have children in its own node, such as the spans of a DNS lookup and of a connection attempt, that do not show that the callee reported. The second condition handles a client span that has other client spans below it at any depth, such as a database client span around an HTTP client span, or an HTTP client span around a DNS lookup. The outermost span describes the call that the service made, so it alone adds a synthetic node, and one such span adds one node however many attempts lie below it.

The service name of the synthetic node is the first of these that the caller span carries [\[9\]](https://opentelemetry.io/docs/specs/semconv/registry/attributes/):

1. the name of the peer service: `server.service.name`, `service.peer.name`, `peer.service.name`, `peer.service`;
2. `messaging.destination.name`;
3. the name of the database: `db.namespace`, `db.name`;
4. the kind of the database: `db.system.name`, `db.system`;
5. `server.address`.

An attribute with an empty value is treated as absent, and a value that is not a string is written as one. Steps 1, 3 and 4 list every name that the semantic conventions have given the attribute, newest first, so that spans from old and new instrumentation receive the same name. They include the default list of the service graph connector (section 1.2).

The caller span can lack every one of these attributes while a client span below it has one. A database client span without database attributes, around an HTTP client span that names the peer service, is such a case. The steps are therefore tried on the caller span first, and then on each `CLIENT` or `PRODUCER` span below it in the same node, the nearest first, at equal depth the earliest first, and at equal start time the one with the lower span ID first. The spans below are consulted second because a span such as a DNS lookup names a service other than the callee.

When none of these spans carries any of the attributes, the service name is `synthetic-` followed by a number that is computed from the caller: the 32-bit FNV-1a hash of the service name of the caller, a zero byte, and the name of the caller span, all in UTF-8, written as eight hexadecimal digits. An example is `synthetic-3fa91c2e`. A node needs a service name, because a graph cannot draw a node without one and a node written out as an OTLP span needs a `service.name`. The number is computed and not counted or random, so that the same call from the same service has the same name in every trace and in every implementation.

The node endpoint of a synthetic node is always the name of the caller span, for example `SELECT orders`.

The naming has three costs:

- **A callee without a naming attribute gets one service per caller and span name.** A service that sends `SELECT orders` and `SELECT users` to one database without naming attributes shows two synthetic services. Section 6.3 compares this with the other ways to name such a callee.
- **A callee can appear under two names.** When the spans of an instrumented callee are lost or not sampled, its synthetic node is named by the caller's attributes, which need not equal the `service.name` that the callee reports in other traces.
- **Databases of one kind can share a name.** The kind of the database ranks ahead of `server.address` because an address is often an IP address or a per-replica host name. The price is that two PostgreSQL databases appear as one service when their spans carry no database name.

## 4. From nodes to a view

Section 3 is the same for every view. What differs is the node key, and whether the view keeps the forest or aggregates it. A call from one instance of `A` to another shows the difference: it is two nodes joined by a hop everywhere, and each view presents them in its own way.

| View | What the view draws | Node key | A call from `A` to `A` |
| --- | --- | --- | --- |
| Trace Graph | the nodes and hops of one trace | section 4.1, combined with the keys of the ancestors of the node | two merged nodes and an edge |
| Trace Diff | the nodes and hops of two traces, overlaid | the key of the Trace Graph, without the instance | two merged nodes and an edge |
| Deep Dependency Graph | root-to-leaf paths of nodes, over many traces | service and node endpoint | two consecutive path elements |
| Dependency graph | the hops of many traces, as edges between services | service | an edge from `A` to itself |

### 4.1 Levels of detail in the Trace Graph

The Trace Graph has one setting with three levels, and one switch.

| Level | Node key | Use |
| --- | --- | --- |
| Service | service name | the shape of the request across services |
| Endpoint (default) | service name and node endpoint | which endpoints a request touches, regression analysis |
| Span | service name and span name; the units are spans and not service nodes, so inner spans appear too | every span name on every path of the trace, with repeated siblings counted |

The switch "split by instance" adds the instance of the node to the key at the Service and Endpoint levels. It is off by default. With the switch on, the graph shows uneven load across instances and calls between instances of one service. Trace Diff does not offer the switch, because two traces rarely pass through the same instances.

The units that a level merges are service nodes at the Service and Endpoint levels, and spans at the Span level. At every level, two units with equal keys that either have parents in one merged node or both have no parent are drawn as one merged node with a count of two. A service that calls the same endpoint of `B` three times gives one merged `B` node with a count of three, and with the switch on it gives one per instance of `B` that was reached.

A synthetic node is merged by its key like any other node. The page marks a merged node whose members are all synthetic, so that a reader can tell a callee that reported no spans from one that did.

The Span level is the graph that the page draws today with its heuristics removed. It adds no synthetic nodes, because the page draws the caller span itself.

### 4.2 Statistics of a node

The Trace Graph shows a count, a duration, a self time and an error count for each merged node. At the Service and Endpoint levels they are defined on the node and summed over the members of the merged node:

- **Count:** the number of members.
- **Duration:** the duration of the entry span. For a synthetic node it is the duration of the caller span. A span that ends before it starts has an empty interval at its start time, so its duration is zero.
- **Self time:** the duration of the node minus the time during which it waits for its child nodes. The waiting time is the union of the intervals of the child nodes, each clipped to the interval of the node. The interval of a node is that of its entry span, or of the caller span for a synthetic node. A child node whose entry span is a `CONSUMER` span is not waited for and is left out, as the page does today.
- **Errors:** a node counts as one error when its entry span has an error status, or when its caller span is a `CLIENT` or `PRODUCER` span and has an error status. An error in an inner span that the service handled is not an error of the node.

A `CLIENT` or `PRODUCER` caller span is part of the error rule because it covers the call and records how the call ended for the caller. When one caller span has several callee nodes, its error counts for each of them. A caller span of another kind can cover more than the call, so its status says nothing about the call. A call that timed out on the client while the server completed it is an error of the callee node. A failed call to a database that reports no spans is an error of the synthetic node of the database. Neither is an error of the caller, unless the entry span of the caller also has an error status.

### 4.3 The dependency graph

The dependency graph emits one call from service `P` to service `C` for each hop from a node in `P` to a node in `C`, hops to synthetic nodes included. The Memory and Badger stores gain two results from this:

- A remote call inside one service appears as an edge from the service to itself, with the number of such calls. The jaeger-ui page decides whether to draw it.
- A callee that reports no spans appears as a service, under the name from section 3.3.

## 5. Reference implementation and fixtures

The implementations are in Go, Java and TypeScript, so they cannot all share code. The main `jaeger` repository holds what they share: a reference implementation in Go, a file that describes each derivation, and fixtures with the expected output of each derivation.

### 5.1 Reference implementation

A Go package in the `jaeger` repository splits a trace into nodes as section 3 describes, and computes every derivation of section 5.2. The Memory and Badger stores call it directly. An implementation in another language is written by hand and checked against the fixtures. Translating the Go package into another language with a tool would remove that work, and this RFC does not plan it.

### 5.2 Derivations

A "derivation" is one way to turn the nodes of a trace into an output: a node key and the shape of the output. Each view of section 4 uses one or more derivations. The file `derivations.json` in the package lists them, so that the policy of every view is stated once as data, and not once in the code of each implementation. An entry of the file gives the name of the derivation, the fields of the node key, and the shape of the output. The shape decides whether the key includes the keys of the ancestors of the node: a graph merges two nodes with equal keys when their parents are in one merged node or when neither has a parent node, and the paths and links derivations compare nodes by the key alone.

The outputs have a fixed order, so that two outputs can be compared without sorting. The merged nodes of a graph are in the order of their first members in the nodes derivation. The distinct paths are sorted by the first node that ends each of them: the path whose first ending node comes earlier in the nodes derivation is listed earlier. The links are sorted by the caller key and then by the callee key. Two keys are compared value by value, and two values byte by byte in UTF-8. A node key is written as the list of its values, and a node without an instance ID has an empty instance in its key.

| Derivation | Node key | Output | Used by |
| --- | --- | --- | --- |
| Nodes | none | every node: its entry span and caller span where it has them, all its spans, its parent node if it has one, and its service, instance and node endpoint | every other derivation |
| Graph by service | service, with ancestors | merged nodes with their parent and the statistics of section 4.2 | Trace Graph, Trace Diff |
| Graph by endpoint | service and node endpoint, with ancestors | the same | Trace Graph, Trace Diff |
| Graph by service and instance | service and instance, with ancestors | the same | Trace Graph |
| Graph by endpoint and instance | service, instance and node endpoint, with ancestors | the same | Trace Graph |
| Paths | service and node endpoint | the distinct paths from a node without a parent node to a node without child nodes | Deep Dependency Graph |
| Links | service | pairs of caller and callee key with the number of hops between them | dependency graph |

### 5.3 Fixtures

A fixture is written as one YAML file that a person can read and check by hand. It holds a trace and the expected output. The trace is written as a "trace spec", which gives one line to each span and names only the fields that the rule reads: an ID, the ID of the parent, the service, the instance, the kind, the span name, the attributes, the start time, the duration and the error status. A span ID is a short readable string such as `a1`. The spec leaves out trace IDs, timestamps in nanoseconds and the nesting of OTLP, because none of them changes the result. The test helper `specToTrace` in jaeger-ui describes traces in the same way.

```yaml
# The spans that a service produces for one inbound call form one node.
trace:
  - {id: a1, service: A, kind: server, name: GET /checkout}
  - {id: a2, parent: a1, service: A, name: authorize}
  - {id: a3, parent: a2, service: A, kind: client, name: POST /charge}
  - {id: b1, parent: a3, service: B, kind: server, name: POST /charge}
expect:
  nodes:
    - {entry: a1, spans: [a1, a2, a3]}
    - {entry: b1, spans: [b1], parent: a1, caller: a3}
  links:
    - {caller: [A], callee: [B], hops: 1}
```

A fixture states the expected output of the nodes derivation, and of each other derivation that its behaviors concern. The expected output is written by hand and refers to spans by their IDs, so a reviewer can check it against the trace without running code. A test in the `jaeger` repository fails when the output of the reference implementation differs from it.

The YAML file is the source that people edit. A Go utility in the `jaeger` repository materializes each fixture into two generated files that are committed next to it: the trace in OTLP JSON, and the expected output in JSON. The utility derives a valid OTLP span ID from each readable ID, and writes the expected output with the derived IDs and a table from each readable ID to its derived ID, so that a failure can be traced back to a line of the YAML file. It copies the service, the instance and the node endpoint of each node from the entry span, so the YAML file does not repeat them. An implementation in any language therefore reads a fixture with the OTLP parser that it already has, and needs neither a YAML parser nor a loader for the trace spec. A test in the `jaeger` repository fails when a generated file differs from what the utility produces from the YAML file.

The output of the nodes derivation lists the nodes in a fixed order, so that two outputs can be compared without sorting, and a person reads the nodes in the order in which the request reached them. A node comes before its child nodes. The nodes without a parent node are sorted by the start time of their entry span, and by its span ID when the start times are equal, and so are the child nodes of one node. A synthetic node has no entry span, so it is sorted among its siblings by the start time and the span ID of its caller span. The spans of a node are sorted by start time, and by span ID when the start times are equal. The `expect` section of the YAML file states the nodes and the spans in that order. In a trace spec, `start` is the start time of a span in milliseconds from the start of the trace. The first span starts at zero by default, and each later span starts one millisecond after the span listed before it. `duration` is the duration of a span in milliseconds and defaults to zero, and `error` gives the span an error status. The `expect` section states the durations and self times of merged nodes in milliseconds, and the utility writes them to the generated file in nanoseconds.

The rule has few branches, so a few fixtures cover it. Each fixture is one trace of ten to thirty spans, in which each branch below the root shows one behavior and a comment above the branch names that behavior. When an implementation fails a fixture, the difference in the output names the entry span of the node that is wrong, and the comment above that span names the behavior. Each fixture has an identifier, which is also the name of its file.

| Fixture | Trace | Behaviors that it covers |
| --- | --- | --- |
| `F01-chain` | `A→A→A→B→B→B→B→B→C→D`, with the spans listed child first | the inner spans join the node of their parent; the order of the spans does not change the result |
| `F02-boundaries` | a root in `A` with one branch for each case of section 3.2 | a change of service name with and without a `SERVER` span; a `CLIENT` or `PRODUCER` parent of a `SERVER` or `CONSUMER` span in the same service; nested `SERVER` spans; two instance IDs that differ; an instance ID on only one of the two spans; two callees of one caller span; a span whose parent is not in the trace |
| `F03-synthetic-nodes` | a root in `A` with one branch for each case of section 3.3 | a leaf `CLIENT` and a leaf `PRODUCER` span; a leaf span of another kind; a `CLIENT` span above spans of its own node; a `CLIENT` span above another `CLIENT` span, with and without a span between them; a name taken from the span below; a call that a callee answered on one of several branches |
| `F04-synthetic-names` | a root in `A` with leaf `CLIENT` spans that carry different naming attributes | each step of the naming order wins over the steps after it; the old and the new attribute name of one step give the same service name; two spans with no naming attribute and the same span name get the same `synthetic-` name, which the fixture states |
| `F05-merging` | `A` calls one endpoint of `B` on three instances and a second endpoint once, reaches `D` through `B` and through `C`, calls another instance of `A`, calls a database that reports no spans, and calls `E`, which reports spans for one of three calls | the merged nodes and their counts under each of the four graph keys; nodes whose parents are in one merged node; a merged node whose members are all synthetic, and one with synthetic and other members; the paths; the links, with a link from `A` to `A` |
| `F06-statistics` | a root in `A` with children that have set start times, durations and error statuses | self time with sequential children, with overlapping children, with a child that ends after its parent, with a `CONSUMER` child and with a synthetic child; an error on the entry span, on an inner span, on a `CLIENT` caller span and on a caller span of another kind |

A behavior that involves no rule of section 3 or 4, such as an empty trace, is tested by each implementation in its own unit tests.

### 5.4 Copies in other repositories

Every other repository keeps a copy of the generated files of the fixtures and of the derivations file, and a script that refreshes the copy from the `jaeger` repository. Its tests run its own implementation on each trace, for the derivations that it implements, and compare the output with the expected output in the fixture.

This has two costs. A copy is as old as the last run of the script, so an implementation can pass an outdated rule until someone refreshes it. An implementation that reads the Jaeger span model, as the Badger store and the Spark and Flink jobs do, has to convert the traces from OTLP in its tests.

## 6. Alternatives considered

### 6.1 The signal that marks a boundary

Three of the existing Jaeger rules merge spans, each by a different signal. The others treat every parent-child pair as a boundary, so they are not candidates. The fourth column is the rule of section 3.2. In the table, a "call pair" is a `CLIENT` or `PRODUCER` span directly followed by a `SERVER` or `CONSUMER` span.

| Criterion | Change of service name | Any `SERVER` span | Either of the two | Service instance, or a call pair |
| --- | --- | --- | --- | --- |
| Merges the inner spans of one service | 🟢 | 🟢 | 🟢 | 🟢 |
| Splits a call between two instances of one service | ❌ | 🟢 | 🟢 | 🟢 |
| Keeps nested `SERVER` spans of one service instance together | 🟢 | ❌ | ❌ | 🟢 |
| Finds the boundary when a callee in another service has no `SERVER` span | 🟢 | ❌ | 🟢 | 🟢 |
| Splits a same-service call that has neither an instance ID nor a call pair | ❌ | 🟨¹ | 🟨¹ | ❌ |
| Reads nothing beyond the service name and the span kind | 🟢 | 🟢 | 🟢 | 🟨² |

🟢 good · 🟨 partial · ❌ poor

- ¹ These two rules split such a call when the callee starts with a `SERVER` span. They do so because they split at every `SERVER` span, which is the behavior that fails the row on nested `SERVER` spans.
- ² The rule reads `service.instance.id` when the resource has one, and works without it.

This RFC recommends the fourth column. The rows that decide are the second and the third. A view of data flow that hides a call between two instances is wrong. A view that splits the handling of one call into two nodes, because a framework emits two `SERVER` spans, adds a node to every request of that service. The fourth column is the only one that passes both rows.

The fourth column fails the fifth row. That row describes a call inside one service where neither side reports an instance ID and the two spans are not a call pair. Section 8 lists it as a limitation, and reporting `service.instance.id` removes it.

### 6.2 A level between nodes and spans

The Trace Graph today sits between the Endpoint level and the Span level: it shows some inner spans and hides others. This RFC does not keep such a level, for two reasons.

First, the graph already represents each kind of inner span without drawing the span itself. A `CLIENT` span to a callee that reports spans describes the same call as the entry span of the callee. A `CLIENT` span to a callee that reports none becomes a synthetic node. An `INTERNAL` span says where the time inside a service went, which the self time of the node summarizes and the Span level shows in full.

Second, a level in between needs a rule that selects the inner spans to show, and that rule has to read the data: the number of attributes, the number of children, a match between names. The shape of the graph then changes when the instrumentation changes, even if the request behaves the same, and Trace Diff shows both kinds of change in the same way.

Expanding a single merged node into its spans, while the rest of the graph stays at the Endpoint level, gives the same detail under the control of the user. It needs no selection rule. It is not part of this RFC.

### 6.3 The service name of a callee without naming attributes

A synthetic node takes its service name from the attributes of the caller span, and some caller spans carry none of them. The table compares five ways to name the node in that case.

| Criterion | Random or counted number | Name of the caller span | A constant such as `unknown` | No service name | Number computed from the caller |
| --- | --- | --- | --- | --- | --- |
| The same call has the same name in two traces | ❌¹ | 🟢 | 🟢 | 🟢 | 🟢 |
| Does not present an operation as a service | 🟢 | ❌² | 🟢 | 🟢 | 🟢 |
| Keeps unrelated callees apart in a view of services | 🟢 | 🟢 | ❌³ | 🟢 | 🟢 |
| Gives every node a service name | 🟢 | 🟢 | 🟢 | ❌⁴ | 🟢 |
| Adds few services | ❌ | 🟨⁵ | 🟢 | 🟢 | 🟨⁵ |

🟢 good · 🟨 partial · ❌ poor

- ¹ A random number differs in every trace. A number counted within a trace shifts when one trace has one more such call than the other. Trace Diff then reports calls as removed and added, and a graph over many traces joins unrelated callees that share a number.
- ² A span name is the name of an operation, such as a SQL statement.
- ³ Every such callee of every service is drawn as one service, which reads as a dependency that the services share.
- ⁴ A graph cannot draw a node without a name, and a node written out as an OTLP span needs a `service.name`.
- ⁵ One service per distinct span name of each caller.

This RFC recommends the last column, which is the rule of section 3.3. It is the only column without a ❌. Its cost is the fifth row, which it shares with the span name: a caller that uses many span names for one callee shows as many synthetic services.

## 7. Compatibility

- **Trace Graph and Trace Diff.** The default graph draws fewer merged nodes than today, because inner spans no longer appear. The default changes on upgrade and is not opt-in: section 6.2 gives the reasons for not keeping the present graph as a level. The Span level shows the inner spans too and is the way back to that detail. Nothing is stored.
- **Deep Dependency Graph in jaeger-ui.** Its paths change wherever section 3.2 differs from the present rule of the page. Nested `SERVER` spans of one service instance become one path element. A call inside one service becomes two path elements when the instance IDs differ or when a `PRODUCER` span is followed by a `CONSUMER` span. A callee that reports no spans becomes the last element of its path. The settings of the page that show or hide operations and that choose the density of the graph work as they do today.
- **Dependency graph on the Memory and Badger backends.** Edges from a service to itself and synthetic services appear, as section 4.3 describes. The feature gate `jaeger.storage.dependencies.serviceHops` selects the rule. It starts in Beta, so the new graph is the default, and `--feature-gates=-jaeger.storage.dependencies.serviceHops` restores the previous one. Both backends compute the graph when it is queried and store nothing, so after a restart with the changed gate every query uses the chosen rule, also for the traces that Badger stored before.
- **Dependency graph on the other backends.** Nothing changes until the Spark job adopts the rule (section 9).

## 8. Limitations

- **A same-service call without an instance ID is merged into the caller, unless a `CLIENT` or `PRODUCER` span is directly followed by a `SERVER` or `CONSUMER` span.** A callee whose first span has another kind, or a caller without a client span, leaves nothing in the two spans that distinguishes the call from an inner span. Reporting `service.instance.id` fixes both.
- **A service that reports an instance ID on some spans and not on others can have a node with spans of two instances.** Two spans of one service are treated as one service instance unless both have an instance ID.
- **One client span around several calls adds at most one synthetic node, and none when any of the calls reached a callee that reported.** Section 3.3 treats the outermost client span as one call.
- **Span links are ignored.** A trace whose structure is carried by links, as in some batch and messaging instrumentation, is split by its parent span IDs only.
- **A cycle of parent span IDs is malformed input, and its result depends on the order of the spans.** One span of the cycle is treated as a span without a parent, so that the nodes still form a forest, and which span that is depends on the order in which the trace lists them.
- **A trace that lost the entry span of a node shows one node for each child of the lost span.** Each child has no parent in the trace, so it starts a node that has no parent node, and the node endpoint is the name of a span that was an inner span.
- **`service.namespace` is not read.** Two services with one name in different namespaces are treated as one service.
- **Self time compares timestamps from two hosts.** The interval of a child node is that of its entry span, which the callee recorded. A difference between the clocks of the caller and the callee moves that interval. Clipping then removes a part of it, or all of it when it falls outside the interval of the node, and the self time of the node is too long by the part removed.
- **Span IDs are assumed to be unique in a trace.** When two spans share an ID, the result depends on the order of the spans. The Zipkin convention of one span ID shared by the client and the server is not handled; the Spark job has code for it today.
- **The naming order in section 3.3 follows attribute names that the OpenTelemetry semantic conventions are still changing.** The order will need new entries when a name is replaced.
- **The Spark and Flink jobs are not migrated by this RFC,** so the dependency graph keeps depending on the storage backend until they are.

## 9. Implementation plan

Each milestone lists the conditions under which it is done.

- **M1 — Reference implementation and fixtures.** The Go package of section 5.1, the derivations file and the fixtures, in the `jaeger` repository. Nothing calls the package yet.
  - The fixtures cover every behavior that section 5.3 lists.
  - The package produces the expected output that each fixture states, and a test fails when the two differ.
  - The package reads the node keys from the derivations file and does not repeat them in code.
  - A benchmark shows that the time to split a trace grows in proportion to the number of spans, up to 80,000 spans. `BenchmarkSplitIntoServiceNodes` reports the time for each span, and the time at 80,000 spans is within 10% of the time at 10,000 spans.
  - ✅ Delivered: the rule of section 3.2, the nodes and links derivations and the utility that materializes the fixtures in [#10320](https://github.com/jaegertracing/jaeger/pull/10320), synthetic nodes in [#10324](https://github.com/jaegertracing/jaeger/pull/10324), the derivations file with the graph and paths derivations in [#10325](https://github.com/jaegertracing/jaeger/pull/10325), and the statistics and the benchmark in [#10326](https://github.com/jaegertracing/jaeger/pull/10326).
- **M2 — Memory and Badger.** Both dependency stores call the package and emit the links of section 4.3.
  - For every fixture that states links, each store that holds the trace of the fixture returns those links.
  - Neither store keeps a boundary rule of its own, except behind the feature gate of section 7. That rule is deleted when the gate becomes Stable.
  - The time to compute the links of a trace grows in proportion to the number of spans. The present Memory store searches the whole trace for the parent of every span.
  - ✅ Delivered: the Memory store in [#10327](https://github.com/jaegertracing/jaeger/pull/10327) and the Badger store in [#10328](https://github.com/jaegertracing/jaeger/pull/10328).
- **M3 — Trace Graph and Trace Diff.** A hop module in jaeger-ui that passes a copy of the fixtures, with the script that refreshes the copy. The two pages use the module in place of `DenseTrace` and its heuristics, with the levels of section 4.1 and the statistics of section 4.2.
  - The module produces the expected output of the nodes derivation and of the four graph derivations for every fixture that states it.
  - The script reproduces the copy from a stated commit of the `jaeger` repository without a difference.
  - `DenseTrace` and its heuristics are deleted.
  - The Trace Graph offers the three levels and the switch, and opens at the Endpoint level.
  - Trace Diff shows no difference between two traces that differ only in the attributes of an inner span.
  - On a trace of 80,000 spans, the Trace Graph takes no longer to build than it does today.
  - ✅ Delivered: the hop module, its copy of the fixtures and the script that refreshes the copy in [jaeger-ui#5091](https://github.com/jaegertracing/jaeger-ui/pull/5091). The module covers the first two conditions. The Trace Graph and Trace Diff pages do not use it yet, so the other four conditions are open.
- **M4 — Deep Dependency Graph in jaeger-ui.** The path transform builds its paths from the hop module.
  - The transform produces the expected output of the paths derivation for every fixture that states it.
  - jaeger-ui has no boundary rule outside the hop module.

Not planned as milestones: the Spark job, the Flink jobs, a computation of dependency links for ClickHouse, and the expansion of a single merged node from section 6.2. Each can adopt the rule by running the fixtures.

## References

1. [jaeger-ui: `denseTransforms.ts`](https://github.com/jaegertracing/jaeger-ui/blob/a6933fb3/packages/jaeger-ui/src/model/trace-dag/denseTransforms.ts)
2. [jaeger-ui: `transformTracesToPaths.ts`](https://github.com/jaegertracing/jaeger-ui/blob/a6933fb3/packages/jaeger-ui/src/model/ddg/transformTracesToPaths.ts)
3. [jaeger: Memory storage, `tenant.go`](https://github.com/jaegertracing/jaeger/blob/582fa31de/internal/storage/v2/memory/tenant.go)
4. [jaeger: Badger dependency store, `storage.go`](https://github.com/jaegertracing/jaeger/blob/582fa31de/internal/storage/v1/badger/dependencystore/storage.go)
5. [spark-dependencies: `SpansToDependencyLinks.java`](https://github.com/jaegertracing/spark-dependencies/blob/f61c81d/jaeger-spark-dependencies-common/src/main/java/io/jaegertracing/spark/dependencies/SpansToDependencyLinks.java)
6. [jaeger-analytics-flink: `TraceToDependencies.java`](https://github.com/jaegertracing/jaeger-analytics-flink/blob/2e7d9a3/dependencies-job/src/main/java/io/jaegertracing/dependencies/TraceToDependencies.java)
7. [jaeger-analytics-flink: `TraceToPathMapper.java`](https://github.com/jaegertracing/jaeger-analytics-flink/blob/2e7d9a3/deep-dependencies-job/src/main/java/io/jaegertracing/dependencies/TraceToPathMapper.java)
8. [opentelemetry-collector-contrib: service graph connector, `connector.go`](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/6478ad5ba/connector/servicegraphconnector/connector.go)
9. [OpenTelemetry semantic conventions: attribute registry](https://opentelemetry.io/docs/specs/semconv/registry/attributes/)
