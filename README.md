# plugin-metrics

OpenEverest plugin that charts database instance metrics right on the instance
page, so users don't have to switch to Grafana for a quick look.

It adds a **Metrics** tab with a small dashboard (CPU, memory and
engine-specific panels) and a *Last hour / Last 24 hours* switch. A search box
adds any other metric the instance exposes as an extra chart for the session —
nothing is saved; for deeper digging use Grafana, PMM or similar.

## How it works

```mermaid
flowchart LR
  UI["Instance page<br/>Metrics tab"] -->|user session| ES[openeverest-server<br/>plugin proxy]
  ES -->|delegated user token| BE[plugin backend]
  BE -->|1. read the Instance as the user| API[OpenEverest API]
  BE -->|2. pick a source that monitors it| SRC{{Sources}}
  SRC -->|3. scoped query| P[(Prometheus)]
  SRC -->|3. scoped query| PMM[(PMM)]
```

1. Every request is authorized by reading the Instance from the OpenEverest API
   **with the delegated user token** the plugin proxy forwards, so users only see metrics of instances they can read.
2. The backend asks each configured **source** whether it monitors the instance
   and uses the first one that does, trying the sources the provider's
   dashboard has queries for first.
3. It runs the dashboard's queries for that source. Queries come from the
   plugin's configuration, never from the browser, and are always scoped to the
   instance, because neither Prometheus nor a shared PMM server isolates
   tenants.

### Sources

A source is one monitoring system ([backend/internal/source/source.go](backend/internal/source/source.go)):

```go
type Source interface {
    Type() string // keys this source's queries in dashboards, e.g. "prometheus"
    Status(ctx, target) (Status, error)
    QueryRange(ctx, target, query, window) ([]Series, error)
}
```

| Source | Monitored when | Scoping |
|---|---|---|
| `prometheus` | A PodMonitor or ServiceMonitor for the instance exists (see below) | `${selector}` expands to the instance's namespace and scrape jobs |
| `pmm` | The instance sends metrics to a `MonitoringDestination` of the PMM `MonitoringClass` (`spec.monitoring.destinations`) | `${selector}` expands to the instance's `namespace` and `core_openeverest_io_instance` labels, also enforced as `extra_filters[]` |

The Prometheus source finds an instance's monitors in its namespace by either
label set:

- `app.kubernetes.io/managed-by=everest` + `app.kubernetes.io/instance=<name>`
  for monitors the provider creates itself;
- `core.openeverest.io/instance=<name>` for monitors a database operator
  creates (the operator owns `managed-by`), which the provider labels through
  the operator's API, e.g. MariaDB `spec.inheritMetadata` or k8ssandra
  `telemetry.prometheus.commonLabels`.

