---
title: Operate a Kafka cluster
shorttitle: Operations
weight: 260
---

This page describes how Koperator reports the health of a cluster, and what it does when you remove brokers, disks, or a whole cluster.

> Note: This page describes Koperator releases after 0.34.0. Koperator 0.34.0 and older do not have the `ClusterDegraded` state, and do not ask Kafka before they delete the data of a removed broker or disk. For all changes, see the [changelog](https://github.com/adobe/koperator/blob/main/CHANGELOG.md).

## Cluster health {#cluster-health}

`status.state: ClusterRunning` means that the cluster is healthy. A `KafkaCluster` is `ClusterDegraded` when:

- a partition has no leader, or Kafka cannot be reached,
- a broker is down,
- a Cruise Control operation has failed and is retrying or paused, or
- data was kept because it could not be proven unused.

Under-replicated partitions alone do not make a cluster degraded. A new broker pod has five minutes to become ready before it counts as down. A failed operation with `errorPolicy: ignore` does not count.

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

In `ClusterDegraded`, [alert actions]({{< relref "/docs/autoscale.md" >}}) still add and resize volumes and add brokers, but remove no broker.

### Events {#events}

The operator records a `Warning` event on the `KafkaCluster` for problems that need a person:

| Reason | Meaning |
| --- | --- |
| `DataRetained` | A broker or disk was not deleted because it could not be proven empty. See `status.retainedData`. |
| `CruiseControlOperationFailing` | A `CruiseControlOperation` is paused or keeps failing. See `status.cruiseControlRetryState`. |
| `NodeAccessForbidden` | The operator is not allowed to read `Nodes`. See [rack awareness]({{< relref "/docs/rackawareness/index.md#enable-rack-awareness" >}}). |
| `EmptyBrokerList` | `spec.brokers` is empty, so the operator changes nothing. See [Empty broker list](#empty-broker-list). |
| `BrokerShutdownWaitExpired` | A broker pod did not exit in time while the cluster was being deleted. See [Order of the shutdown](#shutdown-order). |

```bash
kubectl get events -n kafka --field-selector involvedObject.kind=KafkaCluster,type=Warning
```

## Remove brokers and disks {#remove-brokers-and-disks}

The operator deletes the data of a removed broker or disk only after Kafka confirms that it holds no replicas. If Kafka cannot be asked, or does not give a complete answer, the operator keeps the data and checks again later. The operator needs the `Describe` permission on all Kafka topics to see their replicas.

- **Give up data:** If a broker or disk cannot come back, delete its `PersistentVolumeClaim`. The operator then finishes the removal.

    {{< warning >}}**Hazard of data loss** If the volume holds the only copy of a partition, deleting its `PersistentVolumeClaim` deletes that data.{{< /warning >}}

- **Stop a removal for a while:** [Pause the operation]({{< relref "/docs/cruisecontroloperation.md#pause-a-task" >}}). Do not delete it: a removal whose `CruiseControlOperation` was deleted does not count as done, and the operator creates a new one.
- **Cancel a removal:** Add the broker or disk back to the `spec`. The operator cancels the `CruiseControlOperation` and makes Cruise Control forget that it removed the broker. The broker can hold fewer replicas than before, so run a rebalance.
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

{{< warning >}}Do not use orphan deletion for a KRaft-only cluster with Koperator 0.34.0 or older. These versions can delete the topics in Kafka.{{< /warning >}}

With orphan deletion (`kubectl delete --cascade=orphan`) of a KRaft-only cluster, the pods keep running, and the topics and ACLs stay in Kafka. The operator still deletes the `KafkaTopic` and `KafkaUser` resources. It also deletes the generated certificates and secrets (`sslSecrets.create: true`, and those of deleted `KafkaUser` resources), so a pod that must mount them again cannot start.

- A topic that is being created at that time can appear in Kafka after its `KafkaTopic` is gone.
- Deleting a running `CruiseControlOperation` during the deletion does not stop the replica moves in Cruise Control.

### What can be left over {#left-over}

After the deletion, check for these resources:

- A `KafkaTopic` that got its label after the last check. Make sure that its `spec.clusterRef` names the deleted cluster, and delete it before you create a cluster with the same name and namespace. Otherwise the new cluster takes it over, and deleting it later deletes the topic there.
- A topic in Kafka, if its `KafkaTopic` is deleted while the operator does not watch the namespace of the cluster. The operator cannot reach the cluster then, so it only removes its finalizer.
- A `KafkaTopic` in a namespace that the operator no longer watches. If it still has the finalizer of the operator, its deletion hangs until the namespace is watched again or you remove the finalizer.
- A generated `Certificate` or `Secret`, or a `KafkaUser` without the label, if the cleanup was interrupted or TLS was still being set up when the deletion started.
- With `sslSecrets.create: false` and cert-manager, the copy of your CA secret: `<cluster-name>-ca-certificate` in the cert-manager namespace.
- With cert-manager and no `sslSecrets.issuerRef`, the `ClusterIssuer` `<namespace>-<cluster-name>-issuer`. With `sslSecrets.create: true`, also the `ClusterIssuer` `<cluster-name>-self-signer`. Keep this one if a cluster with the same name exists in another namespace, because both use it.
