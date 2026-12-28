---
title: Benchmarking Kafka
weight: 900
---

This page shows how to set up a Kafka cluster for a performance test, and how to run the test.

## GKE

1. Create a test cluster with 3 nodes for ZooKeeper, 3 for Kafka, 1 control plane node, and 2 nodes for clients.

    Once your cluster is up and running you can set up the Kubernetes infrastructure.

1. Create a StorageClass which enables high performance disk requests.

    ```bash
    kubectl create -f - <<EOF
    apiVersion: storage.k8s.io/v1
    kind: StorageClass
    metadata:
      name: fast-ssd
    provisioner: pd.csi.storage.gke.io
    parameters:
      type: pd-ssd
    volumeBindingMode: WaitForFirstConsumer
    EOF
    ```

## EKS

1. Create a test cluster with 3 nodes for ZooKeeper, 3 for Kafka, 1 control plane node, and 2 nodes for clients.

    {{< include-headless "warning-ebs-csi-driver.md" >}}

    Once your cluster is up and running you can set up the Kubernetes infrastructure.

1. Create a StorageClass which enables high performance disk requests.

    ```bash
    kubectl create -f - <<EOF
    apiVersion: storage.k8s.io/v1
    kind: StorageClass
    metadata:
      name: fast-ssd
    provisioner: ebs.csi.aws.com
    parameters:
      type: io1
      iopsPerGB: "50"
      csi.storage.k8s.io/fstype: ext4
    volumeBindingMode: WaitForFirstConsumer
    EOF
    ```

## Install other required components

1. Create a ZooKeeper cluster with 3 replicas using the ZooKeeper operator.

    ```bash
    helm install zookeeper-operator \
    oci://ghcr.io/adobe/helm-charts/zookeeper-operator \
    --version 0.2.15-adobe-20261118 \
    --namespace=zookeeper \
    --create-namespace
    kubectl create -f - <<EOF
    apiVersion: zookeeper.pravega.io/v1beta1
    kind: ZookeeperCluster
    metadata:
      name: zookeeper-server
      namespace: zookeeper
    spec:
      replicas: 3
    EOF
    ```

1. Install the Koperator CustomResourceDefinition resources (adjust the version number to the Koperator release you want to install) and the corresponding version of Koperator, the Operator for managing Apache Kafka on Kubernetes.

    ```bash
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_cruisecontroloperations.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkaclusters.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkatopics.yaml
    kubectl apply --server-side --force-conflicts -f https://raw.githubusercontent.com/adobe/koperator/{{< param "latest_version" >}}/config/base/crds/kafka.banzaicloud.io_kafkausers.yaml
    ```

    OCI registries have no floating "latest" tag, so `--version` is required:

    ```bash
    helm install kafka-operator \
    oci://ghcr.io/adobe/helm-charts/kafka-operator \
    --namespace=kafka \
    --create-namespace \
    --version {{< param "latest_version" >}} \
    --skip-crds
    ```

1. Create a Kafka cluster with 3 brokers. Download the [simple sample](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/simplekafkacluster.yaml), and change these fields for the test:

    ```yaml
    spec:
      oneBrokerPerNode: true
      brokerConfigGroups:
        default:
          config: |
            num.io.threads=16
            num.network.threads=6
          kafkaHeapOpts: "-Xmx10G -Xms10G"
          resourceRequirements:
            limits:
              memory: "16Gi"
              cpu: "7500m"
            requests:
              memory: "12Gi"
              cpu: "4000m"
          storageConfigs:
            - mountPath: "/kafka-logs"
              pvcSpec:
                accessModes:
                  - ReadWriteOnce
                storageClassName: fast-ssd
                resources:
                  requests:
                    storage: 1000Gi
    ```

    Then create the cluster with `kubectl create -n kafka -f simplekafkacluster.yaml`. To run the brokers in different zones, see {{% xref "/docs/rackawareness/index.md" %}}.

## Run the test

1. Create a topic:

    ```bash
    kubectl -n kafka run kafka-topics -it --rm --restart=Never \
      --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
      -- /opt/kafka/bin/kafka-topics.sh --bootstrap-server kafka-all-broker:29092 \
      --create --topic perftest --partitions 3 --replication-factor 3
    ```

1. Send messages with the performance test tool of Kafka:

    ```bash
    kubectl -n kafka run perf-producer -it --rm --restart=Never \
      --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
      -- /opt/kafka/bin/kafka-producer-perf-test.sh \
      --producer-props bootstrap.servers=kafka-all-broker:29092 acks=all \
      --topic perftest --record-size 512 --throughput -1 --num-records 50000000
    ```

    The tool shows the throughput and the latency. For more load, run several pods with different names at the same time.

The commands use `kafka-all-broker`, because the sample sets `headlessServiceEnabled: false`. If it is `true` in your cluster, use `kafka-headless`. To watch the test, see {{% xref "/docs/monitoring/_index.md" %}}.
