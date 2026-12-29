---
title: Configure rack awareness
shorttitle: Rack awareness
weight: 750
---

Kafka automatically replicates partitions across brokers, so if a broker fails, the data is safely preserved on another. Kafka's rack awareness feature spreads replicas of the same partition across different **failure groups** (racks or availability zones). This extends the guarantees Kafka provides for broker-failure to cover rack and availability zone (AZ) failures, limiting the risk of data loss should all the brokers in the same rack or AZ fail at once.

> Note: All brokers deployed by Koperator must belong to the same Kubernetes cluster.

Since rack awareness is so vitally important, especially in multi-region and hybrid-cloud environments, the [Koperator](https://github.com/adobe/koperator) provides an automated solution for it, and allows fine-grained broker rack configuration based on pod affinities and anti-affinities.

When [well-known Kubernetes labels](https://kubernetes.io/docs/reference/kubernetes-api/labels-annotations-taints/) are available (for example, AZ, node labels, and so on), the Koperator attempts to improve broker resilience by default.

![Rack Awareness](kafkarack.png)

When the `broker.rack` configuration option is enabled on the Kafka brokers, Kafka spreads replicas of a partition over different racks. This prevents the loss of data even when an entire rack goes offline at once. According to the official Kafka documentation, "it uses an algorithm which ensures that the number of leaders per broker will be constant, regardless of how brokers are distributed across racks. This ensures balanced throughput.”

> Note: The `broker.rack` configuration is a read-only config, changing it requires a broker restart.

## Enable rack awareness

The operator reads the labels of the nodes that run the brokers. By default, the Helm chart does not give it permission to read `Nodes`. Install or upgrade the chart with `--set rbac.nodeAccess.enabled=true`, which needs a cluster admin. Without it, the operator logs an error that it needs the `get` permission on `nodes`. It also records a `NodeAccessForbidden` event on the `KafkaCluster`, and tries again every 30 seconds, so the cluster recovers without an operator restart after you grant the permission.

Enabling rack awareness on a production cluster in a cloud environment is essential, since regions, nodes, and network partitions may vary.

To configure rack awareness, add the following to the **spec** section of your `KafkaCluster` resource.

```yaml
  rackAwareness:
    labels:
      - "topology.kubernetes.io/region"
      - "topology.kubernetes.io/zone"
  oneBrokerPerNode: false
```

- If `oneBrokerPerNode` is set to `true`, each broker starts on a new node (that is, literally, one broker per node). If there are not enough nodes for each broker, the broker pod remains in `pending` state.
- If `oneBrokerPerNode` is set to `false`, the operator tries to schedule the brokers to unique nodes, but if the number of nodes is less than the number of brokers, brokers are scheduled to nodes on which a broker is already running.

Most cloud provider-managed Kubernetes clusters have `well-known` labels. One well-known label is [topology.kubernetes.io/zone](https://kubernetes.io/docs/reference/labels-annotations-taints/#topologykubernetesiozone). Kubernetes adds this label to the nodes of the cluster and populates the label with zone information from the cloud provider. If your nodes do not have it, for example in an on-premises cluster, add it to them yourself.

You can also use your own node labels: write their names into `rackAwareness.labels`.

> Note: Do not use the old `failure-domain.beta.kubernetes.io/region` and `failure-domain.beta.kubernetes.io/zone` labels. Current nodes do not have them, so the rack of the brokers stays empty.

To let Cruise Control keep the replicas spread over the racks, include `com.linkedin.kafka.cruisecontrol.analyzer.goals.RackAwareDistributionGoal` in the goals of `cruiseControlConfig.config`. If you add it to a running cluster, replicas move between zones. If you set `self.healing.goals`, add the goal there too, or Cruise Control does not start.

Note that depending on your use case, you might need additional configuration on your Kafka brokers and clients. For example, to use follower-fetching, you must also set `replica.selector.class=org.apache.kafka.common.replica.RackAwareReplicaSelector` in the `readOnlyConfig` of your `KafkaCluster`, and set the `client.rack` option of your client to the rack of the brokers in the same zone. The rack contains the values of all labels in `rackAwareness.labels`, for example `eu-west-1,eu-west-1a`.

## Under the hood

As mentioned earlier, `broker.rack` is a read-only broker config, so is set whenever the broker starts or restarts. The [Koperator](https://github.com/adobe/koperator) holds all its configs within a ConfigMap in each broker.
Getting label values from nodes and using them to generate a ConfigMap is relatively easy, but to determine where the exact broker/pod is scheduled, the operator has to wait until the pod is *actually* scheduled to a node. Luckily, Kubernetes schedules pods even when a given ConfigMap is unavailable. However, the corresponding pod will remain in a pending state as long as the ConfigMap is not available to mount. The operator makes use of this pending state to gather all the necessary node labels and initialize a ConfigMap with the fetched data. The operator records the result in the `status.brokersState[].rackAwarenessState` field of the KafkaCluster.

![Rack Awareness](kafkarack.gif)

This status field holds the rack, for example `broker.rack=eu-west-1,eu-west-1a`. The operator does not change your `spec`. Koperator 0.34.0 and older also wrote `broker.rack` into `spec.brokers[].readOnlyConfig`, and these lines keep working.

- The rack of a broker is the `broker.rack` of its own `readOnlyConfig`, else the recorded one, else the one in the cluster-wide `readOnlyConfig`.
- The first recorded rack is kept, also when the broker moves to a node in another zone.
- A broker without a known rack, because its node has none of the `rackAwareness.labels`, starts with an empty one. It restarts once when the labels appear.

## When a broker fails

When a broker pod fails, the operator creates it again, and Kubernetes chooses the node. If the volume of the broker belongs to one zone, the pod can only start in that zone. If no node in this zone has room for it, the pod stays `Pending`.

The recorded rack does not change when a broker moves. If you move a broker to another zone, set `broker.rack` in the `readOnlyConfig` of this broker to its new rack.
