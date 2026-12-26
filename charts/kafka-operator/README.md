# Koperator chart

The [Koperator](https://github.com/adobe/koperator) is a Kubernetes operator to deploy and manage [Apache Kafka](https://kafka.apache.org) resources for a Kubernetes cluster.

## Prerequisites

- Kubernetes 1.35.0+
- Helm 3.8+ (for OCI registry support)

CI covers Kubernetes 1.35.0 and 1.37.0. The chart's `kubeVersion` constraint also accepts distribution-specific version suffixes.

## Installing the chart

Before installing the chart, you must first install the Koperator CustomResourceDefinition resources.
This is performed in a separate step to allow you to easily uninstall and reinstall Koperator without deleting your installed custom resources.

```bash
kubectl apply -f https://raw.githubusercontent.com/adobe/koperator/refs/heads/main/config/base/crds/kafka.banzaicloud.io_cruisecontroloperations.yaml
kubectl apply -f https://raw.githubusercontent.com/adobe/koperator/refs/heads/main/config/base/crds/kafka.banzaicloud.io_kafkaclusters.yaml
kubectl apply -f https://raw.githubusercontent.com/adobe/koperator/refs/heads/main/config/base/crds/kafka.banzaicloud.io_kafkatopics.yaml
kubectl apply -f https://raw.githubusercontent.com/adobe/koperator/refs/heads/main/config/base/crds/kafka.banzaicloud.io_kafkausers.yaml
```

To install the chart from the OCI registry. Use `--skip-crds` since the CRDs were already installed in the
previous step - without it, Helm's own CRD install can conflict with the `kubectl apply` above
([#265](https://github.com/adobe/koperator/issues/265)):

> 📦 **View available versions**: [ghcr.io/adobe/helm-charts/kafka-operator](https://github.com/adobe/koperator/pkgs/container/helm-charts%2Fkafka-operator/versions)

OCI registries have no floating "latest" tag, so `--version` is required (see available versions above):

```bash
helm install kafka-operator oci://ghcr.io/adobe/helm-charts/kafka-operator \
  --version 0.34.0 --namespace=kafka --create-namespace --skip-crds
```

## Permissions

With default values, the chart creates only namespaced objects: a `Role` and `RoleBinding` in each watched
namespace, and one in the release namespace for leader election. The operator watches the release namespace.
To watch other namespaces, set `operator.namespaces` to a comma-separated list. The namespaces must exist, and
the installer needs rights in each of them.

### Namespaces that you have no rights in

Set `rbac.create` to `false`. The chart then creates a `Role` only in the release namespace. The owner of each
other watched namespace creates the `Role` and `RoleBinding` there, before or after the install. The owner renders
them with the same release name, namespace and name overrides as the install, and needs the same rights as an
installer:

```bash
helm template kafka-operator oci://ghcr.io/adobe/helm-charts/kafka-operator --version <version> \
  --namespace=<operator namespace> --set operator.namespaces=<owner namespace> -s templates/operator-rbac.yaml \
  | yq 'select((.kind == "Role" or .kind == "RoleBinding") and .metadata.namespace == "<owner namespace>")' \
  | kubectl apply -f -
```

The operator skips a watched namespace while it cannot list and watch every resource type that it uses there. It
logs `skipping namespace` with the missing permissions, and serves the other namespaces. It does not start when it
has access to none. It checks the access only when it starts.

**The operator does not restart itself when permissions change.** Restart it from outside after an owner creates or
fixes a `Role`. Run this by hand, or make it a step of the process that applies the `Role`:

```bash
kubectl rollout restart deployment --namespace=<operator namespace> \
  --selector=app.kubernetes.io/instance=<release name>,app.kubernetes.io/component=operator
```

The account that runs it needs `patch` on that `Deployment`. A namespace owner usually does not have this in the
operator namespace. Note these limits:

- If an owner removes the access while the operator runs, it logs `forbidden` errors for that namespace until it
  restarts, and then skips it. The other namespaces are not affected.
- Resources in a skipped namespace are not handled. For example, a deleted `KafkaCluster` keeps its finalizer.
- An upgrade can add permissions. Until the owners apply the new `Role`, the operator skips their namespaces.

### Installing as a namespace admin

A cluster admin does this once:

1. Apply the CRDs.
2. Apply [`namespaced-installer.yaml`](https://github.com/adobe/koperator/blob/main/config/samples/rbac/namespaced-installer.yaml).
   It adds the Koperator rules to the built-in `admin` ClusterRole. Kubernetes only lets you create a `Role`
   if you hold every permission in it, and `admin` does not include custom resources.

A user who is `admin` of a namespace can then install the chart there:

```bash
helm install kafka-operator oci://ghcr.io/adobe/helm-charts/kafka-operator \
  --version <version> --namespace=<your namespace> --skip-crds
```

### Features that need a cluster admin

Each feature is off by default and adds only the cluster-wide objects that it needs.

| Value | What the chart adds |
| --- | --- |
| `operator.namespaces=""` | Watches all namespaces, with a `ClusterRole` that holds the operator rules |
| `webhook.enabled=true` | `ValidatingWebhookConfiguration` that validates `KafkaCluster` and `KafkaTopic` changes |
| `certSigning.enabled=true` | `ClusterRole` for `CertificateSigningRequests`. Needed for `KafkaUser` with the `k8s-csr` backend. |
| `certManager.enabled=true` | `ClusterRole` for `ClusterIssuers`. Needed for TLS with the cert-manager PKI when no `issuerRef` is set. |
| `prometheusMetrics.authProxy.enabled=true` | `ClusterRole` for `TokenReviews` and `SubjectAccessReviews`. Without it, metrics are served over plain HTTP. |
| `rbac.nodeAccess.enabled=true` | `ClusterRole` to read `Nodes`. Needed for `rackAwareness` and for NodePort listeners that use `nodePortNodeAddressType`. |

`certManager.enabled` and `certSigning.enabled` also add `certManager.namespace` to the watched namespaces,
because both use the CA secret there.

To use an already installed cert-manager:

```bash
helm install kafka-operator oci://ghcr.io/adobe/helm-charts/kafka-operator \
  --version <version> --namespace=kafka --create-namespace --skip-crds \
  --set certManager.enabled=true --set certManager.namespace=<your cert manager namespace>
```

## Upgrading the chart

`--version` is required, same as for install.

```bash
helm upgrade kafka-operator oci://ghcr.io/adobe/helm-charts/kafka-operator \
  --version <version> --namespace=kafka
```

### Behavior change: empty broker list

The new CRD rejects an empty `spec.brokers`. With the old CRD, the operator does not reconcile such a cluster: it
records an `EmptyBrokerList` event and changes nothing. Add the brokers back, or delete the `KafkaCluster` to remove it.

### Behavior change: the `ClusterDegraded` state

`status.state: ClusterRunning` now means healthy. A `KafkaCluster` is `ClusterDegraded` when a partition has no leader,
Kafka cannot be reached, a broker is down, a Cruise Control operation has failed and is retrying or paused, or data was
kept. `status.degraded`, `status.cruiseControlRetryState` and `status.retainedData` say which. Under-replicated
partitions alone do not count. A new broker pod has five minutes to become ready before it counts as down.

- Automation that waits for `ClusterRunning` now waits for health.
- The operator records a `Warning` event on the `KafkaCluster` when data is kept, an operation is paused or keeps
  failing, or Node access is forbidden.
- In `ClusterDegraded`, alert actions still add and resize volumes and add brokers, but remove no broker.
- Helm does not upgrade CRDs. Apply the new `KafkaCluster` CRD, or the fields that say why are dropped. The state
  works without it, except for kept data: `retainedData` is dropped, so kept data alone does not show as degraded.
- An operation with `errorPolicy: ignore` does not count once it has failed. That ends when its TTL deletes it and the
  task is created again.

### Behavior change: rack awareness

With `rackAwareness` set, the operator no longer writes `broker.rack` into `spec.brokers[].readOnlyConfig`. It keeps
the rack in `status.brokersState[].rackAwarenessState`, so applying your manifest again changes nothing. Lines that
an earlier release wrote into the spec keep working.

- The rack of a broker is the `broker.rack` of its own `readOnlyConfig`, else the recorded one, else the cluster-wide
  `readOnlyConfig`.
- The first recorded rack is kept, also when the broker moves to a node in another zone.
- A broker without a known rack, because its node has none of the `rackAwareness` labels, starts with an empty one. It
  restarts once when the labels appear. This can also happen after the upgrade, for a broker with an empty recorded
  rack whose node has the labels now. Check that the names in `rackAwareness.labels` exist on your nodes.

### Behavior change: removing brokers and disks

The operator now deletes the data of a removed broker or disk only after Kafka confirms that it holds no replicas.
If Kafka cannot be asked, or does not give a complete answer, the data is kept and checked again.

- The operator needs `Describe` permission on all topics. Without it, Kafka does not list those topics, and the
  operator cannot see their replicas on a broker that is down.
- To give up the data of a broker or disk that cannot come back, delete its `PersistentVolumeClaim`. The operator then
  finishes the removal.
- A removal whose `CruiseControlOperation` was deleted no longer counts as done: the operator creates a new one. To
  stop a removal for a while, pause the operation.
- Adding a broker or disk back while it is being removed cancels the removal and its `CruiseControlOperation`. The
  broker or disk can hold fewer replicas than before, so run a rebalance. The operator also makes Cruise Control
  forget that it removed the broker, so that it can move replicas to it again.
- Removing a broker while it is being added cancels the add and drains the broker. Brokers that are added by the same
  operation get a new one.
- The operator does the same after you drain a broker that stays in the spec with your own `remove_broker`
  `CruiseControlOperation`: Cruise Control can then move replicas back to it.
- `errorPolicy: ignore` on a `CruiseControlOperation` still stops the retries, but no longer leads to the deletion of
  data that Kafka still needs. This ends when the finished operation is removed after its time to live: the operator
  then starts a new drain.

### Breaking change: namespaced permissions by default

This release changes chart defaults. An upgrade with default values:

- removes the operator `ClusterRole`, so the operator can no longer read `Nodes`
- watches only the release namespace, unless you set `operator.namespaces`. An empty value still means all
  namespaces.
- removes the validating webhook, so invalid `KafkaCluster` and `KafkaTopic` changes are not rejected
- stops support for `KafkaUser` with the `k8s-csr` backend
- serves metrics over HTTP, without the auth proxy

To keep the previous behavior, set these values. Keep only the lines that you need.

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

**Without the webhook, a `KafkaTopic` can take over an existing topic.** If its `spec.name` is a topic that
already exists in Kafka, the operator overwrites that topic's config, and deleting the `KafkaTopic` deletes the
topic and its data. Set `webhook.enabled=true` if the people who create `KafkaTopic` resources must not be able
to do this by mistake.

The leader election `Lease` is now named `<fullname>-leader-election`, and no longer depends on the watched
namespaces. To change its name safely, the chart stops the old operator pod before it starts the new one, so you
do not need to scale it down first. An operator image from an earlier release does not know this option and does
not start, so do not set `operator.image.tag` to an older version.
The operator is not available for a short time during each upgrade. With `webhook.enabled=true`, changes to
`KafkaCluster` and `KafkaTopic` resources can be rejected during that time.

## Uninstalling the Chart

To uninstall/delete the `kafka-operator` release:

```
$ helm delete --purge kafka-operator
```

The command removes all the Kubernetes components associated with the chart and deletes the release.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| additionalEnv | list | `[]` | Additional Environment Variables |
| additionalSidecars | list | `[]` | Additional Sidecars Configuration |
| additionalVolumes | list | `[]` | Additional volumes required for sidecars |
| affinity | object | `{}` | Operator pod affinity can be set |
| alertManager.enable | bool | `true` | AlertManager can be enabled |
| alertManager.permissivePeerAuthentication.create | bool | `false` | Permissive PeerAuthentication (Istio resource) for AlertManager can be created |
| alertManager.port | int | `9001` | AlertManager port |
| certManager.enabled | bool | `false` | Operator will integrate with the cert manager. Required for TLS with the cert-manager PKI backend. Needs cluster-admin to install. |
| certManager.namespace | string | `"cert-manager"` | Operator will look for the cert manager in this namespace namespace field specifies the Cert-manager's Cluster Resource Namespace. https://cert-manager.io/docs/configuration/ |
| certSigning.enabled | bool | `false` | Enable native certificate signing integration. Needs cluster-admin to install. |
| containerSecurityContext | object | `{}` | Container Security Context |
| contour.enabled | bool | `false` | Enable Project Contour ingress integration. Only enable this when the Kafka cluster uses `ingressController: contour`. When enabled, Project Contour's HTTPProxy CRD (projectcontour.io/v1) must be installed in the cluster, otherwise the operator fails to start. https://projectcontour.io |
| fullnameOverride | string | `""` | Release full name can be overwritten |
| healthProbes | object | `{}` | Health probes configuration |
| nameOverride | string | `""` | Release name can be overwritten |
| nodeSelector | object | `{}` | Operator pod node selector can be set |
| operator.annotations | object | `{}` | Operator pod annotations can be set |
| operator.developmentLogging | bool | `false` | Enable development logging |
| operator.image.pullPolicy | string | `"IfNotPresent"` | Operator container image pull policy |
| operator.image.repository | string | `"ghcr.io/adobe/koperator"` | Operator container image repository |
| operator.image.tag | string | `"0.34.0"` | Operator container image tag |
| operator.namespaces | string | `"{{ .Release.Namespace }}"` | Comma separated list of namespaces that the operator watches. The default is the release namespace. Empty means all namespaces, which needs cluster-admin to install. Otherwise the operator gets a Role in each listed namespace, so they must exist before the install. `certManager.namespace` is added when `certManager.enabled` or `certSigning.enabled` is true. |
| operator.resources.limits | object | `{"cpu":"200m","memory":"256Mi"}` | CPU/Memory limits |
| operator.resources.requests | object | `{"cpu":"200m","memory":"256Mi"}` | CPU/Memory requests |
| operator.serviceAccount.create | bool | `true` | If true, create the `operator.serviceAccount.name` service account |
| operator.serviceAccount.name | string | `"kafka-operator"` | ServiceAccount used by the operator pod |
| operator.verboseLogging | bool | `false` | Enable verbose logging |
| podSecurityContext | object | `{}` | Pod Security Context See https://kubernetes.io/docs/tasks/configure-pod-container/security-context/ |
| prometheusMetrics.authProxy.enabled | bool | `false` | If true, use auth proxy for Prometheus metrics. Needs cluster-admin to install. |
| prometheusMetrics.authProxy.image.pullPolicy | string | `"IfNotPresent"` | Auth proxy container image pull policy |
| prometheusMetrics.authProxy.image.repository | string | `"quay.io/brancz/kube-rbac-proxy"` | Auth proxy container image repository |
| prometheusMetrics.authProxy.image.tag | string | `"v0.23.1"` | Auth proxy container image tag |
| prometheusMetrics.authProxy.serviceAccount.create | bool | `true` | If true, create the service account (see `prometheusMetrics.authProxy.serviceAccount.name`) used by prometheus auth proxy |
| prometheusMetrics.authProxy.serviceAccount.name | string | `"kafka-operator-authproxy"` | ServiceAccount used by prometheus auth proxy |
| prometheusMetrics.enabled | bool | `true` | If true, use direct access for Prometheus metrics |
| prometheusMetrics.podMonitor.enabled | bool | `false` | If true, create a PodMonitor for Prometheus metrics |
| prometheusMetrics.podMonitor.interval | string | `"30s"` |  |
| rbac.create | bool | `true` | Create the `Role` and `RoleBinding` in watched namespaces other than the release namespace. Set to `false` when the owners of those namespaces grant the permissions. The operator skips a watched namespace while it has no access to it. |
| rbac.enabled | bool | `true` | Create rbac service account and roles |
| rbac.nodeAccess.enabled | bool | `false` | Allow the operator to read Nodes. Needed for `rackAwareness`, and for NodePort listeners with `nodePortNodeAddressType`. Needs cluster-admin to install. |
| replicaCount | int | `1` | Operator replica count can be set |
| tolerations | list | `[]` | Operator pod tolerations can be set |
| webhook.certs.generate | bool | `true` | Helm chart will generate cert for the webhook |
| webhook.certs.secret | string | `"kafka-operator-serving-cert"` | Helm chart will use the secret name applied here for the cert |
| webhook.enabled | bool | `false` | Operator will activate the admission webhooks for custom resources. Needs cluster-admin to install. Without it, a `KafkaTopic` can take over an existing Kafka topic, and deleting it then deletes the topic. |
