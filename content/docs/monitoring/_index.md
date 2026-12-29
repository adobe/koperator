---
title: Monitoring Apache Kafka on Kubernetes
shorttitle: Monitoring
weight: 600
---



This documentation shows you how to enable custom monitoring on an Apache Kafka cluster installed using the [Koperator]({{< relref "/docs/" >}}).

## Using Helm for Prometheus

By default, the Koperator does not set annotations on the broker pods. To set annotations on the broker pods, specify them in the KafkaCluster CR. Also, you must open port 9020 on brokers and in CruiseControl to enable scraping. For example:

```yaml
brokerConfigGroups:
  default:
    brokerAnnotations:
      prometheus.io/scrape: "true"
      prometheus.io/port: "9020"

...

cruiseControlConfig:
  cruiseControlAnnotations:
    prometheus.io/port: "9020"
    prometheus.io/scrape: "true"
```

Prometheus must be configured to recognize these annotations. The following example contains the required config.

```yaml
# Example scrape config for pods
#
# The relabeling allows the actual pod scrape endpoint to be configured via the
# following annotations:
#
# * `prometheus.io/scrape`: Only scrape pods that have a value of `true`
# * `prometheus.io/path`: If the metrics path is not `/metrics` override this.
# * `prometheus.io/port`: Scrape the pod on the indicated port instead of the default of `9102`.
- job_name: 'kubernetes-pods'

  kubernetes_sd_configs:
    - role: pod

  relabel_configs:
    - source_labels: [__meta_kubernetes_pod_annotation_prometheus_io_scrape]
      action: keep
      regex: true
    - source_labels: [__meta_kubernetes_pod_annotation_prometheus_io_path]
      action: replace
      target_label: __metrics_path__
      regex: (.+)
    - source_labels: [__address__, __meta_kubernetes_pod_annotation_prometheus_io_port]
      action: replace
      regex: ([^:]+)(?::\d+)?;(\d+)
      replacement: $1:$2
      target_label: __address__
```

