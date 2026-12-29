---
title: Operate a Kafka cluster
shorttitle: Operations
weight: 260
---

This page describes how Koperator reports the health of a cluster, how it restarts brokers, and what it does when you remove brokers, disks, or a whole cluster.

## Cluster health {#cluster-health}

`status.state: ClusterRunning` means that the cluster is healthy. A `KafkaCluster` is `ClusterDegraded` when:

- a partition has no leader, or Kafka cannot be reached,
- a broker is down,
- a Cruise Control operation has failed and is retrying or paused, or
- data was kept because it could not be proven unused.

Under-replicated partitions alone do not make a cluster degraded. A new broker pod has five minutes to become ready before it counts as down. A failed operation with `errorPolicy: ignore` does not count until its time to live deletes it and the operator creates the task again.

These status fields say what is wrong:

| Field | Content |
| --- | --- |
| `status.degraded` | The number of partitions without a leader (`offlinePartitionCount`), the brokers that are down (`brokersDown`), and an error if Kafka cannot be asked (`kafkaError`) |
| `status.cruiseControlRetryState` | The oldest Cruise Control operation that has failed and is retrying or paused, with its retry count and last error |
| `status.retainedData` | The brokers and disks that were not deleted, each with a reason. An entry without `mountPath` means the whole broker. |

To show them, run:

```bash
kubectl get kafkacluster kafka -n kafka -o json \
  | jq '.status | {state, degraded, cruiseControlRetryState, retainedData}'
```

These fields need the `KafkaCluster` CRD of the same release as the operator, and Helm does not upgrade CRDs. With an older CRD, the fields are dropped. The state still works, except that kept data alone does not show as degraded. See [Upgrade the operator]({{< relref "/docs/upgrade-kafka-operator.md" >}}).

In the `ClusterDegraded` state, [alert actions]({{< relref "/docs/autoscale.md" >}}) still add and resize volumes and add brokers, but remove no broker.

### When a broker pod is ready {#readiness}

A broker pod is ready when its Kafka port accepts connections. A pod with the KRaft controller role is ready when it has joined the controller quorum. Kafka opens the broker port only after its log recovery, so a broker whose recovery takes more than five minutes shows as down until it is done. Only pods with the controller role also have a liveness check, so a long recovery does not restart a broker.

The Services of the brokers also publish brokers that are not ready. No other broker can answer for the partitions that a broker leads, so a failing readiness check must not cut off a broker that still works. You cannot turn this off: `spec.publishNotReadyAddresses` is deprecated and ignored. Remove it from your manifests.

### Events {#events}

The operator records a `Warning` event on the `KafkaCluster` for problems that need a person:

