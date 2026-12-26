---
title: Install the operator
shorttitle: Install
weight: 10
---

These examples install Koperator {{< param "latest_version" >}} and use Kafka 3.9.2 on Java 21.
Use Kubernetes 1.35.0 for this guide. You can use kind or Minikube locally.
For the release defaults and supported Kubernetes versions, see
[Supported versions]({{< relref "compatibility-matrix.md" >}}).

{{< include-headless "warning-ebs-csi-driver.md" >}}

## Prerequisites

- A Kubernetes cluster (minimum 6 vCPU and 10 GB RAM). Red Hat OpenShift is also supported in Koperator version 0.24 and newer, but note that it needs some permissions for certain components to function.

> We believe in the `separation of concerns` principle, thus the Koperator does not install nor manage Apache ZooKeeper or cert-manager. Note that ZooKeeper is only required for traditional Kafka deployments - KRaft mode deployments do not require ZooKeeper.

## Install Koperator and its requirements independently {#install-kafka-operator-and-its-requirements-independently}

### Install cert-manager with Helm {#install-cert-manager-with-helm}

Koperator uses [cert-manager](https://cert-manager.io) for issuing certificates to clients and brokers and cert-manager is required for TLS-encrypted client connections. When you install Koperator, set `certManager.enabled=true` to use it (see [Install Koperator](#install-kafka-operator-with-helm)). It is recommended to deploy and configure a cert-manager instance if there is none in your environment yet.

> Note:
> - Koperator 0.24.0 and newer versions support cert-manager 1.10.0+ (which is a requirement for Red Hat OpenShift)
> - Koperator 0.18.1 and newer supports cert-manager 1.5.3-1.9.x
> - Koperator 0.8.x-0.17.0 supports cert-manager 1.3.x

1. Install cert-manager's CustomResourceDefinitions.

    ```bash
    kubectl apply \
    --validate=false \
    -f https://github.com/jetstack/cert-manager/releases/download/v1.11.0/cert-manager.crds.yaml
    ```

    Expected output:

    ```bash
    customresourcedefinition.apiextensions.k8s.io/certificaterequests.cert-manager.io created
    customresourcedefinition.apiextensions.k8s.io/certificates.cert-manager.io created
    customresourcedefinition.apiextensions.k8s.io/challenges.acme.cert-manager.io created
    customresourcedefinition.apiextensions.k8s.io/clusterissuers.cert-manager.io created
    customresourcedefinition.apiextensions.k8s.io/issuers.cert-manager.io created
    customresourcedefinition.apiextensions.k8s.io/orders.acme.cert-manager.io created
    ```

1. If you are installing cert-manager on a Red Hat OpenShift version **4.10** cluster, the default security computing profile must be enabled for cert-manager to work.

    1. Create a new `SecurityContextConstraint` object named `restricted-seccomp` which will be a copy of the OpenShift built-in `restricted` `SecurityContextConstraint`, but will also allow the `runtime/default` / `RuntimeDefault` security computing profile [according to the OpenShift documentation](https://docs.openshift.com/container-platform/4.10/security/seccomp-profiles.html#configuring-default-seccomp-profile_configuring-seccomp-profiles).

        ```bash
        oc create -f - <<EOF
        allowHostDirVolumePlugin: false
        allowHostIPC: false
        allowHostNetwork: false
        allowHostPID: false
        allowHostPorts: false
        allowPrivilegeEscalation: true
        allowPrivilegedContainer: false
        allowedCapabilities: null
        apiVersion: security.openshift.io/v1
        defaultAddCapabilities: null
        fsGroup:
            type: MustRunAs
        groups:
            - system:authenticated
        kind: SecurityContextConstraints
        metadata:
            annotations:
                include.release.openshift.io/ibm-cloud-managed: "true"
                include.release.openshift.io/self-managed-high-availability: "true"
                include.release.openshift.io/single-node-developer: "true"
                kubernetes.io/description: restricted denies access to all host features and requires pods to be run with a UID, and SELinux context that are allocated to the namespace.  This is the most restrictive SCC and it is used by default for authenticated users.
                release.openshift.io/create-only: "true"
            name: restricted-seccomp # ~
        priority: null
        readOnlyRootFilesystem: false
        requiredDropCapabilities:
            - KILL
            - MKNOD
            - SETUID
            - SETGID
        runAsUser:
            type: MustRunAsRange
        seLinuxContext:
            type: MustRunAs
        seccompProfiles: # +
            - runtime/default # +
        supplementalGroups:
            type: RunAsAny
        users: []
        volumes:
            - configMap
            - downwardAPI
            - emptyDir
            - persistentVolumeClaim
            - projected
            - secret
        EOF
        ```

        Expected output:

        ```bash
        securitycontextconstraints.security.openshift.io/restricted-seccomp created
        ```

    1. Elevate the permissions of the namespace containing the cert-manager service account.

        - Using the default `cert-manager` namespace:

            ```bash
            oc adm policy add-scc-to-group restricted-seccomp system:serviceaccounts:cert-manager
            ```

        - Using a custom namespace for cert-manager:

            ```bash
            oc adm policy add-scc-to-group anyuid system:serviceaccounts:{NAMESPACE_FOR_CERT_MANAGER_SERVICE_ACCOUNT}
            ```

        Expected output:

        ```bash
        clusterrole.rbac.authorization.k8s.io/system:openshift:scc:restricted-seccomp added: "system:serviceaccounts:{NAMESPACE_FOR_CERT_MANAGER_SERVICE_ACCOUNT}"
        ```

1. Install cert-manager.

    ```bash
    helm install \
    cert-manager \
    --repo https://charts.jetstack.io cert-manager \
    --version v1.11.0 \
    --namespace cert-manager \
    --create-namespace \
    --atomic \
    --debug
    ```

    Expected output:

    ```bash
    install.go:194: [debug] Original chart version: "v1.11.0"
    install.go:211: [debug] CHART PATH: /Users/pregnor/.cache/helm/repository/cert-manager-v1.11.0.tgz

    # ...
    NAME: cert-manager
    LAST DEPLOYED: Thu Mar 23 08:40:07 2023
    NAMESPACE: cert-manager
    STATUS: deployed
    REVISION: 1
    TEST SUITE: None
    USER-SUPPLIED VALUES:
    {}

    COMPUTED VALUES:
    # ...
    NOTES:
    cert-manager v1.11.0 has been deployed successfully!

    In order to begin issuing certificates, you will need to set up a ClusterIssuer
    or Issuer resource (for example, by creating a 'letsencrypt-staging' issuer).

    More information on the different types of issuers and how to configure them
    can be found in our documentation:

    https://cert-manager.io/docs/configuration/

    For information on how to configure cert-manager to automatically provision
    Certificates for Ingress resources, take a look at the `ingress-shim`
    documentation:

    https://cert-manager.io/docs/usage/ingress/
    ```

1. Verify that cert-manager has been deployed and is in running state.

    ```bash
    kubectl get pods -n cert-manager
    ```

    Expected output:

    ```bash
    NAME                                      READY   STATUS    RESTARTS   AGE
    cert-manager-6b4d84674-4pkh4               1/1     Running   0          117s
    cert-manager-cainjector-59f8d9f696-wpqph   1/1     Running   0          117s
    cert-manager-webhook-56889bfc96-x8szj      1/1     Running   0          117s
    ```

### Install zookeeper-operator with Helm (Optional for KRaft mode) {#install-zookeeper-operator-with-helm}

Koperator can use either [Apache Zookeeper](https://zookeeper.apache.org) or KRaft mode for Kafka cluster coordination:

- **For traditional deployments**: Deploy zookeeper-operator if your environment doesn't have an instance of it yet, and create a Zookeeper cluster if there is none in your environment yet for your Kafka cluster.
- **For KRaft mode deployments**: ZooKeeper is not required. Skip this section and see {{% xref "/docs/kraft.md" %}} for KRaft configuration.

If you're deploying a traditional Kafka cluster (non-KRaft), you must:

> Note: You are recommended to create a separate ZooKeeper deployment for each Kafka cluster. If you want to share the same ZooKeeper cluster across multiple Kafka cluster instances, use a unique zk path in the KafkaCluster CR to avoid conflicts (even with previous defunct KafkaCluster instances).

1. If you are installing zookeeper-operator on a Red Hat OpenShift cluster, elevate the permissions of the namespace containing the Zookeeper service account.

    - Using the default `zookeeper` namespace:

        ```bash
        oc adm policy add-scc-to-group anyuid system:serviceaccounts:zookeeper
        ```

    - Using a custom namespace for Zookeeper:

        ```bash
        oc adm policy add-scc-to-group anyuid system:serviceaccounts:{NAMESPACE_FOR_ZOOKEEPER_SERVICE_ACCOUNT}
        ```

    Expected output:

    ```bash
    clusterrole.rbac.authorization.k8s.io/system:openshift:scc:anyuid added: "system:serviceaccounts:{NAMESPACE_FOR_ZOOKEEPER_SERVICE_ACCOUNT}"
    ```

1. Install ZooKeeper using the [Pravega's Zookeeper Operator](https://github.com/pravega/zookeeper-operator).

    ```bash
    helm install \
    zookeeper-operator \
    --repo https://charts.pravega.io zookeeper-operator \
    --version 0.2.14 \
    --namespace=zookeeper \
    --create-namespace \
    --atomic \
    --debug
    ```

    Expected output:

    ```bash
    install.go:194: [debug] Original chart version: "0.2.14"
    install.go:211: [debug] CHART PATH: /Users/pregnor/.cache/helm/repository/zookeeper-operator-0.2.14.tgz

    # ...
    NAME: zookeeper-operator
    LAST DEPLOYED: Thu Mar 23 08:42:42 2023
    NAMESPACE: zookeeper
    STATUS: deployed
    REVISION: 1
    TEST SUITE: None
    USER-SUPPLIED VALUES:
    {}

    COMPUTED VALUES:
    # ...

    ```

1. Verify that zookeeper-operator has been deployed and is in running state.

    ```bash
    kubectl get pods --namespace zookeeper
    ```

    Expected output:

    ```bash
    NAME                                  READY   STATUS    RESTARTS   AGE
    zookeeper-operator-5857967dcc-gm5l5   1/1     Running   0          3m22s
    ```

### Deploy a Zookeeper cluster for Kafka {#deploy-a-zookeeper-cluster-for-kafka}

1. Create a Zookeeper cluster.

    {{< include-code "create-zookeeper.sample" "bash" >}}

1. Verify that Zookeeper has been deployed and is in running state with the configured number of replicas.

    ```bash
    kubectl get pods -n zookeeper
    ```

    Expected output:

    ```bash
    NAME                                  READY   STATUS    RESTARTS   AGE
    zookeeper-server-0                    1/1     Running   0          27m
    zookeeper-operator-54444dbd9d-2tccj   1/1     Running   0          28m
    ```

### Install prometheus-operator with Helm {#install-prometheus-operator-with-helm}

Koperator uses [Prometheus](https://prometheus.io/) for exporting metrics of the Kafka cluster. It is recommended to deploy a Prometheus instance if you don't already have one.

1. If you are installing prometheus-operator on a Red Hat OpenShift version **4.10** cluster, create a `SecurityContextConstraints` object `nonroot-v2` with the following configuration for Prometheus admission and operator service accounts to work.

    ```bash
    oc create -f - <<EOF
    allowHostDirVolumePlugin: false
    allowHostIPC: false
    allowHostNetwork: false
    allowHostPID: false
    allowHostPorts: false
    allowPrivilegeEscalation: false
    allowPrivilegedContainer: false
    allowedCapabilities:
        - NET_BIND_SERVICE
    apiVersion: security.openshift.io/v1
    defaultAddCapabilities: null
    fsGroup:
        type: RunAsAny
    groups: []
    kind: SecurityContextConstraints
    metadata:
        annotations:
            include.release.openshift.io/ibm-cloud-managed: "true"
            include.release.openshift.io/self-managed-high-availability: "true"
            include.release.openshift.io/single-node-developer: "true"
            kubernetes.io/description: nonroot provides all features of the restricted SCC but allows users to run with any non-root UID.  The user must specify the UID or it must be specified on the by the manifest of the container runtime. On top of the legacy 'nonroot' SCC, it also requires to drop ALL capabilities and does not allow privilege escalation binaries. It will also default the seccomp profile to runtime/default if unset, otherwise this seccomp profile is required.
        name: nonroot-v2
    priority: null
    readOnlyRootFilesystem: false
    requiredDropCapabilities:
        - ALL
    runAsUser:
        type: MustRunAsNonRoot
    seLinuxContext:
        type: MustRunAs
    seccompProfiles:
        - runtime/default
    supplementalGroups:
        type: RunAsAny
    users: []
    volumes:
        - configMap
        - downwardAPI
        - emptyDir
        - persistentVolumeClaim
        - projected
        - secret
    EOF
    ```

    Expected output:

    ```bash
    securitycontextconstraints.security.openshift.io/nonroot-v2 created
    ```

1. If you are installing prometheus-operator on a Red Hat OpenShift cluster, elevate the permissions of the Prometheus service accounts.

    > Note: OpenShift doesn't let you install Prometheus in the `default` namespace due to security considerations.

    - Using the default `prometheus` namespace:

        ```bash
        oc adm policy add-scc-to-user nonroot-v2 system:serviceaccount:prometheus:prometheus-kube-prometheus-admission
        oc adm policy add-scc-to-user nonroot-v2 system:serviceaccount:prometheus:prometheus-kube-prometheus-operator
        oc adm policy add-scc-to-user hostnetwork system:serviceaccount:prometheus:prometheus-operator-prometheus-node-exporter
        oc adm policy add-scc-to-user node-exporter system:serviceaccount:prometheus:prometheus-operator-prometheus-node-exporter
        ```

    - Using a custom namespace or service account name for Prometheus:

        ```bash
        oc adm policy add-scc-to-user nonroot-v2 system:serviceaccount:{NAMESPACE_FOR_PROMETHEUS}:{PROMETHEUS_ADMISSION_SERVICE_ACCOUNT_NAME}
        oc adm policy add-scc-to-user nonroot-v2 system:serviceaccount:{NAMESPACE_FOR_PROMETHEUS}:{PROMETHEUS_OPERATOR_SERVICE_ACCOUNT_NAME}
        oc adm policy add-scc-to-user hostnetwork system:serviceaccount:{NAMESPACE_FOR_PROMETHEUS}:{PROMETHEUS_NODE_EXPORTER_SERVICE_ACCOUNT_NAME}
        oc adm policy add-scc-to-user node-exporter system:serviceaccount:{NAMESPACE_FOR_PROMETHEUS}:{PROMETHEUS_NODE_EXPORTER_SERVICE_ACCOUNT_NAME}
        ```

    Expected output:

    ```bash
    clusterrole.rbac.authorization.k8s.io/system:openshift:scc:nonroot-v2 added: "{PROMETHEUS_ADMISSION_SERVICE_ACCOUNT_NAME}"
    clusterrole.rbac.authorization.k8s.io/system:openshift:scc:nonroot-v2 added: "{PROMETHEUS_OPERATOR_SERVICE_ACCOUNT_NAME}"
    clusterrole.rbac.authorization.k8s.io/system:openshift:scc:hostnetwork added: "{PROMETHEUS_NODE_EXPORTER_SERVICE_ACCOUNT_NAME}"
    clusterrole.rbac.authorization.k8s.io/system:openshift:scc:node-exporter added: "{PROMETHEUS_NODE_EXPORTER_SERVICE_ACCOUNT_NAME}"
    ```

1. Install the [Prometheus operator](https://github.com/prometheus-operator/prometheus-operator) and its CustomResourceDefinitions into the `prometheus` namespace.

    - On an OpenShift cluster:

        ```bash
        helm install \
        prometheus \
        --repo https://prometheus-community.github.io/helm-charts kube-prometheus-stack \
        --version 42.0.1 \
        --namespace prometheus \
        --create-namespace \
        --atomic \
        --debug \
        --set prometheusOperator.createCustomResource=true \
        --set defaultRules.enabled=false \
        --set alertmanager.enabled=false \
        --set grafana.enabled=false \
        --set kubeApiServer.enabled=false \
        --set kubelet.enabled=false \
        --set kubeControllerManager.enabled=false \
        --set coreDNS.enabled=false \
        --set kubeEtcd.enabled=false \
        --set kubeScheduler.enabled=false \
        --set kubeProxy.enabled=false \
        --set kubeStateMetrics.enabled=false \
        --set nodeExporter.enabled=false \
        --set prometheus.enabled=false \
        --set prometheusOperator.containerSecurityContext.capabilities.drop\[0\]="ALL" \
        --set prometheusOperator.containerSecurityContext.seccompProfile.type=RuntimeDefault \
        --set prometheusOperator.admissionWebhooks.createSecretJob.securityContext.allowPrivilegeEscalation=false \
        --set prometheusOperator.admissionWebhooks.createSecretJob.securityContext.capabilities.drop\[0\]="ALL" \
        --set prometheusOperator.admissionWebhooks.createSecretJob.securityContext.seccompProfile.type=RuntimeDefault \
        --set prometheusOperator.admissionWebhooks.patchWebhookJob.securityContext.allowPrivilegeEscalation=false \
        --set prometheusOperator.admissionWebhooks.patchWebhookJob.securityContext.capabilities.drop\[0\]="ALL" \
        --set prometheusOperator.admissionWebhooks.patchWebhookJob.securityContext.seccompProfile.type=RuntimeDefault
        ```

    - On a regular Kubernetes cluster:

        ```bash
        helm install prometheus \
        --repo https://prometheus-community.github.io/helm-charts kube-prometheus-stack \
        --version 42.0.1 \
        --namespace prometheus \
        --create-namespace \
        --atomic \
        --debug \
        --set prometheusOperator.createCustomResource=true \
        --set defaultRules.enabled=false \
        --set alertmanager.enabled=false \
        --set grafana.enabled=false \
        --set kubeApiServer.enabled=false \
        --set kubelet.enabled=false \
        --set kubeControllerManager.enabled=false \
        --set coreDNS.enabled=false \
        --set kubeEtcd.enabled=false \
        --set kubeScheduler.enabled=false \
        --set kubeProxy.enabled=false \
        --set kubeStateMetrics.enabled=false \
        --set nodeExporter.enabled=false \
        --set prometheus.enabled=false
        ```

    Expected output:

    ```bash
    install.go:194: [debug] Original chart version: "45.7.1"
    install.go:211: [debug] CHART PATH: /Users/pregnor/.cache/helm/repository/kube-prometheus-stack-45.7.1.tgz

    # ...
    NAME: prometheus
    LAST DEPLOYED: Thu Mar 23 09:28:29 2023
    NAMESPACE: prometheus
    STATUS: deployed
    REVISION: 1
    TEST SUITE: None
    USER-SUPPLIED VALUES:
    # ...

    COMPUTED VALUES:
    # ...
    NOTES:
    kube-prometheus-stack has been installed. Check its status by running:
        kubectl --namespace prometheus get pods -l "release=prometheus"

    Visit https://github.com/prometheus-operator/kube-prometheus for instructions on how to create & configure Alertmanager and Prometheus instances using the Operator.
    ```

1. Verify that prometheus-operator has been deployed and is in running state.

    ```bash
    kubectl get pods -n prometheus
    ```

    Expected output:

    ```bash
    NAME                                                   READY   STATUS    RESTARTS   AGE
    prometheus-kube-prometheus-operator-646d5fd7d5-s72jn   1/1     Running   0          15m
    ```

### Install Koperator with Helm {#install-kafka-operator-with-helm}

Koperator can be deployed using its [Helm chart](https://github.com/adobe/koperator/tree/{{< param "latest_version" >}}/charts).

1. Install the CRDs from the same release as the operator. Use server-side apply because the KafkaCluster schema exceeds the size limit for the annotation that client-side apply creates. Installing CRDs separately lets you reinstall the operator without deleting your custom resources.

    ```bash
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_cruisecontroloperations.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkaclusters.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkatopics.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkausers.yaml
    ```

    Expected output:

    ```bash
    customresourcedefinition.apiextensions.k8s.io/cruisecontroloperations.kafka.banzaicloud.io created
    customresourcedefinition.apiextensions.k8s.io/kafkaclusters.kafka.banzaicloud.io created
    customresourcedefinition.apiextensions.k8s.io/kafkatopics.kafka.banzaicloud.io created
    customresourcedefinition.apiextensions.k8s.io/kafkausers.kafka.banzaicloud.io created
    ```

1. If you are installing Koperator on a Red Hat OpenShift cluster:

    1. Elevate the permissions of the Koperator namespace.

        - Using the default `kafka` namespace:

            ```bash
            oc adm policy add-scc-to-group anyuid system:serviceaccounts:kafka
            ```

        - Using a custom namespace for Koperator:

            ```bash
            oc adm policy add-scc-to-group anyuid system:serviceaccounts:{NAMESPACE_FOR_KOPERATOR}
            ```

        Expected output:

        ```bash
        clusterrole.rbac.authorization.k8s.io/system:openshift:scc:anyuid added: "system:serviceaccounts:{NAMESPACE_FOR_KOPERATOR}"
        ```

    1. If the Kafka cluster is going to run in a different namespace than Koperator, elevate the permissions of the Kafka cluster broker service account (`ServiceAccountName` provided in the KafkaCluster custom resource).

        ```bash
        oc adm policy add-scc-to-user anyuid system:serviceaccount:{NAMESPACE_FOR_KAFKA_CLUSTER_BROKER_SERVICE_ACCOUNT}:{KAFKA_CLUSTER_BROKER_SERVICE_ACCOUNT_NAME}
        ```

        Expected output:

        ```bash
        clusterrole.rbac.authorization.k8s.io/system:openshift:scc:anyuid added: "system:serviceaccount:{NAMESPACE_FOR_KAFKA_CLUSTER_BROKER_SERVICE_ACCOUNT}:{KAFKA_CLUSTER_BROKER_SERVICE_ACCOUNT_NAME}"
        ```

1. Install Koperator into the *kafka* namespace using the OCI Helm chart from GitHub Container Registry:

    > 📦 **View available versions**: [ghcr.io/adobe/helm-charts/kafka-operator](https://github.com/adobe/koperator/pkgs/container/helm-charts%2Fkafka-operator/versions)

    OCI registries have no floating "latest" tag, so `--version` is required (see available versions above):

    ```bash
    helm install kafka-operator oci://ghcr.io/adobe/helm-charts/kafka-operator --version {{< param "latest_version" >}} --namespace=kafka --create-namespace --skip-crds
    ```

    > Note: The defaults below apply to chart versions after 0.34.0. The 0.34.0 chart watches the `kafka` and `cert-manager` namespaces, turns on the webhook, `certSigning`, and the metrics auth proxy, and needs a cluster admin.

    By default, this install needs no cluster-wide permissions. The chart creates only a `Role` and a `RoleBinding`, and Koperator watches only the release namespace (`kafka` here). Features that need cluster-wide permissions are off by default. Turn them on with these values:

    | Value | When to set it |
    | --- | --- |
    | `certManager.enabled=true` | TLS with cert-manager (see {{% xref "/docs/ssl.md" %}}). Add `--set certManager.namespace=<namespace>` if cert-manager is not in `cert-manager`. |
    | `rbac.nodeAccess.enabled=true` | [Rack awareness]({{< relref "/docs/rackawareness/index.md" >}}), or NodePort listeners that set `nodePortNodeAddressType` |
    | `webhook.enabled=true` | The validating webhook for `KafkaCluster` and `KafkaTopic`. Without it, a `KafkaTopic` whose `spec.name` already exists in Kafka takes over that topic, and deleting the `KafkaTopic` deletes the topic and its data. |
    | `certSigning.enabled=true` | `KafkaUser` with the `k8s-csr` backend |
    | `prometheusMetrics.authProxy.enabled=true` | Metrics served over HTTPS through `kube-rbac-proxy` |
    | `operator.namespaces=""` | Watch all namespaces. To watch specific namespaces instead, set a comma-separated list. |

    A cluster admin must install the chart when you set any of these values, except a list in `operator.namespaces`. A list needs rights only in the listed namespaces, which must exist. An empty value (all namespaces) needs a cluster admin. To install as a namespace admin, or to watch namespaces that you have no rights in, see the [chart README](https://github.com/adobe/koperator/blob/main/charts/kafka-operator/README.md#permissions).

    > Note: Koperator checks its access to each watched namespace only when it starts. It logs and skips a namespace that it cannot use, and it does not start if it can use none. After permissions change, restart it: `kubectl rollout restart deployment --namespace=kafka --selector=app.kubernetes.io/instance=kafka-operator,app.kubernetes.io/component=operator`.

    #### Pull and inspect the chart before installation

    ```bash
    # Pull the chart locally
    helm pull oci://ghcr.io/adobe/helm-charts/kafka-operator --version {{< param "latest_version" >}}

    # Extract and inspect
    tar -xzf kafka-operator-{{< param "latest_version" >}}.tgz
    helm template kafka-operator ./kafka-operator/

    # Install from local chart
    helm install kafka-operator ./kafka-operator/ --namespace=kafka --create-namespace --skip-crds
    ```

    Expected output:

    ```bash
    install.go:194: [debug] Original chart version: ""
    install.go:211: [debug] CHART PATH: /Users/pregnor/development/src/github.com/adobe/koperator/kafka-operator-{{< param "latest_version" >}}.tgz

    # ...
    NAME: kafka-operator
    LAST DEPLOYED: Thu Mar 23 10:05:11 2023
    NAMESPACE: kafka
    STATUS: deployed
    REVISION: 1
    TEST SUITE: None
    USER-SUPPLIED VALUES:
    # ...
    ```

1. Verify that Koperator has been deployed and is in running state.

    ```bash
    kubectl get pods -n kafka
    ```

    Expected output:

    ```bash
    NAME                                       READY   STATUS    RESTARTS   AGE
    kafka-operator-operator-8458b45587-286f9   1/1     Running   0          62s
    ```

    With `prometheusMetrics.authProxy.enabled=true`, the pod also runs the `kube-rbac-proxy` container and shows `2/2`.

### Deploy a Kafka cluster {#deploy-a-kafka-cluster}

1. Create the Kafka cluster using the KafkaCluster custom resource. You can find various examples for the custom resource in {{% xref "/docs/configurations/_index.md" %}} and in the [Koperator repository](https://github.com/adobe/koperator/tree/{{< param "latest_version" >}}/config/samples).

    {{< include-headless "warning-listener-protocol.md" >}}

    - To create a sample Kafka cluster that allows unencrypted client connections, run the following command:

        ```bash
        kubectl create \
        -n kafka \
        -f https://raw.githubusercontent.com/adobe/koperator/v{{< param "latest_version" >}}/config/samples/simplekafkacluster.yaml
        ```

    - To create a sample Kafka cluster that allows TLS-encrypted client connections, install Koperator with `--set certManager.enabled=true` first, and then run the following command. For details on the configuration parameters related to SSL, see {{% xref "/docs/ssl.md#enable-ssl" %}}.

        ```bash
        kubectl create \
        -n kafka \
        -f https://raw.githubusercontent.com/adobe/koperator/v{{< param "latest_version" >}}/config/samples/simplekafkacluster_ssl.yaml
        ```

    - To create a sample Kafka cluster using KRaft mode (ZooKeeper-free), run the following command. For details on KRaft configuration, see {{% xref "/docs/kraft.md" %}}.

        ```bash
        kubectl create \
        -n kafka \
        -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/samples/kraft/simplekafkacluster_kraft.yaml
        ```

    Expected output:

    ```bash
    kafkacluster.kafka.banzaicloud.io/kafka created
    ```

1. Wait and verify that the Kafka cluster resources have been deployed and are in running state.

    ```bash
    kubectl -n kafka get kafkaclusters.kafka.banzaicloud.io kafka --watch
    ```

    Expected output:

    ```bash
    NAME    CLUSTER STATE        CLUSTER ALERT COUNT   LAST SUCCESSFUL UPGRADE   UPGRADE ERROR COUNT   AGE
    kafka   ClusterReconciling   0                                               0                     5s
    kafka   ClusterReconciling   0                                               0                     7s
    kafka   ClusterReconciling   0                                               0                     8s
    kafka   ClusterReconciling   0                                               0                     9s
    kafka   ClusterReconciling   0                                               0                     2m17s
    kafka   ClusterReconciling   0                                               0                     3m11s
    kafka   ClusterReconciling   0                                               0                     3m27s
    kafka   ClusterReconciling   0                                               0                     3m29s
    kafka   ClusterReconciling   0                                               0                     3m31s
    kafka   ClusterReconciling   0                                               0                     3m32s
    kafka   ClusterReconciling   0                                               0                     3m32s
    kafka   ClusterRunning       0                                               0                     3m32s
    kafka   ClusterReconciling   0                                               0                     3m32s
    kafka   ClusterRunning       0                                               0                     3m34s
    kafka   ClusterReconciling   0                                               0                     4m23s
    kafka   ClusterRunning       0                                               0                     4m25s
    kafka   ClusterReconciling   0                                               0                     4m25s
    kafka   ClusterRunning       0                                               0                     4m27s
    kafka   ClusterRunning       0                                               0                     4m37s
    kafka   ClusterReconciling   0                                               0                     4m37s
    kafka   ClusterRunning       0                                               0                     4m39s
    ```

    ```bash
    kubectl get pods -n kafka
    ```

    Expected output:

    ```bash
    kafka-0-9brj4                              1/1     Running   0          94s
    kafka-1-c2spf                              1/1     Running   0          93s
    kafka-2-p6sg2                              1/1     Running   0          92s
    kafka-cruisecontrol-776f49fdbb-rjhp8       1/1     Running   0          51s
    kafka-operator-operator-7d47f65d86-2mx6b   1/1     Running   0          13m
    ```

1. If prometheus-operator is deployed, create a Prometheus instance and corresponding ServiceMonitors for Koperator.

    ```bash
    kubectl create \
    -n kafka \
    -f https://raw.githubusercontent.com/adobe/koperator/v{{< param "latest_version" >}}/config/samples/kafkacluster-prometheus.yaml
    ```

    Expected output:

    ```bash
    clusterrole.rbac.authorization.k8s.io/prometheus created
    clusterrolebinding.rbac.authorization.k8s.io/prometheus created
    prometheus.monitoring.coreos.com/kafka-prometheus created
    prometheusrule.monitoring.coreos.com/kafka-alerts created
    serviceaccount/prometheus created
    servicemonitor.monitoring.coreos.com/cruisecontrol-servicemonitor created
    servicemonitor.monitoring.coreos.com/kafka-servicemonitor created
    ```

1. Wait and verify that the Kafka cluster Prometheus instance has been deployed and is in running state.

    ```bash
    kubectl get pods -n kafka
    ```

    Expected output:

    ```bash
    NAME                                      READY   STATUS    RESTARTS   AGE
    kafka-0-nvx8c                             1/1     Running   0          16m
    kafka-1-swps9                             1/1     Running   0          15m
    kafka-2-lppzr                             1/1     Running   0          15m
    kafka-cruisecontrol-fb659b84b-7cwpn       1/1     Running   0          15m
    kafka-operator-operator-8bb75c7fb-7w4lh   1/1     Running   0          17m
    prometheus-kafka-prometheus-0             2/2     Running   0          16m
    ```

## Test your deployment {#test-your-deployment}

- For a simple test, see [Test provisioned Kafka Cluster](../test/).
- For a more in-depth view at using SSL and the `KafkaUser` CRD, see [Securing Kafka With SSL](../ssl/).
- To create topics via with the `KafkaTopic` CRD, see [Provisioning Kafka Topics](../topics/).
