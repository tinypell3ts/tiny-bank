# deploy/AGENTS.md

Rules for everything under `deploy/`. The root [AGENTS.md](../AGENTS.md) still applies. Background and reasons are in [ADR-0002](../docs/adr/0002-run-everything-in-docker-on-kubernetes.md).

## Layout

```
deploy/
├── kind/cluster.yaml     # local cluster: one node, name set by CLUSTER in the Makefile
├── charts/service/       # THE chart, shared by every service
├── charts/service/ci/    # extra values chart-check renders, for features no service uses yet
├── cnpg/values.yaml       # CloudNativePG operator settings (runs Postgres for services)
├── jaeger/values.yaml     # Jaeger settings: receives traces over OTLP, keeps them in memory, shows them
├── strimzi/values.yaml    # Strimzi operator settings (runs Kafka, in the kafka namespace)
├── kafka/                 # the Kafka cluster (kafka.yaml) and its topics (topics.yaml), as Strimzi objects
├── kafka-ui/values.yaml   # Kafka UI settings: read-only, decodes messages with the contracts in proto/
├── monitoring/values.yaml # kube-prometheus-stack settings for the local cluster
├── monitoring/dashboards/ # Grafana dashboards as JSON, loaded by `make dashboards`
└── values/<service>.yaml # per-service settings, kept as small as possible
```

## Rules

