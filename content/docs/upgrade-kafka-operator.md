---
title: Upgrade the operator
shorttitle: Upgrade
weight: 15
---

When upgrading your Koperator deployment to a new version, complete the following steps.

{{< warning >}}**Breaking change in the chart defaults.** The chart now installs with namespaced permissions by default. An upgrade with default values:

- removes the operator `ClusterRole`, so the operator can no longer read `Nodes` (rack awareness, `nodePortNodeAddressType`)
- watches only the release namespace. Set `operator.namespaces` to keep watching others. An empty value still means all namespaces.
- removes the validating webhook, so invalid `KafkaCluster` and `KafkaTopic` changes are not rejected. Also, a `KafkaTopic` whose `spec.name` already exists in Kafka takes over that topic and overwrites its config, and deleting the `KafkaTopic` deletes the topic and its data. Set `webhook.enabled=true` if people who create `KafkaTopic` resources must not be able to do this by mistake.
- stops `KafkaUser` with the `k8s-csr` backend, and TLS with cert-manager until you set `certManager.enabled=true`
- serves operator metrics over HTTP, without the auth proxy

To keep the previous behavior, set the values that you need (`operator.namespaces`, `certManager.enabled`, `webhook.enabled`, `certSigning.enabled`, `prometheusMetrics.authProxy.enabled`, `rbac.nodeAccess.enabled`) as described in the [chart README](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/charts/kafka-operator/README.md#breaking-change-namespaced-permissions-by-default).

The leader election `Lease` is now named `<fullname>-leader-election`, and no longer depends on the watched namespaces. To change its name safely, the chart stops the old operator pod before it starts the new one, so you do not need to scale it down first. An operator image from an earlier release does not know this option and does not start, so do not set `operator.image.tag` to an older version. The operator is not available for a short time during each upgrade. With `webhook.enabled=true`, changes to `KafkaCluster` and `KafkaTopic` resources can be rejected during that time.
{{< /warning >}}

1. Update the CRDs from the same release tag as the operator you will install. Do not use CRDs from the development branch with a released chart.

    {{< warning >}}**Hazard of data loss** Do not delete the old CRD from the cluster. Deleting the CRD removes your Kafka cluster.{{< /warning >}}

1. Replace the KafkaCluster CRDs with the new ones on your cluster by running the following commands:

    ```bash
    kubectl apply --server-side -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_cruisecontroloperations.yaml
    kubectl apply --server-side -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkaclusters.yaml
    kubectl apply --server-side -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkatopics.yaml
    kubectl apply --server-side -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkausers.yaml
    ```

1. Update your Koperator deployment by running (OCI registries have no floating "latest" tag, so `--version` is required):

    ```bash
    helm upgrade kafka-operator \
    oci://ghcr.io/adobe/helm-charts/kafka-operator \
    --namespace=kafka \
    --version {{< param "latest_version" >}} \
    --skip-crds
    ```
