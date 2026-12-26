# Operating a Kafka cluster

## Cluster health

`status.state: ClusterRunning` means healthy. A `KafkaCluster` is `ClusterDegraded` when:

- a partition has no leader, or Kafka cannot be reached,
- a broker is down,
- a Cruise Control operation has failed and is retrying or paused, or
- data was kept because it could not be proven unused.

`status.degraded`, `status.cruiseControlRetryState` and `status.retainedData` say which. Under-replicated partitions
alone do not count. A new broker pod has five minutes to become ready before it counts as down.

An operation with `errorPolicy: ignore` does not count once it has failed. That ends when its time to live deletes it
and the task is created again.

In `ClusterDegraded`, alert actions still add and resize volumes and add brokers, but remove no broker.

The operator records a `Warning` event on the `KafkaCluster` when data is kept, an operation is paused or keeps failing,
access to `Nodes` is forbidden, or `spec.brokers` is empty.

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
