# Operating a Kafka cluster

## Cluster health

`status.state: ClusterRunning` means healthy. A `KafkaCluster` is `ClusterDegraded` when:

- a partition has no leader, or Kafka cannot be reached,
- a broker is down,
- a Cruise Control operation has failed and is retrying or paused, or
- data was kept because it could not be proven unused.

`status.degraded`, `status.cruiseControlRetryState` and `status.retainedData` say which. Under-replicated partitions
alone do not count. A new broker pod has five minutes to become ready before it counts as down. A rolling upgrade stays
`ClusterRollingUpgrading` until its last pod is ready. If that pod counts as down, or a partition has no leader while it
restarts, the state is `ClusterDegraded` until this is over.

A broker pod is ready when its Kafka port accepts connections, and a pod with the KRaft controller role when it has
joined the quorum. Kafka opens the port after its log recovery, so a broker whose recovery takes more than five minutes
shows as down until it is done. Only pods with the controller role have a liveness check, so it is not restarted. The
Services of the brokers also publish brokers that are not ready, so a failing check never cuts off one that still works.

An operation with `errorPolicy: ignore` does not count once it has failed. That ends when its time to live deletes it
and the task is created again.

In `ClusterDegraded`, alert actions still add and resize volumes and add brokers, but remove no broker.

The operator records a `Warning` event on the `KafkaCluster` when data is kept, an operation is paused or keeps failing,
access to `Nodes` is forbidden, `spec.brokers` is empty, a broker does not exit while the cluster is being deleted, or
a DNS cache time in the JVM options is ignored.

Helm does not upgrade CRDs. Without the new `KafkaCluster` CRD, the fields that say why are dropped. The state still
works, except for kept data: `retainedData` is dropped, so kept data alone does not show as degraded.

## Rack awareness

With `rackAwareness` set, the operator keeps the rack of each broker in
`status.brokersState[].rackAwarenessState`. It does not change your `spec`. `broker.rack` lines that an earlier release
wrote into the `spec` keep working.

- The rack of a broker is the `broker.rack` of its own `readOnlyConfig`, else the recorded one, else the cluster-wide
  `readOnlyConfig`.
- The first recorded rack is kept, also when the broker moves to a node in another zone.
- A broker without a known rack, because its node has none of the `rackAwareness.labels`, starts with an empty one. It
  restarts once when the labels appear.

## Removing brokers and disks

The operator deletes the data of a removed broker or disk only after Kafka confirms that it holds no replicas. If Kafka
cannot be asked, or does not give a complete answer, the data is kept and checked again. The operator needs `Describe`
permission on all topics to see them.

If replicas are left on a removed disk, the operator starts another removal after 30 seconds. It waits twice as long each
time, up to 5 minutes. `status.retainedData` says why the disk is kept.

- To give up the data of a broker or disk that cannot come back, delete its `PersistentVolumeClaim`. The operator then
  finishes the removal.
- A removal whose `CruiseControlOperation` was deleted does not count as done: the operator creates a new one. To stop a
  removal for a while, pause the operation.
- Adding a broker or disk back while it is being removed cancels the removal and its `CruiseControlOperation`. It can
  hold fewer replicas than before, so run a rebalance. The operator also makes Cruise Control forget that it removed
  the broker, so that it can move replicas to it again.
- The operator does the same after you drain a broker that stays in the `spec` with your own `remove_broker`
  `CruiseControlOperation`.
- Removing a broker while it is being added cancels the add and drains the broker. Brokers that are added by the same
  operation get a new one.
- `errorPolicy: ignore` on a `CruiseControlOperation` stops the retries, but does not lead to the deletion of data that
  Kafka still needs. This ends when the finished operation is removed after its time to live: the operator then starts a
  new drain.

## Empty broker list

`spec.brokers` must contain at least one broker. An older CRD accepts an empty list: the operator then records an
`EmptyBrokerList` event and changes nothing. Add the brokers back, or delete the `KafkaCluster` to remove it.

## Deleting a cluster

The operator deletes the `KafkaTopic` and `KafkaUser` objects of the cluster in the namespaces that it watches. Both the
`kafkaCluster` label and `spec.clusterRef` must name the cluster. What happens in Kafka depends on the mode:

- KRaft-only, which is `kRaft: true` without `zkAddresses`: topics and ACLs in Kafka are not deleted.
- ZooKeeper, which is also every cluster with a non-empty `zkAddresses`: a managed topic is deleted in Kafka if its
  `KafkaTopic` has the finalizer of the operator. ACLs are not touched.

