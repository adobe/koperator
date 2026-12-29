---
title: Scale with Alerts
weight: 75
---

This section is optional. Prometheus alerts tell Koperator to add a broker, remove a broker, or add a disk. Read [Broker autoscaling and alert actions]({{< relref "/docs/autoscale.md" >}}) first to see how this works.

{{< warning >}}The sample alerts change the cluster. `PartitionCountLow` removes a broker when any broker has fewer than 5 partitions for 3 minutes, for example a broker that Koperator just added. Use them only in this test cluster.{{< /warning >}}

## Before You Start

- Run the [smoke test]({{< relref "testing.md" >}}) first. `--replace-broker` does not run while the scaling alerts exist.
- Make sure that Docker has free disk space, because new brokers and disks use more of it.
- Do not set `cruiseControlConfig.capacityConfig` in the `KafkaCluster`. Koperator then gives Cruise Control the real capacity of each broker, also for new disks.

## Test the Alerts Offline

This test does not need a cluster. It uses `promtool`, which is part of the [Prometheus release](https://github.com/prometheus/prometheus/releases), and checks when each alert fires:

```bash
cd $TUTORIAL_FILES
sh tests/test_prometheus_rules.sh
```

## Create the Alerts

If you do not want Koperator to remove brokers, delete the `PartitionCountLow` rule from [kafkacluster-prometheus-autoscale.yaml](https://github.com/adobe/koperator/blob/gh-pages/content/docs/e2e-tutorial/files/kafkacluster-prometheus-autoscale.yaml) first.

```bash
cd $TUTORIAL_FILES
kubectl apply -n kafka -f kafkacluster-prometheus-autoscale.yaml
```

`monitoring-values.yaml` already sends these alerts to Koperator. The threshold of `BrokerOverLoaded` is low, so the alert can fire without client traffic.

## Watch the Changes

```bash
# The brokers in the KafkaCluster
kubectl get kafkacluster kafka -n kafka -o jsonpath='{.spec.brokers[*].id}{"\n"}'

# What Koperator does with the alerts
kubectl logs -n kafka -l app.kubernetes.io/instance=kafka-operator -c manager -f
```

## Stop Scaling

```bash
kubectl delete -n kafka -f $TUTORIAL_FILES/kafkacluster-prometheus-autoscale.yaml
```

This keeps the brokers and disks that Koperator added.

## Next Steps

Continue to the [Troubleshooting]({{< relref "troubleshooting.md" >}}) section.
