---
title: Common errors
weight: 100
---

## Upgrade failed

If you get the following error in the logs of the Koperator, update your KafkaCluster CRD. This error typically occurs when you upgrade your Koperator to a new version, but forget to update the KafkaCluster CRD.

```bash
Error: UPGRADE FAILED: cannot patch "kafka" with kind KafkaCluster: KafkaCluster.kafka.banzaicloud.io "kafka" is invalid
```

The recommended way to upgrade the Koperator is to upgrade the KafkaCluster CRD, then update the Koperator. For details, see {{% xref "/docs/upgrade-kafka-operator.md" %}}.

## CRD annotation is too long, or apply conflicts

A plain `kubectl apply` of the `KafkaCluster` CRD fails, because the CRD is larger than the annotation that client-side apply creates:

```bash
metadata.annotations: Too long: may not be more than 262144 bytes
```

Use server-side apply. If it reports conflicts with another field manager, for example because the CRD was first installed by Helm, add `--force-conflicts`:

```bash
kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkaclusters.yaml
```

## The operator is not allowed to read nodes

If you use rack awareness, or NodePort listeners with `nodePortNodeAddressType`, the operator must be able to read `Nodes`. Otherwise it logs a `forbidden` error for `nodes` and cannot reconcile the cluster. Install or upgrade the chart with `--set rbac.nodeAccess.enabled=true`, which needs a cluster admin.

In Koperator 0.34.0 and older, the cluster can stay unreconciled for several minutes after you grant the permission. Restart the operator to continue at once. Later releases try again every 30 seconds.

## A removed broker or its volume is not deleted

In releases after 0.34.0, the operator keeps a removed broker or disk until Kafka confirms that it holds no replicas. The `KafkaCluster` is then `ClusterDegraded`. The reason is in `status.retainedData`:

```bash
kubectl get kafkacluster kafka -n kafka -o jsonpath='{.status.retainedData}' | jq
```

For what to do, see [Remove brokers and disks]({{< relref "/docs/operations.md#remove-brokers-and-disks" >}}).