| Reason | Meaning |
| --- | --- |
| `DataRetained` | A broker or disk was not deleted because it could not be proven empty. See `status.retainedData`. |
| `CruiseControlOperationFailing` | A `CruiseControlOperation` is paused or keeps failing. See `status.cruiseControlRetryState`. |
| `NodeAccessForbidden` | The operator is not allowed to read `Nodes`. See [rack awareness]({{< relref "/docs/rackawareness/index.md#enable-rack-awareness" >}}). |
| `EmptyBrokerList` | `spec.brokers` is empty, so the operator changes nothing. See [Empty broker list](#empty-broker-list). |
| `BrokerShutdownWaitExpired` | A broker pod did not exit in time while the cluster was being deleted. See [Order of the shutdown](#shutdown-order). |
| `JVMOptionIgnored` | The JVM options contain another DNS cache time, which the operator replaces. See [Address cache of the brokers](#dns-cache). |

```bash
kubectl get events -n kafka --field-selector involvedObject.kind=KafkaCluster,type=Warning
```

## Rolling upgrades {#rolling-upgrades}

When a change needs a restart of the brokers, for example a new image or a new read-only setting, the operator restarts the pods in groups, and by default one at a time. The active controller comes last, so that another one takes over only once:

- In ZooKeeper mode, the active controller restarts after all other brokers.
- In KRaft mode, the active controller restarts after the other controllers. Separate controllers restart before the brokers.

The state is `ClusterRollingUpgrading` until the last pod is ready. If that pod counts as down, or a partition has no leader while the pod restarts, the state is `ClusterDegraded` until this is over. When the last pod is ready and the cluster is healthy, the operator sets `status.rollingUpgradeStatus.lastSuccess` to the current time.

### Address cache of the brokers {#dns-cache}

A pod gets a new IP address when it restarts. Brokers and controllers cache the address of another pod for 5 seconds, so that they find it again quickly. A longer time can stop writes during a rolling upgrade.

The operator sets this time with the JVM option `-Dsun.net.inetaddr.ttl=5`. It replaces another value in `kafkaJvmPerfOpts` or `KAFKA_JVM_PERFORMANCE_OPTS`, and records the event `JVMOptionIgnored`. If `KAFKA_JVM_PERFORMANCE_OPTS` comes from a `Secret` or `ConfigMap` with `valueFrom`, the operator cannot change it, so add the option there yourself.

To use another time, set the option in `KAFKA_OPTS` in the broker configuration:

```yaml
envs:
  - name: KAFKA_OPTS
    value: "-Dsun.net.inetaddr.ttl=10"
```

### Failed broker pods {#failed-pods}

The operator replaces a failed broker pod without waiting for `rollingUpgradeConfig.concurrentBrokerRestartCountPerRack`. It does the same for a `Pending` pod that never started, if its configuration is outdated or it matches `taintedBrokersSelector`. If a replacement fails again, the operator waits longer before the next one, up to 5 minutes.

## Remove brokers and disks {#remove-brokers-and-disks}

The operator deletes the data of a removed broker or disk only after Kafka confirms that it holds no replicas. If Kafka cannot be asked, or does not give a complete answer, the operator keeps the data and checks again later. The operator needs the `Describe` permission on all Kafka topics to see their replicas.

If replicas are left on a removed disk, the operator starts another removal after 30 seconds. It waits twice as long each time, up to 5 minutes. In KRaft mode, the operator also unregisters a removed broker from Kafka once its pod is gone.

- **Give up data:** If a broker or disk cannot come back, delete its `PersistentVolumeClaim`. The operator then finishes the removal.

    {{< warning >}}**Hazard of data loss** If the volume holds the only replica of a partition, deleting its `PersistentVolumeClaim` deletes that data.{{< /warning >}}

- **Stop a removal for a while:** [Pause the operation]({{< relref "/docs/cruisecontroloperation.md#pause-a-task" >}}). Do not delete it: a removal whose `CruiseControlOperation` was deleted does not count as done, and the operator creates a new one.
- **Cancel a removal:** Add the broker or disk back to the `spec`. The operator cancels the `CruiseControlOperation` and makes Cruise Control forget that it removed the broker. The broker can hold fewer replicas than before, so run a rebalance. The operator does the same after you drain a broker that stays in the `spec` with your own `remove_broker` operation.
- **Remove a broker while it is being added:** The operator cancels the add and drains the broker. Other brokers that the same operation was adding get a new one.
- **Remove a broker that is down:** The operator drains it, with or without a pod. If the broker cannot be drained and may still hold data, it is listed in `status.retainedData`.

`errorPolicy: ignore` on a `CruiseControlOperation` stops the retries, but does not lead to the deletion of data that Kafka still needs. When the finished operation is removed after its time to live, the operator starts a new drain.

## Empty broker list {#empty-broker-list}

`spec.brokers` must contain at least one broker. The CRD and the validating webhook reject an empty list. An older CRD accepts it: the operator then records an `EmptyBrokerList` event and changes nothing. Add the brokers back, or delete the `KafkaCluster` to remove the cluster.

## Delete a cluster {#delete-a-cluster}

When you delete a `KafkaCluster`, the operator also deletes its `KafkaTopic` and `KafkaUser` resources in the namespaces that it watches. Both the `kafkaCluster` label and `spec.clusterRef` must name the cluster. What happens in Kafka depends on the mode:

| Mode | Topics in Kafka | ACLs in Kafka |
| --- | --- | --- |
| KRaft-only: `kRaft: true` without `zkAddresses` | Not deleted | Not deleted |
| ZooKeeper, and every cluster with a non-empty `zkAddresses` | A managed topic is deleted if its `KafkaTopic` has the finalizer of the operator | Not deleted |

Remove `zkAddresses` once a migration to KRaft is finished. Do not change `kRaft` or `zkAddresses` while the cluster is being deleted: the remaining topics then follow the new setting, and can be deleted or kept against your intention.

### Order of the shutdown {#shutdown-order}

In a KRaft-only cluster with separate broker and controller pods, the operator shuts down the broker pods first. The controllers, their services, and their credentials stay until the brokers have exited, so that the brokers do not lose the quorum before they stop.

This needs the default background deletion. Foreground, orphan, and namespace deletion give no such order, and neither do pods with both roles.

- The operator deletes the brokers once no `KafkaTopic` of the cluster is left. Users and certificates follow after the brokers.
- If a broker has not exited 30 seconds after its deletion deadline, the operator records a `BrokerShutdownWaitExpired` event and goes on without it. It does not force the deletion of the pod. Check the pod, which the operator log names, and its node.
- A broker pod that disappears from the Kubernetes API also ends the wait. It is then not known whether Kafka stopped normally.
- If Kubernetes rejects the deletion of a broker pod, for example because of an admission policy, the operator logs the error and tries again. The cluster stays in deletion until the cause is fixed or no controller-only pod is left.

### Orphan deletion {#orphan-deletion}

With orphan deletion (`kubectl delete --cascade=orphan`) of a KRaft-only cluster, the pods keep running, and the topics and ACLs stay in Kafka. The operator still deletes the `KafkaTopic` and `KafkaUser` resources. It also deletes the generated certificates and secrets (`sslSecrets.create: true`, and those of deleted `KafkaUser` resources), so a pod that must mount them again cannot start.

- A topic that is being created at that time can appear in Kafka after its `KafkaTopic` is gone.
- Deleting a running `CruiseControlOperation` during the deletion does not stop the replica moves in Cruise Control.

### What can be left over {#left-over}

After the deletion, check for these resources:

- A `KafkaTopic` that got its label after the last check. Make sure that its `spec.clusterRef` names the deleted cluster, and delete it before you create a cluster with the same name and namespace. Otherwise the new cluster takes it over, and deleting it later deletes the topic there.
- A topic in Kafka, if its `KafkaTopic` is deleted while the operator does not watch the namespace of the cluster. The operator cannot reach the cluster then, so it only removes its finalizer.
- A `KafkaTopic` in a namespace that the operator no longer watches. If it still has the finalizer of the operator, its deletion hangs until the namespace is watched again or you remove the finalizer.
- A generated `Certificate` or `Secret`, or a `KafkaUser` without the label, if the cleanup was interrupted or TLS was still being set up when the deletion started.
- With `sslSecrets.create: false` and cert-manager, the copy of your CA secret: `<cluster-name>-ca-certificate` in the namespace of the `certManager.namespace` chart value, by default `cert-manager`.
- With cert-manager and no `sslSecrets.issuerRef`, the `ClusterIssuer` `<namespace>-<cluster-name>-issuer`. With `sslSecrets.create: true`, also the `ClusterIssuer` `<cluster-name>-self-signer`. Keep this one if a cluster with the same name exists in another namespace, because both use it.

## Topics of Cruise Control {#cruise-control-topics}

Cruise Control keeps its metrics in three Kafka topics. The [example clusters]({{< relref "/docs/configurations/examples/_index.md" >}}) use two replicas and `min.insync.replicas=1`, so that Cruise Control can write while a broker restarts. If another broker fails at that moment, some metrics can be lost. Cruise Control collects them again, and your data is not affected.

For more reliability in production, use three replicas and `min.insync.replicas=2`:

| Topic | Replicas | `min.insync.replicas` |
| --- | --- | --- |
| `__CruiseControlMetrics` | `cruise.control.metrics.topic.replication.factor` in `readOnlyConfig` | `cruise.control.metrics.topic.min.insync.replicas` in `readOnlyConfig` |
| `__KafkaCruiseControlPartitionMetricSamples`, `__KafkaCruiseControlModelTrainingSamples` | `sample.store.topic.replication.factor` in `cruiseControlConfig.config` | `sample.store.topic.min.insync.replicas` in `cruiseControlConfig.config` |

Do not use two replicas with `min.insync.replicas=2`, also not through the default of the brokers. Kafka then refuses the metrics while a broker restarts.

An existing topic keeps its number of replicas, but it gets a new `min.insync.replicas`: `__CruiseControlMetrics` when a broker starts, and the two other topics when Cruise Control starts. So give a topic a third replica before you set the value to 2, for example with `kafka-reassign-partitions.sh`.

The settings of `__CruiseControlMetrics` apply only with `cruise.control.metrics.topic.auto.create=true` in `readOnlyConfig`, as in the example clusters. Without it, the operator creates this topic from `cruiseControlConfig.topicConfig`, by default with 12 partitions and three replicas. To change its `min.insync.replicas` in that case, run this command in a broker pod:

```bash
env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-configs.sh --bootstrap-server <address> \
  --alter --topic __CruiseControlMetrics --add-config min.insync.replicas=2
```
