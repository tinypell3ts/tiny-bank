# Tilt dev loop for tiny-bank: `make dev` (or `tilt up`) builds every service,
# deploys it to the local kind cluster with the shared Helm chart, port-forwards it,
# and rebuilds and redeploys whenever you save a file. The dashboard is at
# http://localhost:10350. `tilt down` removes everything Tilt deployed.
#
# Tiltfiles are written in Starlark, a small Python-like language.

# Safety: only ever deploy to the local kind cluster, never whatever cluster
# kubectl happens to point at.
CONTEXT = 'kind-tiny-bank'
if k8s_context() != CONTEXT:
    fail('Tilt only runs against %s, but kubectl is on %s. Run `make cluster-up` first.' % (CONTEXT, k8s_context()))
allow_k8s_contexts(CONTEXT)

# A CloudNativePG Cluster runs pods, so tell Tilt to treat it as a workload,
# like a Deployment: it then gets its own resource with its pods and logs.
k8s_kind('Cluster', api_version='postgresql.cnpg.io/v1')

def go_service(name, port, needs=[]):
    """Build cmd/<name>, deploy it with the shared chart, and forward localhost:<port>.

    needs lists other resources it waits for, such as 'kafka'.
    """
    # Tilt tags each build with a content hash and loads it into kind itself,
    # so a code change always rolls out a new pod (like `make deploy`).
    # .dockerignore keeps docs and other non-Go edits from triggering rebuilds.
    docker_build(
        'tiny-bank/' + name,
        '.',
        build_args={'PKG': './cmd/' + name},
    )
    k8s_yaml(helm(
        'deploy/charts/service',
        name=name,
        values=['deploy/values/%s.yaml' % name],
    ))
    # Wait for the operators whose CRDs the shared chart uses: monitoring for the
    # ServiceMonitor, CloudNativePG for databases. (cnpg itself waits for monitoring.)
    # Tilt attaches the Deployment's Service by itself; the ConfigMap and
    # ServiceMonitor are listed so they don't land in "uncategorized".
    k8s_resource(
        name,
        objects=['%s:configmap' % name, '%s:servicemonitor' % name],
        port_forwards='%d:8080' % port,
        resource_deps=['monitoring', 'cnpg'] + needs,
        labels=[name],  # each service gets its own group: its app, plus its database if it has one
    )

    # A service with database.enabled gets a <name>-db resource next to it,
    # holding its Cluster and the PodMonitor that scrapes it. Without this they
    # don't match any resource by name and land in Tilt's "uncategorized".
    values = read_yaml('deploy/values/%s.yaml' % name)
    if values.get('database', {}).get('enabled'):
        k8s_resource(
            '%s-db' % name,
            objects=['%s-db:podmonitor' % name],
            resource_deps=['cnpg'],
            labels=[name],  # shown in the service's own group, next to its app
        )

# One line per service. Each gets its own localhost port.
go_service('hello', port=8080)
go_service('account', port=8081)
go_service('ledger', port=8082)
go_service('transaction', port=8083, needs=['kafka'])  # sends its events to Kafka
go_service('notification', port=8084, needs=['kafka'])  # reads them, to build each account's feed

# --- Monitoring: Prometheus + Grafana (kube-prometheus-stack) ---
# Installed with plain Helm through `make monitoring`, so it works the same with
# or without Tilt, and the chart's CRDs are handled by Helm. It reruns only when
# the values file changes. `tilt down` leaves it running (it's slow to install);
# `make monitoring-down` removes it.
local_resource(
    'monitoring',
    cmd='make monitoring',
    deps=['deploy/monitoring/values.yaml'],
    labels=['monitoring'],
)

# Edit a dashboard JSON file and save: Grafana shows the change within seconds.
local_resource(
    'dashboards',
    cmd='make dashboards',
    deps=['deploy/monitoring/dashboards'],
    resource_deps=['monitoring'],
    labels=['monitoring'],
)

# --- Postgres: the CloudNativePG operator ---
# Same pattern as monitoring: plain Helm through `make cnpg`, rerun only when
# its values change, left running by `tilt down`. It waits for monitoring
# because it creates a PodMonitor, which needs the monitoring stack's CRDs.
local_resource(
    'cnpg',
    cmd='make cnpg',
    deps=['deploy/cnpg/values.yaml'],
    resource_deps=['monitoring'],
    labels=['postgres'],
)

# --- Traces: Jaeger ---
# Same pattern again: plain Helm through `make jaeger`, rerun only when its
# values change, left running by `tilt down`. Its traces are kept in memory.
local_resource(
    'jaeger',
    cmd='make jaeger',
    deps=['deploy/jaeger/values.yaml'],
    labels=['tracing'],
)

# --- Kafka: the Strimzi operator ---
# Same pattern: plain Helm through `make strimzi`, rerun only when its values
# change, left running by `tilt down`. It runs Kafka for the Kafka objects in
# the "kafka" namespace.
local_resource(
    'strimzi',
    cmd='make strimzi',
    deps=['deploy/strimzi/values.yaml'],
    labels=['kafka'],
)

# The Kafka cluster and its topics: Strimzi objects in deploy/kafka/, applied
# with kubectl once the operator is up. Edit a topic and save to apply it.
# `tilt down` leaves it running; `make kafka-down` deletes it and its messages.
local_resource(
    'kafka',
    cmd='make kafka',
    deps=['deploy/kafka'],
    resource_deps=['strimzi'],
    labels=['kafka'],
)

# Kafka UI: browse topics, messages (decoded from proto/) and consumer groups,
# once Kafka is up. Rerun on a change to its values or to the contracts it
# decodes with.
local_resource(
    'kafka-ui',
    cmd='make kafka-ui',
    deps=['deploy/kafka-ui/values.yaml', 'proto/transaction/v1/transaction.proto', 'proto/transaction/v1/events.proto'],
    resource_deps=['kafka'],
    labels=['kafka'],
)

def forward(name, service, port, target, namespace='monitoring', dep='monitoring', label='monitoring'):
    """Forward localhost:<port> (localhost only) to a service in namespace, once dep is up.

    kubectl port-forward picks one pod and exits when that pod goes away (a
    rollout restart, an upgrade), so the loop starts it again a second later.
    """
    local_resource(
        name,
        serve_cmd='while true; do kubectl --context %s -n %s port-forward svc/%s %d:%d; sleep 1; done' % (CONTEXT, namespace, service, port, target),
        resource_deps=[dep],
        links=[link('http://localhost:%d' % port, name)],
        labels=[label],
    )

forward('grafana', 'monitoring-grafana', 3000, 80)
forward('prometheus', 'monitoring-prometheus', 9090, 9090)
forward('jaeger-ui', 'jaeger', 16686, 16686, namespace='jaeger', dep='jaeger', label='tracing')
forward('kafka-ui-web', 'kafka-ui', 8085, 80, namespace='kafka', dep='kafka-ui', label='kafka')