[monitoring-prometheus](https://github.com/openeverest/monitoring-prometheus)
and [monitoring-victoriametrics](https://github.com/openeverest/monitoring-victoriametrics)
put the second label on the PodMonitors and VMPodScrapes they create. For
VictoriaMetrics, set `prometheus.url` to the URL that serves its Prometheus
API, e.g. `http://vmsingle-<name>.<namespace>.svc:8428`.

[monitoring-otel](https://github.com/openeverest/monitoring-otel) creates
PodMonitors too, but for its own collector, which sends the metrics to an
OTLP receiver the plugin can't query. An instance that sends its metrics only
there gets no engine charts, and the tab says so. If the Prometheus at
`prometheus.url` scrapes those PodMonitors as well, the charts work.

A PodMonitor's scrape job is `<namespace>/<name>`. A ServiceMonitor's jobs are
the Services it selects (or their `jobLabel` value), so the plugin also lists
Services.

The PMM source takes the first of the instance's `spec.monitoring.destinations`
whose `MonitoringDestination` belongs to a `MonitoringClass` the providers' PMM
integration fulfils (`spec.providerManaged.integration: pmm`, whatever the
class is named). It queries that PMM server's Prometheus API
(`<spec.parameters.url>/prometheus/api/v1`) with the `token` key of the
destination's `ServiceAccountToken` credentials Secret as a bearer token, and
verifies the server as `spec.tls` says (`ca` or `insecureSkipVerify`).
Providers label every series an instance pushes to PMM with `namespace` and `core_openeverest_io_instance` (Percona providers do so
through `pmm-admin --custom-labels`), which keeps queries to one instance on a
PMM server that monitors many. Series are named after the database pod
(PMM's `service_name`, `<namespace>-<pod>`, without the namespace). The labels
do not identify the Kubernetes cluster yet, so a PMM server shared by several
clusters should not hold instances with the same namespace and name.

When several sources monitor an instance and its dashboard has queries for
more than one of them, the first in the configured order wins: Prometheus,
then PMM.

Adding another system means adding a `Source` and its queries to the panels
that support it. The frontend renders whatever series it gets back and
doesn't change.

### Pod CPU and memory

Every dashboard starts with **CPU usage** and **Memory usage** of the
instance's pods, whichever source serves the engine's panels and even when the
instance has no monitoring enabled. They come from the container metrics
(cAdvisor) the cluster's Prometheus scrapes from every kubelet:

- `sum by (pod) (rate(container_cpu_usage_seconds_total[...]))` and
  `sum by (pod) (container_memory_working_set_bytes)`, one line per pod.
- Queries are scoped to the instance's namespace and the pods labelled
  `core.openeverest.io/instance=<name>` now, so a pod replaced within the time
  range shows only under its current name.
- A dashed **limit** line shows the sum of each pod's container limits
  (containers without a limit add nothing): one line when all pods share it,
  otherwise one per `core.openeverest.io/component`, or per pod.
- The panels are left out when Prometheus is unreachable or has no container
  metrics for the pods; the rest of the dashboard is unaffected.

### Dashboards

Panels are data, keyed by provider, in
[backend/internal/dashboard/dashboards.yaml](backend/internal/dashboard/dashboards.yaml):

```yaml
dashboards:
  milvus:
    panels:
      - id: vectors
        title: Vectors inserted per second
        unit: ops              # cores, bytes, Bps, ops (per second), ms, or empty
        queries:
          prometheus: >-
            sum(rate(milvus_proxy_insert_vectors_count{${selector}}[${rate}]))
```

`${rate}` is a `rate()` window matched to the selected time range. Each series
is named after the labels the query keeps, e.g. the pod. A panel may
hold a query per source, e.g. `prometheus:` and `pmm:`, and is shown for
whichever source monitors the instance.

Built-in dashboards:

| Provider | Panels |
|---|---|
| `milvus` | Requests/s, search/query latency p99, vectors inserted/s, collections |
| `altinity-clickhouse` | Queries/s, average query latency, failed queries/s, rows inserted/s, connections, memory, most parts in a partition, replication lag |
| `valkey` | Commands/s, keyspace hit ratio, connected clients, memory, keys and network traffic by shard |
| `mariadb` | Queries/s, slow queries/s, connections, running threads, InnoDB buffer pool hit ratio, network traffic |
| `mssql` | Batch requests/s, transactions/s, user connections, buffer cache hit ratio, server memory, database size |
| `neo4j` (Enterprise) | Committed and rolled back transactions/s, active read/write transactions, query latency p99 by database, Bolt connections, Bolt messages received/s, page cache hit ratio, JVM heap used, store size by database |
| `cassandra` (or `provider-cassandra`) | Client requests/s, latency p99 and timeouts/s by request type, native clients, live disk space, pending compactions |
| `cloudnative-pg` (or `provider-cloudnative-pg`) | Transactions/s, rows written/s, connections, cache hit ratio, replication lag, database size |
| `kserve` (or `provider-kserve`) | Requests/s by finish reason, request latency p99, input/output tokens/s, time to first token p99, inter-token latency p99, requests running and waiting, KV cache used, prefix cache hit ratio (predictors: requests/s and latency p99 only) |
| `seaweedfs` (or `provider-seaweedfs`) | S3 requests/s, latency p99 by method, error responses/s by code, S3 traffic, bucket size and objects, volume server disk used, volume slots used |
| `tidb` | Queries/s by type, query latency p99, failed queries/s, connections, transactions/s, TiKV storage used |
| `percona-server-mongodb` (PMM or Prometheus) | Operations/s, average latency by operation type, connections, WiredTiger cache used, operations queued on locks, replication lag by replica set |
| `percona-postgresql` (or `provider-percona-postgresql`) (PMM or Prometheus) | Transactions/s, rows written/s, connections, cache hit ratio, replication lag, database size |
| `percona-xtradb-cluster` (PMM or Prometheus) | Queries/s, connections, Galera flow control paused, Galera receive queue, InnoDB buffer pool hit ratio, network traffic |

Each dashboard expects the provider's usual exporter (Milvus built-in,
redis_exporter, mysqld_exporter, sql_exporter with the mssql-operator
collectors, k8ssandra's modern metrics endpoint, the CloudNativePG exporter,
postgres_exporter, ClickHouse built-in, vLLM or the KServe Python model server built-in,
SeaweedFS built-in, Neo4j Enterprise built-in, TiDB/TiKV/PD built-in, or the PMM client's exporters) and a monitor or
PMM destination the plugin can discover (see [Sources](#sources)).

### Custom dashboards

Admins can add dashboards for more providers or replace the built-in ones
without rebuilding the plugin, through a ConfigMap in the same format. Set them
in the chart values, which renders the ConfigMap:

```yaml
dashboards:
  overrides:
    valkey:
      panels:
        - id: commands
          title: Commands per second
          unit: ops
          queries:
            prometheus: >-
              sum by (pod) (rate(redis_commands_processed_total{${selector}}[${rate}]))
        - id: memory
          title: Memory used
          unit: bytes
          queries:
            prometheus: >-
              sum by (pod) (redis_memory_used_bytes{${selector}})
plugin:
  extensionPoints:
    - type: clusterDetailTab
      path: metrics
      label: Metrics
      providers: [milvus, valkey]   # show the tab for the new provider
```

or point `dashboards.existingConfigMap` at a ConfigMap you manage yourself
(key `dashboards.yaml`, content `dashboards: {...}`), e.g. with GitOps.

- A provider's dashboard replaces its built-in one as a whole; `{panels: []}`
  hides it (the metric search stays available).
- Edits to the ConfigMap apply within about a minute, without a restart.
- Panel ids starting with `pod-` are reserved for the pod CPU and memory panels.
- Every query must use `${selector}`. A file with an invalid
  dashboard or an unscoped query is rejected as a whole: the plugin keeps the
  last good dashboards and logs why.

## Requirements

- OpenEverest 2.0.0-rc.1 or later (`plugins.extensions.openeverest.io` at
  `v1`, the `OpenEverest-Delegated-Token` header and the `--openeverest-*`
  design tokens).
- The [Prometheus Operator](https://prometheus-operator.dev) and a Prometheus
  that selects the instances' PodMonitors/ServiceMonitors (for
  kube-prometheus-stack, label them `release: <release-name>`, e.g. via the
  Milvus provider's `podMonitorLabels`).
- Prometheus monitoring enabled on the instance (for Milvus, the
  *Monitoring → Prometheus* toggle).
- For pod CPU and memory: a Prometheus at `prometheus.url` that scrapes the
  kubelets' cAdvisor endpoint, as kube-prometheus-stack does by default. The
  plugin lists pods in every namespace to scope the queries and read limits.
- For PMM: PMM 3 and a provider that labels the series it pushes to PMM with
  the instance (Percona providers for MongoDB, PostgreSQL and XtraDB Cluster),
  with the instance sending metrics to a PMM `MonitoringDestination`. The
  plugin reuses that destination's token, so its ServiceAccount can read
  MonitoringDestinations, MonitoringClasses and Secrets in every namespace.

## Installation

Install the plugin into the namespace OpenEverest runs in: `openeverest-system`
on fresh installs, `everest-system` on installs migrated from v1.

```bash
helm install plugin-metrics charts/plugin-metrics \
  --namespace openeverest-system \
  --set prometheus.url=http://kube-prometheus-stack-prometheus.monitoring.svc:9090
```

The backend finds OpenEverest as the
[extension contract](https://github.com/openeverest/openeverest/blob/main/api/contract/ENVIRONMENT.md#extensions-finding-core)
says: `OPENEVEREST_NAMESPACE` (`openeverest.namespace`), else the plugin's own
namespace, and `OPENEVEREST_URL` (`openeverest.url`), else
`http://openeverest-server.<namespace>.svc:8080`. Plugin Hub sets both values
when it installs the plugin. Installed anywhere else than beside OpenEverest,
set `openeverest.namespace`, and `openeverest.url` when OpenEverest's Service
has another name or port, or serves TLS. The backend exits with an error naming
both when it knows no namespace, and never reads service-link variables (the
pod sets `enableServiceLinks: false`).

The backend reads the instance through the OpenEverest API with the delegated
user token core's plugin proxy forwards in `OpenEverest-Delegated-Token`, so a
user sees only the instances they may read. The Plugin declares
`read instances` as its only delegated permission
(`spec.access.delegated.permissions`).

| Value | Default | Description |
|---|---|---|
| `prometheus.url` | `http://kube-prometheus-stack-prometheus.monitoring.svc:9090` | In-cluster Prometheus HTTP API |
| `dashboards.overrides` | `{}` | Dashboards added or replaced by provider (see [Custom dashboards](#custom-dashboards)) |
| `dashboards.existingConfigMap` | `""` | Your own ConfigMap with `dashboards.yaml`; wins over `overrides` |
| `plugin.extensionPoints[0].providers` | see [values.yaml](charts/plugin-metrics/values.yaml) | Providers that get the Metrics tab |
| `openeverest.url` | `""`: `http://openeverest-server.<namespace>.svc:8080` | OpenEverest API the backend authorizes against (`OPENEVEREST_URL`) |
| `openeverest.namespace` | `""`: the release's namespace | Namespace OpenEverest runs in (`OPENEVEREST_NAMESPACE`) |
| `compatibility.acknowledge.coreVersion` | `""` | OpenEverest release to run this build on although it does not support it |

## API

Served under `/v1/clusters/{cluster}/plugins/plugin-metrics` by the OpenEverest API server.

| Endpoint | Returns |
|---|---|
| `GET /api/dashboard?namespace=&instance=` | The active source and its status, and the panels it can fill |
| `GET /api/panels/{id}?namespace=&instance=&range=1h\|24h` | The panel's series; limit lines have `kind: limit` |
| `GET /api/metrics?namespace=&instance=` | The instance's raw metrics with type and description (explorer sources only) |
| `GET /api/explore?namespace=&instance=&metric=&type=&range=` | One raw metric charted by type: counters as a per-second rate, histograms as p99, summaries as the average, gauges as is |

Explored queries are built on the backend from a validated metric name and are
scoped like dashboard queries, so they cannot read other instances' metrics.

## Development

```bash
npm install
make test             # backend + frontend tests
make build-frontend   # dist/main.js
make docker-build IMG=<registry>/plugin-metrics:dev
```

### Local environment (Tilt)

```bash
cp dev/.env.example dev/.env   # OPENEVEREST_VERSION defaults to 2.0.0-rc.1
make dev-up                    # k3d cluster + tilt up
```

[dev/Tiltfile](dev/Tiltfile) installs the released OpenEverest core,
kube-prometheus-stack, the Milvus provider and a small standalone instance
with Prometheus monitoring on ([dev/demo-instance.yaml](dev/demo-instance.yaml)),
then rebuilds and redeploys the plugin on every change. Open the UI at
http://localhost:8080 (admin / `UI_ADMIN_PASSWORD`) and Prometheus at
http://localhost:9090. Each dependency can be turned off in `dev/.env` to
reuse one you already run. `make dev-down` stops Tilt; `make dev-destroy`
also deletes the cluster.

### Releasing

Push a `vX.Y.Z` (or `vX.Y.Z-<suffix>`) tag. The release workflow builds the
bundle and a multi-arch image, pushes the image and the Helm chart to GHCR
(`oci://ghcr.io/openeverest/charts/plugin-metrics`) and creates a GitHub
release with notes.

The chart carries the OpenEverest version the plugin was built for, in the
annotation `openeverest.io/contract-version` of `Chart.yaml` and of the Plugin.
Plugin Hub reads it to tell which OpenEverest a release works with. To move to
another OpenEverest version, do not edit it by hand:

```bash
(cd tools && go get github.com/openeverest/openeverest/provider-sdk/v2@v<version> && go mod tidy)
make generate
```

CI runs `make verify`, and the release fails unless the stamp is a released
OpenEverest version.

The frontend is an ES module loaded by the Everest UI and shares the host's
React (see [vite.config.ts](vite.config.ts)). The backend embeds it and serves
it at `/main.js`.

## Roadmap

- More sources: Prometheus endpoints registered through a `MonitoringDestination`.
- Dashboards for more providers.
