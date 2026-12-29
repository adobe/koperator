---
title: Grafana Dashboards
shorttitle: Grafana Dashboards
weight: 10
---

These ready-to-import [Grafana](https://grafana.com/) dashboards visualize a Koperator-managed Kafka cluster. They read the metrics produced by the [JMX exporter and ServiceMonitors]({{< relref "/docs/monitoring" >}}) described above, plus a couple of optional, commonly-paired components noted below.

| Dashboard | File | Requires |
|---|---|---|
| [Kafka Looking Glass](#kafka-looking-glass) | [`kafka-looking-glass.json`](kafka-looking-glass.json) | JMX exporter metrics, [Adobe KMinion](https://github.com/adobe/kminion), kube-state-metrics, [Cruise Control]({{< relref "/docs/cruisecontroloperation.md" >}}) |
| [Kafka Topic](#kafka-topic) | [`kafka-topic.json`](kafka-topic.json) | JMX exporter metrics, [Adobe KMinion](https://github.com/adobe/kminion) |
| [Kafka Consumers](#kafka-consumers) | [`kafka-consumers.json`](kafka-consumers.json) | JMX exporter metrics, [Adobe KMinion](https://github.com/adobe/kminion) |

All three dashboards share the same Prometheus-datasource variable (`data_source`) and, where applicable, a `kubernetes_namespace` / `cluster_name` variable pair — `cluster_name` maps to the name of your `KafkaCluster` custom resource.

The dashboards need no recording rules. The metrics must have these labels, or panels stay empty:

- **Brokers**: `kafka_cr` and `brokerId`. The ServiceMonitor in the [Prometheus sample](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kafkacluster-prometheus.yaml) adds both.
- **KMinion**: `kafka_cr` with the name of your `KafkaCluster`, and the namespace of the cluster. Install Adobe KMinion in that namespace, and add the label in its ServiceMonitor. For an example, see [kminion-values.yaml](https://github.com/adobe/koperator/blob/gh-pages/content/docs/e2e-tutorial/files/kminion-values.yaml).

With the original KMinion, two panels of Kafka Looking Glass stay empty: `Consumer Groups` and `Topics by no of partitions`.

## Kafka Looking Glass

A cluster-wide health and performance overview: broker/ZooKeeper quorum status, under-replicated and offline partitions, throughput, replication lag, broker CPU/memory/disk/JVM/GC, consumer lag, and Cruise Control rebalance status.

Select the namespace of ZooKeeper in `ZooKeeper namespace`. The disk panels compare the size of the logs with the size that the PVCs request.

A few rows depend on components that aren't part of a default Koperator install and can be safely removed if unused:

- **Authorization** — expects a custom Kafka authorizer plugin exporting `kafka_authorizer_*` JMX metrics (Kafka's built-in ACL authorizer does not emit these). Adjust the metric prefix/labels to match your own authorizer, or delete the row.
- **Envoy panels** (`Envoy Unhealthy Kafka`, `Envoy Instances`, `Envoy connections`) — only apply if brokers are fronted by an [Envoy](https://www.envoyproxy.io/) proxy for [external access]({{< relref "/docs/external-listener" >}}).

## Kafka Topic

Per-topic drill-down: partition count, replication factor, ISR status, retention/cleanup-policy configuration, and throughput for a single topic selected via the `kafka_topic` variable. Includes an optional `Operations By User` panel with the same custom-authorizer dependency as the Looking Glass Authorization row.

The topic settings, for example the retention time, are labels that KMinion adds only for the keys in `infoMetric.configKeys`. The `kminion-values.yaml` above lists them.

## Kafka Consumers

Consumer-group lag, membership, and consume-vs-produce rate, selected via the `kafka_topic` and `consumer_group` variables. The metrics come from KMinion, except the offsets per partition and the fetch session evictions, which come from the brokers.

## Importing a dashboard

**Grafana UI**: *Dashboards → New → Import*, upload the JSON file, and map the `data_source` prompt to your Prometheus datasource.

**GitOps / sidecar**: ship the JSON as a `ConfigMap` labeled for your Grafana dashboard sidecar (for example, the `grafana` or `kube-prometheus-stack` Helm charts' `sidecar.dashboards` feature, which watches for the `grafana_dashboard` label):

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: kafka-topic-dashboard
  labels:
    grafana_dashboard: "1"
binaryData:
  kafka-topic.json: <base64-encoded contents of kafka-topic.json>
```
