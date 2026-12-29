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

### Create Kafka Cluster Configuration

Create the `KafkaCluster` resource. It uses Kafka 3.9, because this tutorial runs Kafka with ZooKeeper, and Kafka 4 supports only [KRaft mode]({{< relref "/docs/kraft.md" >}}).

```bash
# Create the KafkaCluster resource
kubectl create -n kafka -f - <<EOF
apiVersion: kafka.banzaicloud.io/v1beta1
kind: KafkaCluster
metadata:
  name: kafka
  namespace: kafka
spec:
  headlessServiceEnabled: true
  oneBrokerPerNode: true
  clusterImage: "ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1"
  zkAddresses:
    - "zk-client.zookeeper:2181"
  readOnlyConfig: |
    auto.create.topics.enable=true
    cruise.control.metrics.topic.auto.create=true
    cruise.control.metrics.topic.num.partitions=1
    cruise.control.metrics.topic.replication.factor=2
    cruise.control.metrics.topic.min.insync.replicas=1
    default.replication.factor=2
    log.segment.bytes=536870912
    min.insync.replicas=1
    num.partitions=3
    offsets.topic.replication.factor=2
    transaction.state.log.replication.factor=2
    transaction.state.log.min.isr=1
  rackAwareness:
    labels:
      - "topology.kubernetes.io/zone"
  brokerConfigGroups:
    default:
      brokerAnnotations:
        prometheus.io/scrape: "true"
        prometheus.io/port: "9020"
      storageConfigs:
        - mountPath: "/kafka-logs"
          pvcSpec:
            accessModes:
              - ReadWriteOnce
            resources:
              requests:
                storage: 1Gi
      serviceAccountName: "default"
      resourceRequirements:
        limits:
          cpu: "2"
          memory: "4Gi"
        requests:
          cpu: "1"
          memory: "2Gi"
  brokers:
    - id: 101
      brokerConfigGroup: "default"
    - id: 102
      brokerConfigGroup: "default"
    - id: 201
      brokerConfigGroup: "default"
    - id: 202
      brokerConfigGroup: "default"
    - id: 301
      brokerConfigGroup: "default"
    - id: 302
      brokerConfigGroup: "default"
  rollingUpgradeConfig:
    failureThreshold: 1
  listenersConfig:
    internalListeners:
      - name: internal
        type: plaintext
        containerPort: 29092
        usedForInnerBrokerCommunication: true
  cruiseControlConfig:
    config: |
      metadata.max.age.ms=60000
      client.id=kafka-cruise-control
      send.buffer.bytes=131072
      receive.buffer.bytes=131072
      request.timeout.ms=30000
      num.metric.fetchers=1
      metric.sampler.class=com.linkedin.kafka.cruisecontrol.monitor.sampling.CruiseControlMetricsReporterSampler
      sample.store.class=com.linkedin.kafka.cruisecontrol.monitor.sampling.KafkaSampleStore
      partition.metric.sample.store.topic=__KafkaCruiseControlPartitionMetricSamples
      broker.metric.sample.store.topic=__KafkaCruiseControlModelTrainingSamples
      sample.store.topic.replication.factor=2
      sample.store.topic.min.insync.replicas=1
      num.sample.loading.threads=8
      metric.sampler.partition.assignor.class=com.linkedin.kafka.cruisecontrol.monitor.sampling.DefaultMetricSamplerPartitionAssignor
      metric.sampling.interval.ms=120000
      partition.metrics.window.ms=300000
      num.partition.metrics.windows=1
      min.samples.per.partition.metrics.window=1
      broker.metrics.window.ms=300000
      num.broker.metrics.windows=20
      min.samples.per.broker.metrics.window=1
      capacity.config.file=config/capacity.json
      default.goals=com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkInboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkOutboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.CpuCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.PotentialNwOutGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkInboundUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkOutboundUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.CpuUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.TopicReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.LeaderReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.LeaderBytesInDistributionGoal
      goals=com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkInboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkOutboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.CpuCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.PotentialNwOutGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkInboundUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkOutboundUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.CpuUsageDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.TopicReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.LeaderReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.LeaderBytesInDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.PreferredLeaderElectionGoal
      hard.goals=com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkInboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkOutboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.CpuCapacityGoal
      min.valid.partition.ratio=0.95
      cpu.balance.threshold=1.1
      disk.balance.threshold=1.1
      network.inbound.balance.threshold=1.1
      network.outbound.balance.threshold=1.1
      replica.count.balance.threshold=1.1
      cpu.capacity.threshold=0.8
      disk.capacity.threshold=0.8
      network.inbound.capacity.threshold=0.8
      network.outbound.capacity.threshold=0.8
      cpu.low.utilization.threshold=0.0
      disk.low.utilization.threshold=0.0
      network.inbound.low.utilization.threshold=0.0
      network.outbound.low.utilization.threshold=0.0
      metric.anomaly.percentile.upper.threshold=90.0
      metric.anomaly.percentile.lower.threshold=10.0
      proposal.expiration.ms=60000
      max.replicas.per.broker=10000
      num.proposal.precompute.threads=1
      num.concurrent.partition.movements.per.broker=10
      execution.progress.check.interval.ms=10000
      anomaly.notifier.class=com.linkedin.kafka.cruisecontrol.detector.notifier.SelfHealingNotifier
      metric.anomaly.finder.class=com.linkedin.kafka.cruisecontrol.detector.KafkaMetricAnomalyFinder
      anomaly.detection.interval.ms=10000
      anomaly.detection.goals=com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkInboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.NetworkOutboundCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.CpuCapacityGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.ReplicaDistributionGoal,com.linkedin.kafka.cruisecontrol.analyzer.goals.DiskUsageDistributionGoal
      metric.anomaly.analyzer.metrics=BROKER_PRODUCE_LOCAL_TIME_MS_MAX,BROKER_PRODUCE_LOCAL_TIME_MS_MEAN,BROKER_CONSUMER_FETCH_LOCAL_TIME_MS_MAX,BROKER_CONSUMER_FETCH_LOCAL_TIME_MS_MEAN,BROKER_FOLLOWER_FETCH_LOCAL_TIME_MS_MAX,BROKER_FOLLOWER_FETCH_LOCAL_TIME_MS_MEAN,BROKER_LOG_FLUSH_TIME_MS_MAX,BROKER_LOG_FLUSH_TIME_MS_MEAN
      self.healing.enabled=true
      self.healing.broker.failure.enabled=true
      self.healing.goal.violation.enabled=true
      self.healing.metric.anomaly.enabled=true
      webserver.http.port=8090
      webserver.http.address=0.0.0.0
      webserver.http.cors.enabled=false
      webserver.http.cors.origin=http://localhost:8090/
      webserver.http.cors.allowmethods=OPTIONS,GET,POST
      webserver.http.cors.exposeheaders=User-Task-ID
      webserver.api.urlprefix=/kafkacruisecontrol/*
      webserver.ui.diskpath=./cruise-control-ui/dist/
      webserver.ui.urlprefix=/*
      webserver.request.maxBlockTimeMs=10000
      webserver.session.maxExpiryTimeMs=60000
      webserver.session.path=/
      webserver.accesslog.enabled=true
      webserver.accesslog.path=access.log
      webserver.accesslog.retention.days=14
EOF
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
cd $TUTORIAL_DIR/k8s-kafka-the-hard-way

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

## 3. Load Grafana Dashboard

The Kafka Looking Glass dashboard shows the health and the performance of the cluster. Load it as a `ConfigMap`, which Grafana finds by its label:

```bash
cd $TUTORIAL_DIR/k8s-kafka-the-hard-way
kubectl apply --server-side -n default -f grafana-dashboard.yaml
```

The panels for Envoy and some other optional components show `Not configured`, because this tutorial does not install them. For other clusters, see [Grafana dashboards]({{< relref "/docs/monitoring/grafana-dashboards" >}}).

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
