# Changelog

All notable changes to this project are documented in this file. The format is based on
[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/). Releases before 1.0.0 can contain breaking changes in
any version; they are marked **Breaking:**.

For 0.34.0 and older, see the [GitHub Releases page](https://github.com/adobe/koperator/releases).

## [Unreleased]

### Changed

- (cruisecontrol) The default image is `adobe/cruise-control:3.1.0-adbe-20270104`: it is smaller, and its OpenAPI
  document has the right defaults. The brokers copy their metrics reporter from this image, so clusters on the default
  image restart their brokers at the upgrade (#482, #487).

### Deprecated

- (ingress) `ingressControllerTargetPort` of an external listener is ignored: Envoy listens on the `anyCastPort`, and
  Contour never used this setting. Remove it from your manifests. A later release removes the field (#457).

### Fixed

- (cruisecontrol) With the default image, removing a disk can no longer stall for three minutes per partition, when
  leaders changed shortly before. Cruise Control waited for leader elections that Kafka refused (#487).
- (ingress) With `removeUnusedIngressResources: true`, the operator looks for unused Envoy and Contour objects after a
  change of the `KafkaCluster` spec and otherwise at most every 12 hours, not at each reconcile. It no longer sends a `delete` for
  each broker without a `NodePort` Service (#478).
- (ingress) The Service of Envoy forwards the `anyCastPort` to the port on which Envoy listens. Before, these connections
  failed if `anyCastPort` and `ingressControllerTargetPort` (both 29092 by default) were different. The upgrade restarts
  Envoy once in such a cluster, not the brokers. If Envoy cannot open an `anyCastPort` below 1024, use a higher one, or
  set the sysctl `net.ipv4.ip_unprivileged_port_start` in `envoyConfig.podSecurityContext` (#457).
- (webhook) The webhook checks the `anyCastPort`, on which Envoy listens, for a collision with the other ports of Envoy.
  Before, it checked `ingressControllerTargetPort` (#457).
- With `webhook.enabled=true`, the webhook no longer rejects `externalStartingPort: 0` with `NodePort`, where Kubernetes
  chooses the ports, and `externalStartingPort: -1`, which turns on TLS for Envoy and Contour (#463).
- A Contour listener without `anyCastPort` uses the default port 29092. Before, it crashed each reconcile (#463).
- The sample with all settings, `banzaicloud_v1beta1_kafkacluster.yaml`, can be applied again. Before, the API server
  rejected it (#461).
- (alerts) Two requests to the alert endpoint at the same time no longer crash the operator (#457).
- (ingress) With `removeUnusedIngressResources: true`, the operator keeps the Contour services of the brokers, which it
  deleted and created again at each reconcile, and the Envoy or Contour objects of a listener whose name contains the
  name of another listener, for example `ext` and `ext2` (#457).
- (ingress) `removeUnusedIngressResources: true` works in a cluster with an external listener that Contour does not
  serve. Before, every reconcile of such a cluster failed. The operator now also deletes unused `HTTPProxies`, and does
  not need the Contour CRDs (#457).
- (ingress) A `NodePort` listener with several ingress configs, of which only some have a `hostnameOverride`, advertises
  the right address for each broker. Before, a broker could get the `hostnameOverride` of another ingress config, and
  its address could change at each reconcile. A KRaft broker uses the right address after its next restart (#457).
- (ingress) A broker whose `brokerIngressMapping` changes advertises the address of its new ingress config. Before, the
  operator chose the new or the previous address at random at each reconcile. A KRaft broker could keep the previous
  one after its restart, when the operator no longer uses it (#457).
- (kafka) `super.users` has the right certificate name for an internal TLS listener for the brokers or the controllers
  that uses the generated certificate and comes after another such listener and one with its own `serverSSLCertSecret`,
  in this order. Before, the user of that `serverSSLCertSecret` became a superuser instead. The upgrade restarts the
  brokers of such a cluster once (#457).
- (operator) A write of the cluster status that ends in a time-out is reported and tried again. Before, the operator
  could go on as if the status were stored (#457).
- (cruisecontrol) With an `emptyDir` without `sizeLimit` as storage, the error says what to set for the capacity of
  Cruise Control. Before, the reconcile panicked again and again (#457).
- (cruisecontrol) After a disk is added, the rebalance waits for that disk also if the path of another disk starts with
  the same name, for example `/kafka-logs1` and `/kafka-logs10` (#457).
- (kafkatopic) Deleting a `KafkaTopic` no longer waits forever when a client creates the topic in Kafka again at once, or
  when Kafka does not finish the deletion. The operator waits at most 30 seconds and tries again later. Before, each such
  topic blocked one of the 10 `KafkaTopic` workers until the operator restarted (#457).
- (kafkauser) With the cert-manager PKI, `includeJKS` of a `KafkaUser` can be changed later. When it is turned on, the
  keystore is added to the existing `Secret`. When it is turned off, a keystore that is already there stays. Before, the
  operator waited forever after any change (#457).
- (kafkauser) A `KafkaUser` with `includeJKS` recovers when its `Certificate` is deleted, or when the first try to
  create it fails, for example because the webhook of cert-manager does not answer. Before, each later try failed with
  "already exists" (#457).
- (cruisecontrol) `exclude_recently_removed_brokers: "false"` on a `CruiseControlOperation` now reaches Cruise Control.
  Before, it was ignored and recently removed brokers were always excluded. Check operations that set it (#482).

## [0.35.0] - 2026-12-29

Before you upgrade, read the **Breaking:** entries and apply the new CRDs, which Helm does not upgrade: see
[Upgrading the chart](https://github.com/adobe/koperator/blob/main/charts/kafka-operator/README.md#upgrading-the-chart).

### Added

- A namespace admin can install the operator: apply
  [`namespaced-installer.yaml`](https://github.com/adobe/koperator/blob/main/config/samples/rbac/namespaced-installer.yaml)
  once. New values `rbac.create` and `rbac.nodeAccess.enabled`, and flag `--leader-election-id` (#430, #431).
- The `ClusterDegraded` state, and `status.degraded`, `status.cruiseControlRetryState` and `status.retainedData`, which
  say why. See [Cluster health](https://opensource.adobe.com/koperator/docs/operations/#cluster-health) (#435).
- `Warning` events on the `KafkaCluster`: `DataRetained`, `CruiseControlOperationFailing`, `NodeAccessForbidden` and
  `EmptyBrokerList` (#435), `BrokerShutdownWaitExpired` (#415), and `JVMOptionIgnored` (#454).
- Broker pods without the KRaft controller role have a readiness check: they are ready once Kafka accepts connections.
  A broker whose log recovery takes more than 5 minutes shows as down until it is done. The upgrade restarts each of
  these pods once. See
  [Cluster health](https://opensource.adobe.com/koperator/docs/operations/#cluster-health) (#443).
- Failed broker pods, and `Pending` ones that never started and are tainted or outdated, are replaced, with a backoff
  of up to 5 minutes between repeated replacements.

### Changed

- **Breaking:** The chart grants only namespaced permissions by default (#430, #431). An upgrade with default values
  removes the operator `ClusterRole`, so the operator can no longer read `Nodes`; watches only the release namespace
  unless `operator.namespaces` is set (empty still means all); removes the validating webhook, so invalid
  `KafkaCluster` and `KafkaTopic` changes are not rejected; stops support for `KafkaUser` with the `k8s-csr` backend;
  and serves metrics over HTTP, without the auth proxy. To keep the previous behavior, set these values, and keep only
  the lines that you need:

  ```yaml
  operator:
    namespaces: "kafka,cert-manager" # your previous list, or "" if it was empty
  certManager:
    enabled: true                    # TLS with the cert-manager PKI
  webhook:
    enabled: true
  certSigning:
    enabled: true
  prometheusMetrics:
    authProxy:
      enabled: true
  rbac:
    nodeAccess:
      enabled: true                  # rackAwareness or nodePortNodeAddressType
  ```

- **Breaking:** Without the webhook, a `KafkaTopic` whose `spec.name` is an existing Kafka topic overwrites its config,
  and deleting the `KafkaTopic` deletes the topic and its data. Set `webhook.enabled=true` if the people who create
  `KafkaTopic` resources must not be able to do this by mistake.
- **Breaking:** The leader election `Lease` is now named `<fullname>-leader-election`. Do not set `operator.image.tag`
  to an older version, which does not start with this chart. The operator is briefly unavailable during each upgrade,
  and with the webhook, changes to `KafkaCluster` and `KafkaTopic` can be rejected during that time.
- **Breaking:** `ClusterRunning` now means healthy. Automation that waits for it now waits for health. In
  `ClusterDegraded`, alert actions add and resize volumes and add brokers, but remove no broker. The fields that say why
  need the new CRD; with the old one, kept data alone does not show as degraded (#435).
- **Breaking:** The operator needs `Describe` permission on all Kafka topics. Without it, it cannot see the replicas of
  those topics on a broker that is down, when it decides whether data can be deleted (#435).
- **Breaking:** The operator skips a watched namespace when it cannot list and watch every resource type in its
  `Role`, also `httpproxies`, `certificates` and `issuers` when those features are off. If you manage the permissions
  yourself, check this before you upgrade.
- **Breaking:** The operator no longer uses `deletecollection`. If you manage the permissions yourself, it needs `delete`
  on `kafkatopics` and `kafkausers` in each watched namespace. Before you go back to an older version, let running
  cluster deletions finish and restore `deletecollection` (#415).
- **Breaking:** Deleting a KRaft cluster without `zkAddresses` no longer deletes its topics in Kafka. Do not use orphan
  deletion for such a cluster before the upgrade: an older operator can delete the topics. See
  [Deleting a cluster](https://opensource.adobe.com/koperator/docs/operations/#delete-a-cluster) (#415).
- All Services of the brokers now publish brokers that are not ready, so that a readiness check never cuts off a broker
  that still works. This includes the NodePort and Contour Services, and cannot be turned off (#443).
- The operator sets `-Dsun.net.inetaddr.ttl=5` for brokers and controllers. It replaces another value in
  `kafkaJvmPerfOpts` or `KAFKA_JVM_PERFORMANCE_OPTS`, but not one from `valueFrom`, and warns about it once.
  To use another value, set the option after the upgrade in `KAFKA_OPTS`, in the `envs` of the broker config (#454).
- `KAFKA_OPTS` now belongs to you: setting it no longer switches off the metrics exporter in broker and controller pods.
  The operator adds no exporter if your JVM options already have one, or if you set `JMX_EXPORTER_AGENT` to `""` in
  `envs`. Yours must then use port 9020, as before. The upgrade restarts each broker and controller pod once (#454).
- An empty `operator.namespaces` still watches all namespaces, but the chart no longer grants read access to the
  `Namespace` objects, which the operator does not need (#415).
- Upgrading from 0.31.0 or older restarts every broker once, because the start script in the pod changed in 0.32.0, and
  Envoy once, because its config changed in 0.34.0.
- A removal whose `CruiseControlOperation` was deleted no longer counts as done: a new one is created. To stop a removal
  for a while, pause the operation (#435).
- `errorPolicy: ignore` still stops the retries, but no longer leads to the deletion of data that Kafka still needs.
  After the finished operation is removed by its time to live, a new drain starts (#435).
- With `rackAwareness`, the rack is kept in the status instead of being written into `spec.brokers[].readOnlyConfig`.
  Check that the `rackAwareness.labels` names exist on your nodes: a broker whose rack was recorded as empty restarts
  once if they do. See [Rack awareness](https://opensource.adobe.com/koperator/docs/rackawareness/#under-the-hood)
  (#435).
- An empty `spec.brokers` is rejected by the CRD and the webhook. With the old CRD, the operator changes nothing for
  such a cluster. To remove a cluster, delete the `KafkaCluster` (#435).
- Failed and replaced broker pods no longer wait for `concurrentBrokerRestartCountPerRack`, and PVCs that another owner
  controls are no longer deleted.
- Samples with `rackAwareness` use `RackAwareDistributionGoal`. If you add it to a running cluster, replicas move
  between zones; add it to `self.healing.goals` too if you set that, or Cruise Control does not start (#435).
- A rolling upgrade restarts the active controller last, so that another one takes over only once: after all brokers in
  ZooKeeper mode, and after the other controllers in KRaft mode. Separate KRaft controllers restart before the brokers
  (#454).
- `status.rollingUpgradeStatus.lastSuccess` is set when the last pod of a rolling upgrade is ready and the cluster is
  healthy. Before, it was set when the last pod was deleted (#454).
- The KRaft samples use Kafka 4.2.2 with Java 25. The default image is still Kafka 3.9.2 (#440).
- The default Cruise Control image is `adobe/cruise-control:3.1.0-adbe-20261229`. It finds a restarted broker after 5
  seconds instead of 60, and has a setting for `min.insync.replicas` of its sample topics, which the samples now use. The
  brokers copy their metrics reporter from this image, so they restart if you change it. If you set
  `cruise.control.metrics.topic.min.insync.replicas`, it now also changes an existing topic: do not set it to 2 if the
  topic has only two replicas (#454).
- Samples detect uneven replica and disk load (`ReplicaDistributionGoal`, `DiskUsageDistributionGoal`) (#435).
- Upgrading from 0.34.0 can restart the brokers, one at a time: the generated pod definition and broker configuration changed.

### Deprecated

- `spec.publishNotReadyAddresses` is ignored: the value is always `true`, because no other broker can answer for the
  partitions that a broker leads. Remove it from your manifests. A later release removes the field (#443).
- A Prometheus JMX exporter in your own JVM options, also a copy of ours. After the upgrade, remove it there. To use your
  own, set `JMX_EXPORTER_AGENT` to `<jar>=9020:<config file>`. From 0.37 on, Kafka does not start with both. Until you
  remove it, start the Kafka tools in the pod with `env KAFKA_OPTS= KAFKA_JVM_PERFORMANCE_OPTS= <tool>`, or they fail
  with "Address already in use" (#454).

### Fixed

- A rolling restart no longer stops writes for up to a minute. Brokers and controllers now cache the address of another
  pod for 5 seconds instead of 60, so that they find it again after its restart. The upgrade restarts each broker and
  controller pod once, and the pause can still happen during this restart (#454).
- A broker that hangs without closing its connections no longer makes most reconciles fail. The operator opens a second
  connection when the first one gets no answer for 2 seconds, and one connection per reconcile instead of one per broker
  (#454).
- The data of a removed broker or disk is deleted only after Kafka confirms that it holds no replicas. Before, a failed,
  ignored or deleted drain could delete the only replica of a partition. See
  [Removing brokers and disks](https://opensource.adobe.com/koperator/docs/operations/#remove-brokers-and-disks)
  (#435).
- In KRaft mode, a removed broker is also unregistered from Kafka once its pod is gone. Before, Kafka kept its
  registration, which can block a later upgrade of the feature versions. Brokers that you removed before this upgrade
  stay registered. After the upgrade, run this for each of them in a broker pod (#454):
  `env KAFKA_JVM_PERFORMANCE_OPTS= /opt/kafka/bin/kafka-cluster.sh unregister --bootstrap-server <address> --id <broker ID>`
- Adding a broker or disk back while it is being removed cancels the removal, and Cruise Control forgets it. Run a
  rebalance afterwards (#435).
- Removing a broker while it is being added cancels the add and drains it, instead of waiting for the add to end (#435).
- A broker that is removed while it is dead, for example because its node is gone, is now drained. If it cannot be
  drained and may hold data, `status.retainedData` says so (#435).
- Deleting a KRaft cluster with separate broker and controller pods shuts down the brokers before the controllers (#415).
- In a KRaft cluster with separate controller pods, the `<cluster>-all-broker` Service and the shared Contour Service send
  clients only to brokers. Before, connections to a controller were refused, also those of the operator and Cruise Control
  when `headlessServiceEnabled` is `false` (#442).
- Deleting a cluster no longer fails when its name and namespace together are longer than 62 characters (#415).
- With the webhook, a `KafkaTopic` that is being deleted no longer hangs when its cluster cannot be looked up (#415).
- Removing failed or terminating brokers no longer stalls while Cruise Control is unavailable.
- Removing a broker no longer leaves a disk rebalance or disk removal that it shared with other brokers failing forever.
  It is cancelled and created again for the brokers that stay, also on a cluster that is already stuck (#435).
- A scale-up together with a configuration change no longer deadlocks the rolling upgrade (#435).
- A failed status write no longer leaves a broker running with its old configuration (#435).
- Applying a manifest without the `broker.rack` lines no longer removes the rack from the brokers (#435).
- Broker pod crashes and volume claim status changes now trigger a reconcile.
- A stale `remove_disks` retry no longer blocks other Cruise Control operations.
- While one Cruise Control hangs, the operator keeps working on its other clusters. Before, it could wait forever. Now it
  waits at most 30 seconds, or 2 minutes for data that Cruise Control has to compute, and tries again later. Only a
  command that moves data still has no limit, so that it is not sent twice (#454).
- With `webhook.enabled=true`, creating or changing a `KafkaTopic` no longer fails after 10 seconds when Kafka is slow.
  The webhook now has 30 seconds, and stops its own check just before that, so that the error names the cause (#418).
- With TLS, the operator no longer waits forever when it cannot read the client certificate `Secret`. It reports an error
  after 10 seconds and tries again (#418).
- Broker pod label changes no longer need the `patch` permission on pods.
- A missing permission to read `Nodes` is retried every 30 seconds, instead of leaving the cluster stalled after the
  permission is granted (#434).
- A KRaft cluster on Kafka 4 with eligible leader replicas (ELR) no longer stays in `ClusterReconciling` when
  `clusterWideConfig` has no `min.insync.replicas`: the operator keeps the value that Kafka set (#440).
- The per-broker `config` of KRaft brokers is applied on Kafka 4, which refused it because the operator added
  `advertised.listeners`. As before, a KRaft broker uses a changed advertised address only after its next restart, which
  the operator does not start. On Kafka 3.9, the operator no longer keeps retrying that change (#440).
- Samples use the `topology.kubernetes.io` rack awareness labels, which current nodes have (#435).
- The count of firing `rollingupgrade` alerts (`status.rollingUpgradeStatus.errorCount`) is no longer lost after a write
  conflict, which could let a rolling upgrade restart brokers in spite of them (#435).
- A storage config with neither `pvcSpec` nor `emptyDir` is now reported as an error. Before, the operator stopped
  updating the cluster without saying why (#435).
- `alertManager.port` changes only the port of the alert Service. Before, any value other than 9001 sent the alerts to a
  port on which the operator does not listen (#366).
- Setting a chart value that is required to `null` fails with an error that names it, and `null` for `healthProbes`,
  `contour.enabled` and `certManager.enabled` means the default. With `webhook.certs.generate=false`, the error names
  the missing certificate value (#366).
- With `prometheusMetrics.authProxy.enabled=true`, the auth proxy can check who scrapes the metrics. Before, its
  permissions went to an account that no pod used. That account and the `prometheusMetrics.authProxy.serviceAccount` values
  are removed: delete the values from your settings (#407).
- Deleting a `KafkaUser`, or an entry of its `topicGrants`, now deletes the ACLs in Kafka. Before, they stayed, and the
  user kept its access. ACLs that are left from before the upgrade stay: find them with `kafka-acls.sh --list` and delete
  them by hand (#391).
- `status.acls` of a `KafkaUser` also lists the `DescribeConfigs` ACLs, which the operator always created (#391).

### Security

- Broker configuration and `Secret` contents are no longer written to debug and error logs.

[Unreleased]: https://github.com/adobe/koperator/compare/0.35.0...HEAD
[0.35.0]: https://github.com/adobe/koperator/compare/0.34.0...0.35.0
