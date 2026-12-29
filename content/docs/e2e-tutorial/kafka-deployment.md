---
title: Kafka Cluster Deployment
weight: 50
---

In this section, you will deploy a demonstration Kafka cluster with monitoring,
alerting, and dashboards. It uses simulated availability zones and plaintext
listeners. Do not use this configuration unchanged in production.

## Overview

We'll deploy:

1. **A 6-broker Kafka cluster** distributed across 3 availability zones
2. **Prometheus monitoring** with ServiceMonitor resources and KMinion
3. **Prometheus rules** for diagnostic alerts
4. **Grafana dashboard** for Kafka metrics visualization
5. **Cruise Control** for cluster management and rebalancing

## 1. Deploy Kafka Cluster

### Create the Kafka Cluster

Create the `KafkaCluster` resource with [simplekafkacluster.yaml](https://github.com/adobe/koperator/blob/gh-pages/content/docs/e2e-tutorial/files/simplekafkacluster.yaml). It has six brokers in three groups, one group for each zone. It uses Kafka 3.9, because this tutorial runs Kafka with ZooKeeper, and Kafka 4 supports only [KRaft mode]({{< relref "/docs/kraft.md" >}}).

```bash
cd $TUTORIAL_FILES
kubectl create -n kafka -f simplekafkacluster.yaml
```

### Monitor Cluster Deployment

Watch the cluster deployment progress:

```bash
# Watch KafkaCluster status
kubectl get kafkacluster kafka -n kafka -w -o wide
# Press Ctrl+C to stop watching when cluster is ready

# Check broker pods
kubectl get pods -n kafka -l kafka_cr=kafka

# Check all resources in kafka namespace
kubectl get all -n kafka
```

**Expected output (after 5-10 minutes):**
```
NAME    CLUSTER STATE    CLUSTER ALERT COUNT   LAST SUCCESSFUL UPGRADE   UPGRADE ERROR COUNT   AGE
kafka   ClusterRunning   0                                               0                     10m

NAME                                    READY   STATUS    RESTARTS   AGE
pod/kafka-101-xyz123                    1/1     Running   0          8m
pod/kafka-102-abc456                    1/1     Running   0          8m
pod/kafka-201-def789                    1/1     Running   0          8m
pod/kafka-202-ghi012                    1/1     Running   0          8m
pod/kafka-301-jkl345                    1/1     Running   0          8m
pod/kafka-302-mno678                    1/1     Running   0          8m
pod/kafka-cruisecontrol-xyz789          1/1     Running   0          6m
```

## 2. Configure Monitoring

### Create the ServiceMonitors

The ServiceMonitors tell Prometheus to collect the metrics of Kafka, Cruise Control, and ZooKeeper. They also add labels such as `kafka_cr` and `brokerId`, which the dashboard needs:

```bash
cd $TUTORIAL_FILES

kubectl apply -n kafka -f kafkacluster-prometheus-monitoring.yaml
kubectl apply -n zookeeper -f zookeeper-prometheus-monitoring.yaml
```

### Install KMinion {#kminion}

[Adobe KMinion](https://github.com/adobe/kminion) reads the lag of consumer groups and the size of topics from the Kafka API. The dashboard uses its metrics. Install it when all brokers are ready:

```bash
helm install kminion oci://ghcr.io/adobe/helm-charts/kminion \
  --namespace kafka \
  --version 2.4.2-adobe-20261212 \
  -f kminion-values.yaml \
  --wait --timeout 180s
```

After about a minute, Prometheus shows `1` for `kminion_exporter_up`:

```bash
kubectl get --raw '/api/v1/namespaces/default/services/monitoring-kube-prometheus-prometheus:9090/proxy/api/v1/query?query=kminion_exporter_up' | jq .
```

### Create AlertManager Rules

Set up diagnostic alerts for Kafka monitoring. These rules do not change the
broker count. For a separate action policy and delivery configuration, see
[Broker autoscaling]({{< relref "/docs/autoscale.md" >}}).

```bash
# Create PrometheusRule for Kafka alerting
kubectl apply -n kafka -f - <<EOF
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: kafka-diagnostic-alerts
  namespace: kafka
  labels:
    app: kafka
    release: monitoring
spec:
  groups:
  - name: kafka.rules
    rules:
    - alert: KafkaOfflinePartitions
      expr: kafka_controller_kafkacontroller_offlinepartitionscount > 0
      for: 5m
      labels:
        severity: critical
      annotations:
        summary: "Kafka has offline partitions"
        description: "Kafka cluster {{ \$labels.instance }} has {{ \$value }} offline partitions"
    
    - alert: KafkaUnderReplicatedPartitions
      expr: kafka_server_replicamanager_underreplicatedpartitions > 0
      for: 5m
      labels:
        severity: warning
      annotations:
        summary: "Kafka has under-replicated partitions"
        description: "Kafka cluster {{ \$labels.instance }} has {{ \$value }} under-replicated partitions"
    
    - alert: KafkaHighProducerRequestRate
      expr: rate(kafka_network_requestmetrics_requests_total{request="Produce"}[5m]) > 1000
      for: 10m
      labels:
        severity: warning
      annotations:
        summary: "High Kafka producer request rate"
        description: "Kafka producer request rate is {{ \$value }} requests/sec"
    
    - alert: KafkaLowProducerRequestRate
      expr: rate(kafka_network_requestmetrics_requests_total{request="Produce"}[5m]) < 100
      for: 30m
      labels:
        severity: info
      annotations:
        summary: "Low Kafka producer request rate"
        description: "Kafka producer request rate is {{ \$value }} requests/sec"
EOF
```

## 3. Load the Grafana Dashboards

Load the [Grafana dashboards]({{< relref "/docs/monitoring/grafana-dashboards" >}}) as a `ConfigMap`, which Grafana finds by its label:

```bash
cd $TUTORIAL_FILES/../../monitoring/grafana-dashboards
kubectl create configmap kafka-dashboards -n default \
  --from-file=kafka-looking-glass.json \
  --from-file=kafka-topic.json \
  --from-file=kafka-consumers.json
kubectl label configmap kafka-dashboards -n default grafana_dashboard=1
```

- Kafka Looking Glass shows the health and the performance of the cluster. The panels for Envoy and an authorizer show `Not configured`, because this tutorial does not install them.
- Kafka Topic shows one topic in detail.
- Kafka Consumers shows the lag and the rate of a consumer group. It stays empty until a group reads messages.

## 4. Verify Deployment

### Check Cluster Status

```bash
# Describe the KafkaCluster
kubectl describe kafkacluster kafka -n kafka

# Check broker distribution across zones
kubectl get pods -n kafka -l kafka_cr=kafka -o wide

# Check persistent volumes
kubectl get pv,pvc -n kafka
```

### Access Cruise Control

```bash
# Port forward to Cruise Control (in a separate terminal)
kubectl port-forward -n kafka svc/kafka-cruisecontrol-svc 18090:8090 &

# Check Cruise Control status (optional)
curl -s 'http://localhost:18090/kafkacruisecontrol/state?json=true' | jq .
```

### Verify Monitoring Integration

```bash
# Check if Prometheus is scraping Kafka metrics
kubectl port-forward -n default svc/monitoring-kube-prometheus-prometheus 9090 &

# Visit http://localhost:9090 and search for kafka_ metrics
```

### Access the Kafka Looking Glass Dashboard

```bash
# Get Grafana admin password
kubectl get secret --namespace default monitoring-grafana \
  -o jsonpath="{.data.admin-password}" | base64 --decode
echo ""

# Port forward to Grafana
kubectl port-forward -n default svc/monitoring-grafana 3000:80 &
```

Visit http://localhost:3000 and:
1. Login with admin/[password from above]
2. Navigate to Dashboards → Browse
3. Look for "Kafka Looking Glass" dashboard
4. The dashboard should show real-time metrics from your Kafka cluster

Select `kafka` as the namespace and as the name of the cluster.

## Next Steps

With your Kafka cluster successfully deployed and monitoring configured, you can now proceed to test the deployment. Continue to the [Testing and Validation]({{< relref "testing.md" >}}) section to create topics and run producer/consumer tests.

---

> **Note**: The cluster deployment may take 10-15 minutes to complete. The brokers will be distributed across the three availability zones you configured earlier, providing high availability and fault tolerance.