- **One chart.** Never create a chart per service. If a service needs something the chart can't do, add it to `charts/service` behind a value with a safe default, so every service can use it.
- **Values files stay small.** A service's values file says what's different about that service, usually just `name` and `image.repository`. Settings every service should get belong in the chart's `values.yaml`.
- **Only target the local cluster.** Every command passes `--kube-context kind-tiny-bank` (or `--context`). Never rely on kubectl's current context. The `Tiltfile` refuses to run anywhere else.
- **Never deploy a fixed tag.** Deploy content-tagged images (`make deploy` → `build-<hash>`, Tilt → `tilt-<hash>`). A fixed tag like `:dev` looks unchanged to Kubernetes, so the old code keeps running.
- **Keep the security defaults.** Pods run as non-root with a numeric UID (`USER 65532:65532` in the Dockerfile), a read-only root filesystem, no privilege escalation, all capabilities dropped, and no service-account token. Loosen one only with an ADR explaining why.
- **Startup probe first.** Every pod has a startup probe on `/healthz` (up to 150s). Until it passes, Kubernetes runs no liveness or readiness checks, so a service that connects and migrates before listening isn't restarted mid-start. Keep a service's own startup timeout (2 minutes for `cmd/account`) below 150s.
- **Liveness never checks dependencies.** `/healthz` reports only "the process is alive". Database or Kafka checks belong in `/readyz`, otherwise a dependency blip restarts every pod at once.
- **Keep shutdown timings consistent.** `terminationGracePeriodSeconds` is computed as `preStopSleepSeconds + shutdownTimeoutSeconds + 5`. Change those two values, never the grace period directly. The app reads `SHUTDOWN_TIMEOUT` from the same value.
- **Memory limit, no CPU limit.** Set memory requests and limits, and CPU requests only. CPU limits throttle the app even on an idle node.
- **Size memory from a load test, and let Go see the limit.** The chart's default limit (64 MiB) suits a quiet service like `hello`. A service under real load sets its own in its values file, sized from what it used under `make load-journals` or similar, with room for bursts (the ledger peaked at 58 MB and has 256 MiB). The chart passes the container's limit to the service as `MEMORY_LIMIT_BYTES`, and `kit.Main` gives Go's garbage collector 90% of it, so Go works to stay under the limit instead of letting the heap double and the pod be `OOMKilled`. The other 10% covers memory Go doesn't count. Don't set `GOMEMLIMIT` in a values file: it overrides this and drifts from the limit.
- **Third-party charts are pinned.** Their versions live in the Makefile (`MONITORING_CHART_VERSION`, `CNPG_CHART_VERSION`, `JAEGER_CHART_VERSION`, `STRIMZI_CHART_VERSION`). Bump one on purpose, run its target (`make monitoring`, `make cnpg`, `make jaeger`, `make strimzi`), and check it works before committing: Grafana and Prometheus targets for monitoring, a database becoming ready for CloudNativePG, a trace showing up in the Jaeger UI, the operator running for Strimzi.
- **Install order: monitoring, then CloudNativePG, then services.** Each one needs CRDs from the one before. Tilt enforces this order with `resource_deps`: `cnpg` waits for `monitoring`, and every `go_service` waits for both.
- **Topics are declared in git.** Every topic is a `KafkaTopic` in `kafka/topics.yaml`, with its partitions, retention and a disk budget: a partition can hold its `retention.bytes` plus one `segment.bytes`, and every topic's total must fit the 1 GiB volume with room for Kafka's own topics. `make kafka` waits for every topic, so a change Kafka refuses (fewer partitions) fails it; `auto.create.topics.enable` is off, so a client can't create one by writing to a name it made up. Add a topic there before any service writes to it.
- **Kafka is internal only.** One plaintext listener on a `ClusterIP` Service (`tiny-bank-kafka-bootstrap.kafka:9092`). Never add an external listener (`nodeport`, `loadbalancer`, `route`, `ingress`). The brokers run with Strimzi's restricted pod-security profile, set on the operator (`STRIMZI_POD_SECURITY_PROVIDER_CLASS`); it doesn't make their root filesystem read-only.
- **Never delete Strimzi's CRDs either.** Deleting the `kafkas.kafka.strimzi.io` CRD deletes every Kafka cluster with it, and the messages in it. `make strimzi-down` removes only the operator; Helm leaves CRDs in place.
- **Never delete CloudNativePG's CRDs.** Deleting the `clusters.postgresql.cnpg.io` CRD deletes every database with it. The chart keeps its CRDs on `helm uninstall` (`make cnpg-down` only removes the operator), so leave it that way.
- **`deploy/monitoring/values.yaml` is local-only.** Grafana has no login and everyone is admin. Never reuse it for a shared cluster.
- **Kafka UI is local-only and read-only.** Anyone who can open it can read every message, so it stays a `ClusterIP` Service, port-forwarded to localhost only (`localhost:8085`), and the cluster is `readOnly` in it: no sending, deleting or changing topics from the UI. It decodes messages with the contracts, which `make kafka-ui` puts in a ConfigMap from `proto/`: a new event's `.proto` goes in that list, its volume mounts and `protobufMessageNameByTopic`. Its chart runs it non-root with no privilege escalation and all capabilities dropped, but its root filesystem isn't read-only (the app writes to it) and it gets a service-account token, with no roles bound.
- **Jaeger is local-only too, and keeps the pod defaults.** Its UI has no login, so it stays a `ClusterIP` Service, port-forwarded to localhost only (never `--address 0.0.0.0`, whatever the chart's install notes suggest). Its traces live in memory and are lost on restart. `deploy/jaeger/values.yaml` gives it the same hardening as our pods: non-root, a read-only root filesystem, no privilege escalation, all capabilities dropped and no service-account token.
- **Service APIs are internal until Phase 12.** Services have no authentication yet: the account API lets any caller act for any customer. Keep their Kubernetes Services `ClusterIP` and add no Ingress or `LoadBalancer` until the edge gateway checks who the caller is.
- **Every service is scraped.** The chart creates a `ServiceMonitor` for each service, so Prometheus scrapes `GET /metrics` on the `http` port without extra setup. That needs the monitoring stack's CRDs, so the monitoring stack is installed first: Tilt waits for it, and `scripts/deploy.sh` stops with "Run: make monitoring" if it's missing.
- **Dashboards live in git.** Grafana dashboards are JSON files in `monitoring/dashboards/`, each with a fixed `uid`. Changes made in the Grafana UI are lost when its pod restarts, so build in the UI, then use *Export → Export as JSON* and save over the file. Panels about service traffic filter out probes and scrapes with `http_route!~"/healthz|/readyz|/metrics"`.
- **One database per service, declared in the chart.** A service that stores data sets `database.enabled: true` in its values file. The chart then creates a CloudNativePG `Cluster` called `<name>-db`, a `PodMonitor` so Prometheus scrapes Postgres, and a `DATABASE_URL` env var. That variable is read from the `<name>-db-app` secret the operator generates. Never hard-code database passwords, and never let two services share a database: services talk to each other through their APIs.
- **Custom resources are validated too.** `make chart-check` checks custom types like `ServiceMonitor` against schemas from the [CRDs catalog](https://github.com/datreeio/CRDs-catalog), pinned to one commit by `CRD_SCHEMAS` in the Makefile. A new custom type must have a schema there, otherwise the check fails.
- **Teardown deletes data.** A service's database (`<name>-db`) belongs to its release: its storage is owned by the CloudNativePG `Cluster`, so `make dev-down`, `make undeploy` and `make cluster-down` all delete the database and every row in it. Locally that's fine, but say so wherever these commands are suggested. Stop Tilt with Ctrl-C instead to keep the data. The notification service's feeds don't come back by themselves after a teardown that leaves Kafka running: Kafka remembers how far the `notification` group had read, so the new database gets only later events. Moving the group back to the start refills them with what Kafka still has, about a week ([how](../docs/phases/11-notification-service.md#how-to-verify)).
- **Don't mix `make dev` and `make deploy` for the same service.** Both create the same resources. Use `make dev-down` or `make undeploy` first, which deletes the service's database.

## Checking changes

```bash
make chart-check   # helm lint + kubeconform for every values file (CI runs this too)
make dev           # then watch the Tilt dashboard (localhost:10350) go green
```

When you add a template or value, check it renders for every service: `make chart-check` loops over `deploy/values/*.yaml` and `charts/service/ci/*.yaml`. If no service turns a feature on yet, add a `ci/` values file that does, so its templates are still validated.

## Adding a service

1. `cmd/<name>/main.go`: `var run = db.Run("<name>", <service>.Migrations(), routes)` and `kit.Main("<name>", run)` for a service with a database (see `cmd/ledger`), or like `cmd/hello` without one. Settings of its own go under `config:` in its values file, like the ledger's `ACCOUNT_URL: http://account`: another service is reached at `http://<name>`, its Service on port 80.
2. `deploy/values/<name>.yaml` with `name` and `image.repository: tiny-bank/<name>`. Add `database: {enabled: true}` if it stores data.
3. One line in the `Tiltfile`: `go_service('<name>', port=<next free localhost port>)`. If its values file turns on `database.enabled`, `go_service` also adds a `<name>-db` row with the database's pods and logs. The Tilt dashboard groups each service's rows under its name, so the account group shows `account` and `account-db` together.
4. `make chart-check`, then `make dev`.