If you are using the provided [CR](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/banzaicloud_v1beta1_kafkacluster.yaml), the operator installs the official [jmx exporter](https://github.com/prometheus/jmx_exporter) for Prometheus.

To change this behavior, modify the following lines at the end of the CR.

```yaml
monitoringConfig:
  # jmxImage describes the used prometheus jmx exporter agent container
  jmxImage: "ghcr.io/adobe/koperator/jmx-javaagent:1.7.0"
  # pathToJar describes the path to the jar file in the given image
  pathToJar: "/jmx_prometheus_javaagent.jar"
  # kafkaJMXExporterConfig describes jmx exporter config for Kafka
  kafkaJMXExporterConfig: |
    lowercaseOutputName: true
```

### Use your own metrics exporter {#own-exporter}

The variable `JMX_EXPORTER_AGENT` names the exporter that Kafka starts, as `<jar>=9020:<config file>`. To use your own, set it in the `envs` of the broker configuration:

```yaml
envs:
  - name: JMX_EXPORTER_AGENT
    value: "/opt/my-exporter/exporter.jar=9020:/opt/my-exporter/config.yaml"
```

An empty value starts no exporter. Something must still answer on port 9020, because the operator reads the Kafka version there, and the readiness check of KRaft controllers uses it.

## Using the ServiceMonitors

To use ServiceMonitors, we recommend to use Kafka with unique service/broker instead of headless service.

Configure the CR the following way:

```yaml
  # Specify if the cluster should use headlessService for Kafka or individual services
  # using service/broker may come in handy in case of service mesh
  headlessServiceEnabled: false
```

Disabling Headless service means the operator will set up Kafka with unique services per broker.

Once you have a cluster up and running, create as many ServiceMonitors as brokers.

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: kafka-0
spec:
  selector:
    matchLabels:
      app: kafka
      brokerId: "0"
      kafka_cr: kafka
  endpoints:
  - port: metrics
    interval: 10s
```

## Grafana Dashboards

Once metrics are flowing into Prometheus, see [Grafana Dashboards]({{< relref "grafana-dashboards" >}}) for a set of ready-to-import Grafana dashboards covering cluster health, per-topic detail, and consumer-group lag.

## Alert actions

Diagnostic alerts notify people. Action alerts carry a supported `command`
annotation and can change brokers or storage. Koperator's upstream monitoring
sample contains action alerts, so do not apply it as a notification-only example.
See [Broker autoscaling and alert actions]({{< relref "/docs/autoscale.md" >}})
for policy limits and receiver configuration.

## Cluster health and events

`status.state` of the `KafkaCluster` is `ClusterDegraded` when the cluster is not healthy, and the operator records `Warning` events for problems that need a person. For the conditions, the status fields, and the event reasons, see [Cluster health]({{< relref "/docs/operations.md#cluster-health" >}}).

## Operator metrics

Koperator {{< param "latest_version" >}} exposes these Kubernetes REST-client
metrics on the existing operator metrics endpoint:

- `rest_client_request_duration_seconds`
- `rest_client_dns_resolution_duration_seconds`
- `rest_client_request_size_bytes`
- `rest_client_response_size_bytes`
- `rest_client_rate_limiter_duration_seconds`
- `rest_client_request_retries_total`

The existing `rest_client_requests_total` counter remains enabled. Metric
families appear after the corresponding operation occurs. DNS and retry metrics
can be absent until a lookup or retry is needed.

For example, measure request rate, request latency, and throttling time:

```promql
sum by (method, code) (rate(rest_client_requests_total[5m]))
```

```promql
histogram_quantile(0.99,
  sum by (verb, le) (rate(rest_client_request_duration_seconds_bucket[5m])))
```

```promql
sum by (verb) (rate(rest_client_rate_limiter_duration_seconds_sum[5m]))
```

Keep cluster size, resource counts, workload, measurement duration, and leader
changes fixed when comparing results. Also record retries, queue depth,
reconcile duration, operator memory, and error rates. These metrics provide
instrumentation, not proof of improved performance.

No resource names, UIDs, or error messages are added as labels.

These are metrics of the operator, not of the Kafka JMX endpoint on port 9020.
By default, the operator serves them over plain HTTP. If nothing collects them,
install with `prometheusMetrics.enabled=false`. To let the Prometheus Operator
collect them, set `prometheusMetrics.podMonitor.enabled=true`.

To serve the metrics through an authentication proxy, set
`prometheusMetrics.authProxy.enabled=true`, which needs a cluster admin. The
proxy uses the service account of the operator to check who asks for the
metrics. The plain HTTP port of the pod stays open, also for the PodMonitor, so
restrict it with a `NetworkPolicy`.

## Cruise Control result persistence

Koperator retries conflicting execution-result status writes with a
fresh API-server read, without resubmitting the request. A failed refresh or a
change to the submitted task or target cluster stops that retry. This behavior
does not apply to `/state` health probes and does not guarantee exactly-once
execution. A later reconcile can resubmit work whose result was not recorded.

When you delete an operation while its cluster is live, the operator keeps
polling the original task ID. If the cluster is gone or replaced, or is a
KRaft-only cluster that is being deleted, the operator removes the finalizer of
the operation without stopping the task. For a ZooKeeper cluster that is being
deleted, the operator still stops a running task first. The operator checks the
cluster before each request, but a cluster deletion that starts after this check
can still race with a request to Cruise Control.

When Cruise Control confirms the stop, the task can still be running. A rejected
stop leaves the finalizer in place. If a later poll omits the original task ID,
deletion can finish without confirmation of the task's outcome.

Do not delete a broker-drain operation to prove that its brokers are safe to
remove. Make sure that the drain completed in Cruise Control first. Inspect its
task history and use the task ID from the persistence error log when available.
See [Control Cruise Control operations]({{< relref "/docs/cruisecontroloperation.md#control-cruisecontroloperation" >}}).
