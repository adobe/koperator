---
title: KRaft Mode (ZooKeeper-free Kafka)
shorttitle: KRaft Mode
weight: 400
---

In KRaft (Kafka Raft) mode, Apache Kafka manages the metadata of the cluster itself and does not need Apache ZooKeeper. Kafka 4 supports only KRaft mode.

## Overview

KRaft mode offers several advantages over traditional ZooKeeper-based deployments:

- **Simplified Architecture**: No need to deploy and manage a separate ZooKeeper cluster
- **Better Scalability**: Improved metadata handling for large clusters
- **Faster Recovery**: Quicker cluster startup and recovery times
- **Reduced Operational Complexity**: Fewer moving parts to monitor and maintain
- **Kafka 4**: Kafka 4 no longer supports ZooKeeper

## Kafka versions {#kafka-versions}

The KRaft samples use Kafka 4.2.2 with Java 25. The default image of Koperator is still Kafka 3.9.2, so set `clusterImage` to use Kafka 4:

```yaml
spec:
  clusterImage: "ghcr.io/adobe/koperator/kafka:2.13-4.2.2"
```

These things are different on Kafka 4:

- **Minimum in-sync replicas:** If eligible leader replicas (ELR) are on, Kafka sets a cluster-wide `min.insync.replicas` itself and refuses to remove it. If your `clusterWideConfig` does not contain `min.insync.replicas`, the operator keeps the value that Kafka set. To use another value, add it to `clusterWideConfig`.
- **Authorizer:** ZooKeeper and KRaft use different authorizer classes. See [Using Kafka ACLs with SSL]({{< relref "/docs/ssl.md#using-kafka-acls-with-ssl" >}}).

### Upgrade from Kafka 3.9 to 4.x {#upgrade-to-kafka-4}

These steps are for a cluster that already runs in KRaft mode. Use Koperator 0.35.0 or later. With an older version, the cluster can stay in `ClusterReconciling` after the last step.

1. Set `clusterImage` to the Kafka 4 image. If a broker or broker group sets its own `image`, change it too. The operator [restarts all pods]({{< relref "/docs/operations.md#rolling-upgrades" >}}). Wait until all of them run the new image and the cluster is `ClusterRunning`.

1. If you set `min.insync.replicas` in the `config` or `readOnlyConfig` of single brokers or broker groups, move it to `clusterWideConfig`, and wait until the cluster is `ClusterRunning` again.

    {{< warning >}}**Hazard of data loss** After the last step, Kafka ignores a `min.insync.replicas` that is set only on brokers, and the value can drop to 1. A write with `acks=all` then no longer needs a second replica.{{< /warning >}}

1. Open a shell in a broker pod and print the feature levels of the new release, here 4.2:

    ```bash
    env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-features.sh --bootstrap-server localhost:29092 \
      version-mapping --release-version 4.2
    ```

    Replace 29092 with the port of your internal listener. If that listener uses TLS or SASL, add `--command-config <client properties file>` before `version-mapping`, and before `upgrade` in the next step.

1. Raise all levels from that list, except `kraft.version`. The operator does not do this step, and Kafka cannot go back to 3.9 after it. For 4.2, run:

    ```bash
    env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-features.sh --bootstrap-server localhost:29092 upgrade \
      --feature metadata.version=29 --feature transaction.version=2 --feature group.version=1 \
      --feature eligible.leader.replicas.version=1 --feature share.version=1 --feature streams.version=1
    ```

Do not use `upgrade --release-version`, which the Kafka documentation shows, because it also raises `kraft.version`:

