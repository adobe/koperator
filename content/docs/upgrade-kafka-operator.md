---
title: Upgrade the operator
shorttitle: Upgrade
weight: 15
---

When upgrading your Koperator deployment to a new version, complete the following steps.

{{< warning >}}Release 0.35.0 contains breaking changes. If you upgrade from 0.34.0 or older, read [Upgrade to 0.35.0](#changes-after-0340) first.{{< /warning >}}

1. Update the CRDs from the same release tag as the operator you will install. Do not use CRDs from the development branch with a released chart.

    {{< warning >}}**Hazard of data loss** Do not delete the old CRD from the cluster. Deleting the CRD removes your Kafka cluster.{{< /warning >}}

1. Replace the Koperator CRDs with the new ones on your cluster by running the following commands. Helm does not upgrade CRDs. The commands use server-side apply because the `KafkaCluster` CRD is too large for a plain `kubectl apply`, and `--force-conflicts` takes over the fields that an earlier install method set.

    ```bash
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_cruisecontroloperations.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkaclusters.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkatopics.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkausers.yaml
    ```

1. Update your Koperator deployment by running (OCI registries have no floating "latest" tag, so `--version` is required):

    ```bash
    helm upgrade kafka-operator \
    oci://ghcr.io/adobe/helm-charts/kafka-operator \
    --namespace=kafka \
    --version {{< param "latest_version" >}} \
    --skip-crds
    ```

## Upgrade to 0.35.0 {#changes-after-0340}

This section lists what to check before you upgrade from 0.34.0 or older. For the full list, see the [changelog](https://github.com/adobe/koperator/blob/main/CHANGELOG.md).

### Chart defaults {#chart-defaults}

The chart now installs with namespaced permissions by default. An upgrade with default values:

- removes the operator `ClusterRole`, so the operator can no longer read `Nodes` (rack awareness, `nodePortNodeAddressType`)
- watches only the release namespace. Set `operator.namespaces` to keep watching others. An empty value still means all namespaces.
- removes the validating webhook, so invalid `KafkaCluster` and `KafkaTopic` changes are not rejected. Also, a `KafkaTopic` whose `spec.name` already exists in Kafka takes over that topic and overwrites its config, and deleting the `KafkaTopic` deletes the topic and its data. Set `webhook.enabled=true` if people who create `KafkaTopic` resources must not be able to do this by mistake.
- stops `KafkaUser` with the `k8s-csr` backend, and TLS with cert-manager until you set `certManager.enabled=true`
- serves operator metrics over HTTP, without the auth proxy

To keep the previous behavior, set these values. Keep only the lines that you need:

```yaml
operator:
  namespaces: "kafka,cert-manager" # your previous list, or "" if it was empty
certManager:
  enabled: true                    # TLS with cert-manager
webhook:
  enabled: true
certSigning:
  enabled: true                    # KafkaUser with the k8s-csr backend
prometheusMetrics:
  authProxy:
    enabled: true
rbac:
  nodeAccess:
    enabled: true                  # rackAwareness or nodePortNodeAddressType
```

The `prometheusMetrics.authProxy.serviceAccount` values no longer exist. If you set them, delete them. The auth proxy uses the service account of the operator.

For details on each value, see [Install Koperator]({{< relref "/docs/install-kafka-operator.md#install-kafka-operator-with-helm" >}}).

The leader election `Lease` is now named `<fullname>-leader-election`, and no longer depends on the watched namespaces. To change its name safely, the chart stops the old operator pod before it starts the new one, so you do not need to scale it down first. An operator image from an earlier release does not know this option and does not start, so do not set `operator.image.tag` to an older version. The operator is not available for a short time during each upgrade. With `webhook.enabled=true`, changes to `KafkaCluster` and `KafkaTopic` resources can be rejected during that time.

### Permissions that you manage yourself {#self-managed-permissions}

- **Kafka:** The operator needs the `Describe` permission on all topics. Without it, the operator cannot see the replicas of those topics on a broker that is down, when it decides whether data can be deleted.
- **Kubernetes, `delete`:** The operator needs `delete` on `kafkatopics` and `kafkausers` in each watched namespace, and no longer uses `deletecollection`. Before you go back to an older version, let running cluster deletions finish and restore `deletecollection`.
- **Kubernetes, `list` and `watch`:** The operator skips a watched namespace when it cannot list and watch every resource type in its `Role`. This includes `httpproxies`, `certificates`, and `issuers`, also when those features are off.

### Operator behavior {#operator-behavior}

- `ClusterRunning` now means that the cluster is healthy. An unhealthy cluster is `ClusterDegraded`, so automation that waits for `ClusterRunning` now waits for health. See [Cluster health]({{< relref "/docs/operations.md#cluster-health" >}}).
- Deleting a KRaft cluster without `zkAddresses` no longer deletes its topics in Kafka. See [Delete a cluster]({{< relref "/docs/operations.md#delete-a-cluster" >}}).
- The data of a removed broker or disk is deleted only after Kafka confirms that it holds no replicas. Deleting the `CruiseControlOperation` of a removal, or setting `errorPolicy: ignore` on it, no longer leads to the deletion of that data. See [Remove brokers and disks]({{< relref "/docs/operations.md#remove-brokers-and-disks" >}}).
- In KRaft mode, the operator unregisters a removed broker from Kafka. Brokers that you removed before the upgrade stay registered, which can block a later upgrade of the Kafka feature versions. After the upgrade, run this command in a broker pod for each of them:

    ```bash
    env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-cluster.sh unregister --bootstrap-server <address> --id <broker ID>
    ```

- Deleting a `KafkaUser`, or an entry of its `topicGrants`, now deletes the ACLs in Kafka. ACLs that are left from before the upgrade stay, and give access. See [Delete a user or a grant]({{< relref "/docs/ssl.md#delete-user" >}}).
- `spec.publishNotReadyAddresses` is ignored. The Services of the brokers always publish brokers that are not ready. Remove the field from your manifests. See [When a broker pod is ready]({{< relref "/docs/operations.md#readiness" >}}).
- An empty `spec.brokers` is rejected. To remove a cluster, delete the `KafkaCluster`.
- The rack of a broker is kept in the status, and no longer written into `spec.brokers[].readOnlyConfig`. Check that the `rackAwareness.labels` names exist on your nodes: a broker whose rack was recorded as empty restarts once if they do. See [Rack awareness]({{< relref "/docs/rackawareness/index.md#under-the-hood" >}}).
- Failed broker pods are replaced without waiting for `rollingUpgradeConfig.concurrentBrokerRestartCountPerRack`.

### Broker and Envoy restarts {#restarts}

The upgrade restarts each broker and controller pod once, because the pods get a readiness check, a shorter DNS cache, and a new way to start the metrics exporter. Writes can still stop for up to a minute during this restart, but not in later rolling upgrades. If `KAFKA_JVM_PERFORMANCE_OPTS` comes from a `Secret` or `ConfigMap`, add `-Dsun.net.inetaddr.ttl=5` there before you upgrade. See [Address cache of the brokers]({{< relref "/docs/operations.md#dns-cache" >}}).

If you upgrade from a release older than 0.34.0, Envoy also restarts once, because its configuration changed in 0.34.0.

### New Cruise Control image {#cruise-control-image}

The default image is now `adobe/cruise-control:3.1.0-adbe-20261229`:

- Cruise Control finds a restarted broker after 5 seconds instead of 60.
- `cruise.control.metrics.topic.min.insync.replicas` now also changes an existing topic. Do not set it to 2 if the topic has only two replicas. See [Topics of Cruise Control]({{< relref "/docs/operations.md#cruise-control-topics" >}}).
- The brokers copy their metrics reporter from this image, so they restart when you change `cruiseControlConfig.image`.

### Metrics exporter and `KAFKA_OPTS` {#metrics-exporter}

You can now set `KAFKA_OPTS` in the `envs` of a broker configuration without switching off the metrics exporter. Set it after the upgrade, because in 0.34.0 it still switches the exporter off.

If your own JVM options start a Prometheus JMX exporter, also a copy of the one from the operator, remove it from them after the upgrade. This is deprecated. It still works, because the operator then adds no exporter, but from 0.37 on Kafka does not start with both. To use your own exporter, see [Use your own metrics exporter]({{< relref "/docs/monitoring/_index.md#own-exporter" >}}).

Until you remove it, start the Kafka tools in a broker pod with `env KAFKA_OPTS= KAFKA_JVM_PERFORMANCE_OPTS= <tool>`. Otherwise they fail with "Address already in use".

### Orphan deletion with an older operator {#orphan-deletion-before-upgrade}

{{< warning >}}Do not use orphan deletion for a KRaft cluster without `zkAddresses` before the upgrade. Koperator 0.34.0 and older can delete its topics in Kafka.{{< /warning >}}