Remove `zkAddresses` once a migration to KRaft is finished. Do not change `kRaft` or `zkAddresses` while the cluster is
being deleted: the remaining topics then follow the new setting, and can be deleted or kept against your intention.

### Order of the shutdown

In a KRaft-only cluster with broker-only and controller-only pods, the operator shuts down the broker-only pods first.
The controllers, their services and credentials stay until the brokers have exited. This needs the default background
deletion. Foreground, orphan and namespace deletion give no such order, and neither do pods with both roles.

- The brokers are deleted once no `KafkaTopic` of the cluster is left. Users and certificates follow after the brokers.
- If a broker has not exited 30 seconds after its deletion deadline, the operator records a
  `BrokerShutdownWaitExpired` event and goes on without it. It does not force the deletion of the pod. Check the pod,
  which the operator log names, and its node.
- A broker pod that disappears from the Kubernetes API also ends the wait. It is then not known whether Kafka stopped
  normally.
- If Kubernetes rejects the deletion of a broker pod, for example because of an admission policy, the operator logs the
  error and tries again. The cluster stays in deletion until the cause is fixed or no controller-only pod is left.

### Orphan deletion

With orphan deletion of a KRaft-only cluster, the pods keep running and the topics and ACLs stay in Kafka. The
`KafkaTopic` and `KafkaUser` objects are still deleted, and so are the generated certificates and secrets
(`sslSecrets.create: true`, and those of deleted `KafkaUser` objects): a pod that must mount them again cannot start.

- A topic that is being created at that time can appear in Kafka after its `KafkaTopic` is gone.
- Deleting a running `CruiseControlOperation` during the deletion does not stop the replica moves in Cruise Control.

### What can be left over

- A `KafkaTopic` that got its label after the last check. Make sure that its `spec.clusterRef` names the deleted
  cluster, and delete it in its own namespace before you create a cluster with the same name and namespace. Otherwise
  the new cluster takes it over, and deleting it later deletes the topic there.
- A topic in Kafka, if its `KafkaTopic` is deleted while the operator does not watch the namespace of the cluster, for
  example because it lost access to it. The operator cannot reach the cluster then, so it only removes its finalizer.
- A `KafkaTopic` in a namespace that the operator no longer watches. If it still has the finalizer of the operator,
  deleting it hangs until the namespace is watched again or you remove the finalizer.
- A generated `Certificate` or `Secret`, or a `KafkaUser` without the label, if the cleanup was interrupted or TLS was
  still being set up when the deletion started.
- With `sslSecrets.create: false` and cert-manager, the copy of your CA secret: `<cluster-name>-ca-certificate` in the
  namespace of `--cert-manager-namespace`, by default `cert-manager`.
- With cert-manager and no `sslSecrets.issuerRef`, the `ClusterIssuer` `<namespace>-<cluster-name>-issuer`. With
  `sslSecrets.create: true`, also the `ClusterIssuer` `<cluster-name>-self-signer`: keep it if a cluster with the same
  name exists in another namespace, because both use it.

## Topics of Cruise Control

Cruise Control keeps its metrics in three Kafka topics. The example clusters use two copies and
`min.insync.replicas=1`, so that Cruise Control can write while a broker restarts. If another broker fails at that
moment, some metrics can be lost. Cruise Control collects them again, and your data is not affected.

For more reliability in production, use three copies and `min.insync.replicas=2`:

| Topic | Copies | `min.insync.replicas` |
|---|---|---|
| `__CruiseControlMetrics` | `cruise.control.metrics.topic.replication.factor` in `readOnlyConfig` | `cruise.control.metrics.topic.min.insync.replicas` in `readOnlyConfig` |
| `__KafkaCruiseControlPartitionMetricSamples`, `__KafkaCruiseControlModelTrainingSamples` | `sample.store.topic.replication.factor` in `cruiseControlConfig.config` | The value of the brokers. Cruise Control has no setting for it |

Do not use two copies with `min.insync.replicas=2`. Kafka then refuses the metrics while a broker restarts, and Cruise
Control logs an error for each one. This also happens if you set `min.insync.replicas=2` for all brokers and keep two
copies.

The settings only apply when a topic is created. To change `min.insync.replicas` of an existing topic, run this in a
broker pod:

```bash
env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-configs.sh --bootstrap-server <address> \
  --alter --topic <topic> --add-config min.insync.replicas=1
```