- **Static controller quorum (default):** Leave `kraft.version` at 0, as in a new cluster on Kafka 4.2. At version 1, a controller that loses its disk no longer rejoins by itself, and Kafka cannot lower the version again.
- **[Dynamic controller quorum](#dynamic-controller-quorum):** `kraft.version` is already 1 and stays there. The commands are the same.

The last step turns on ELR. If `clusterWideConfig` has no `min.insync.replicas`, Kafka now uses the value of the controllers for the whole cluster, by default 1.

## KRaft Architecture in Koperator

In KRaft mode, Koperator deploys Kafka brokers with different process roles:

- **Controller nodes**: Handle cluster metadata and leader election
- **Broker nodes**: Handle client requests and data storage
- **Combined nodes**: Can act as both controller and broker (not recommended for production)

## Basic KRaft Configuration

To enable KRaft mode in your KafkaCluster custom resource, set the `kRaft` field to `true`:

```yaml
apiVersion: kafka.banzaicloud.io/v1beta1
kind: KafkaCluster
metadata:
  name: kafka-kraft
spec:
  kRaft: true
  # ... other configuration
```

KRaft deployments use a static controller quorum unless you explicitly enable
the dynamic quorum setting described below.

## Process Roles Configuration

Configure different process roles for your brokers using the `processRoles` field:

### Controller-only nodes

```yaml
brokers:
  - id: 3
    brokerConfig:
      processRoles:
        - controller
```

### Broker-only nodes

```yaml
brokers:
  - id: 0
    brokerConfig:
      processRoles:
        - broker
```

### Combined nodes (not recommended for production)

```yaml
brokers:
  - id: 0
    brokerConfig:
      processRoles:
        - controller
        - broker
```

## Listener Configuration for KRaft

KRaft mode requires specific listener configuration for controller communication:

```yaml
listenersConfig:
  internalListeners:
    - type: "plaintext"
      name: "internal"
      containerPort: 29092
      usedForInnerBrokerCommunication: true
    - type: "plaintext"
      name: "controller"
      containerPort: 29093
      usedForInnerBrokerCommunication: false
      usedForControllerCommunication: true
```

## Quick Start with KRaft

To quickly deploy a KRaft-enabled Kafka cluster, you can use this sample configuration:

{{< include-code "create-kraft-cluster.sample" "bash" >}}

This example does not configure Cruise Control in detail. For a complete example, see the [KRaft sample](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kraft/simplekafkacluster_kraft.yaml).

## Changes of the advertised address {#advertised-address}

The operator applies the settings in the `config` of a broker without a restart. A changed advertised address is the exception: a KRaft broker uses it only after its next restart, and the operator does not start this restart.

## Dynamic controller quorum

Koperator can also set up a dynamic KRaft controller quorum.
For a new cluster, add this property to the existing `spec.readOnlyConfig`
string:

```yaml
spec:
  readOnlyConfig: |
    kraft.dynamicControllerQuorum.enabled=true
```

This selects `controller.quorum.bootstrap.servers` instead of the static
`controller.quorum.voters` configuration. Keep your other read-only properties
when adding this setting. Do not toggle an initialized static quorum to dynamic
mode without a separate migration plan.

Use the
[dynamic quorum sample](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kraft/simplekafkacluster_kraft_dynamic.yaml)
for the complete cluster configuration. In that sample, controller 0 has the
lowest controller ID and bootstraps the initial single-voter quorum. Controllers
1 and 2 join as non-voting observers. Koperator does not promote them
automatically. Their readiness checks fail until you add them to the voting
quorum.

For each observer, run `add-controller` from its own pod with its own broker
configuration. For controller 1 in the upstream sample:

```bash
CONTROLLER_POD=$(kubectl get pods -n kafka \
  -l kafka_cr=kafka,brokerId=1 -o jsonpath='{.items[0].metadata.name}')
kubectl exec -n kafka "$CONTROLLER_POD" -c kafka -- \
  env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-metadata-quorum.sh \
  --command-config /config/broker-config \
  --bootstrap-controller kafka-0.kafka-controller-headless.kafka.svc.cluster.local:29093 \
  add-controller
```

Repeat the command for controller 2, with `brokerId=2`. Adapt the namespace,
cluster name, controller listener, and authentication to your deployment.
Make sure that all intended voters appear in the quorum before treating the
cluster as highly available.

The `status.kRaftDynamicQuorumBootstrapped` field records that the initial quorum
formed. Do not manually clear it during recovery of an active KRaft cluster.
Koperator resets it when KRaft mode is disabled or no controllers remain.
A replacement controller with an empty
disk must rejoin the existing quorum, not bootstrap an independent one. Back up
controller metadata and follow a tested recovery procedure before replacing
controller storage.

## Rolling upgrades and removed brokers {#rolling-upgrades}

During a rolling upgrade, separate controllers restart before the brokers, and the active controller restarts after the other controllers. See [Rolling upgrades]({{< relref "/docs/operations.md#rolling-upgrades" >}}).

When you remove a broker, the operator also unregisters it from Kafka once its pod is gone. Otherwise, the old registration can block a later upgrade of the Kafka feature versions. For brokers that you removed with Koperator 0.34.0 or older, see [Upgrade the operator]({{< relref "/docs/upgrade-kafka-operator.md#operator-behavior" >}}).

## Best Practices

### Controller Node Configuration

- **Use odd numbers**: Deploy an odd number of controller nodes (3, 5, or 7) for proper quorum
- **Minimum 3 controllers**: For production environments, use at least 3 controller nodes
- **Separate controllers**: Use dedicated controller-only nodes for production workloads
- **Resource allocation**: Controllers need less CPU and memory than brokers but require fast storage

### Storage Considerations

- **Fast storage**: Use SSD storage for controller nodes to ensure fast metadata operations
- **Separate storage**: Consider using separate storage for controllers and brokers
- **Backup strategy**: Implement proper backup strategies for controller metadata

### Network Configuration

- **Controller listener**: Always configure a dedicated listener for controller communication
- **Security**: Apply the same security configurations (SSL, SASL) to controller listeners

## Migration from ZooKeeper

{{< warning >}}
Migration from ZooKeeper-based clusters to KRaft mode is a complex process that requires careful planning. Always test the migration process in a non-production environment first.
{{< /warning >}}

Currently, Koperator does not support automatic migration from ZooKeeper to KRaft mode. For migration scenarios:

1. **New deployments**: Use KRaft mode for all new Kafka clusters
2. **Existing clusters**: Plan for a blue-green deployment strategy
3. **Data migration**: Use tools like MirrorMaker 2.0 for data migration between clusters

## Delete a KRaft cluster

Deleting a KRaft cluster without `zkAddresses` works as follows:

- The topics and ACLs in Kafka are not deleted. The `KafkaTopic` and `KafkaUser` resources are.
- If the cluster has separate broker and controller pods, the operator shuts down the brokers before the controllers.

A cluster with a non-empty `zkAddresses` follows the ZooKeeper rules for the whole deletion, also with `kRaft: true`. Remove `zkAddresses` once a migration is finished. For details, see [Delete a cluster]({{< relref "/docs/operations.md#delete-a-cluster" >}}).

## Monitoring KRaft Clusters

KRaft clusters have additional metrics:

- `kafka.server:type=raft-metrics`: The state of the controller quorum. The JMX exporter puts the state into the name, for example `kafka_server_raft_metrics_current_state_leader`, and exports it only on pods with the controller role.
- `kafka.server:type=broker-metadata-metrics`: How the brokers handle the metadata

## Troubleshooting

### Common Issues

1. **Controller quorum loss**: Ensure at least (n/2 + 1) controllers are healthy
2. **Metadata inconsistency**: Check controller logs for Raft consensus issues
3. **Slow startup**: Controllers may take longer to start during initial cluster formation

### Useful Commands

For the `kafka-kraft` example above, select a controller pod and inspect the
quorum:
```bash
CONTROLLER_POD=$(kubectl get pods -n kafka \
  -l kafka_cr=kafka-kraft,brokerId=3 -o jsonpath='{.items[0].metadata.name}')
kubectl exec -n kafka "$CONTROLLER_POD" -c kafka -- \
  env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-metadata-quorum.sh \
  --bootstrap-controller kafka-kraft-3.kafka-kraft-controller-headless.kafka.svc.cluster.local:29093 \
  describe --status
```

View controller logs:
```bash
kubectl logs -n kafka "$CONTROLLER_POD" -f
```

## Limitations

- **No ZooKeeper migration**: Automatic migration from ZooKeeper is not supported
- **Controller storage**: Cruise Control cannot perform disk rebalancing for controller-only nodes

## Resources

- [Apache Kafka KRaft Documentation](https://kafka.apache.org/documentation/#kraft)
- [KIP-500: Replace ZooKeeper with a Self-Managed Metadata Quorum](https://cwiki.apache.org/confluence/display/KAFKA/KIP-500%3A+Replace+ZooKeeper+with+a+Self-Managed+Metadata+Quorum)
- [Koperator KRaft Sample Configuration](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kraft/simplekafkacluster_kraft.yaml)
