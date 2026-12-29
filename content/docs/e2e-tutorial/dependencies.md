---
title: Dependencies Installation
weight: 30
---

Before installing the Koperator, we need to set up several dependencies that are required for a complete Kafka deployment. This section covers the installation of cert-manager, ZooKeeper operator, and Prometheus operator.

## Overview

The dependencies we'll install are:

1. **cert-manager**: Manages TLS certificates for secure communication
2. **ZooKeeper Operator**: Manages ZooKeeper clusters (required for traditional Kafka deployments)
3. **Prometheus Operator**: Provides monitoring and alerting capabilities

## 1. Install cert-manager

cert-manager creates the certificates if you use TLS. The cluster in this tutorial uses plaintext listeners, so you can skip this step here.

### Install cert-manager CRDs

First, install the Custom Resource Definitions:

```bash
# Install cert-manager CRDs
kubectl apply --server-side -f https://github.com/cert-manager/cert-manager/releases/download/v1.22.0/cert-manager.crds.yaml
```

**Expected output:**
```
customresourcedefinition.apiextensions.k8s.io/certificaterequests.cert-manager.io serverside-applied
customresourcedefinition.apiextensions.k8s.io/certificates.cert-manager.io serverside-applied
customresourcedefinition.apiextensions.k8s.io/challenges.acme.cert-manager.io serverside-applied
customresourcedefinition.apiextensions.k8s.io/clusterissuers.cert-manager.io serverside-applied
customresourcedefinition.apiextensions.k8s.io/issuers.cert-manager.io serverside-applied
customresourcedefinition.apiextensions.k8s.io/orders.acme.cert-manager.io serverside-applied
```

### Create cert-manager Namespace

```bash
# Create namespace for cert-manager
kubectl create namespace cert-manager
```

### Install cert-manager using Helm

```bash
# Add cert-manager Helm repository
helm repo add cert-manager https://charts.jetstack.io
helm repo update

# Install cert-manager
helm install cert-manager cert-manager/cert-manager \
  --namespace cert-manager \
  --version v1.22.0

# Wait for cert-manager to be ready
kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=300s
```

### Verify cert-manager Installation

```bash
# Check cert-manager pods
kubectl get pods -n cert-manager

# Check cert-manager services
kubectl get svc -n cert-manager

# Verify cert-manager is working
kubectl get certificates -A
```

**Expected output:**
```
NAME                                       READY   STATUS    RESTARTS   AGE
cert-manager-cainjector-7d55bf8f78-xyz123   1/1     Running   0          2m
cert-manager-webhook-97f8b47bc-abc456       1/1     Running   0          2m
cert-manager-7dd5854bb4-def789              1/1     Running   0          2m
```

## 2. Install ZooKeeper Operator

The ZooKeeper operator manages ZooKeeper clusters required by Kafka.

### Install ZooKeeper Operator using Helm

```bash
helm install zookeeper-operator \
  oci://ghcr.io/adobe/helm-charts/zookeeper-operator \
  --version 0.2.15-adobe-20261228 \
  --namespace=zookeeper \
  --create-namespace

# Wait for operator to be ready
kubectl wait --for=condition=Available deployment --all -n zookeeper --timeout=300s
```

### Deploy ZooKeeper Cluster

Create a 3-node ZooKeeper cluster:

```bash
# Create ZooKeeper cluster
kubectl create --namespace zookeeper -f - <<EOF
apiVersion: zookeeper.pravega.io/v1beta1
kind: ZookeeperCluster
metadata:
  name: zk
  namespace: zookeeper
spec:
  replicas: 3
  image:
    repository: ghcr.io/adobe/zookeeper-operator/zookeeper
    tag: 3.9.7-0.2.15-adobe-20261228
  config:
    initLimit: 10
    tickTime: 2000
    syncLimit: 5
  probes:
    livenessProbe:
      initialDelaySeconds: 41
  persistence:
    reclaimPolicy: Delete
    spec:
      accessModes:
      - ReadWriteOnce
      resources:
        requests:
          storage: 1Gi
EOF
```

### Verify ZooKeeper Installation

```bash
# Check ZooKeeper cluster status
kubectl get zookeepercluster -n zookeeper -o wide

# Watch ZooKeeper cluster creation
kubectl get pods -n zookeeper -w
# Press Ctrl+C to stop watching when all pods are running

# Check ZooKeeper services
kubectl get svc -n zookeeper

# Verify ZooKeeper cluster is ready
kubectl wait --for=condition=Ready pod --all -n zookeeper --timeout=600s
```

The `READY REPLICAS` column must show `3`.

## 3. Install Prometheus Operator

The Prometheus operator provides comprehensive monitoring for Kafka and ZooKeeper.

### Install Prometheus Stack using Helm

```bash
# Add Prometheus community Helm repository
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm repo update

# Install kube-prometheus-stack (includes Prometheus, Grafana, and AlertManager)
cd $TUTORIAL_DIR/k8s-kafka-the-hard-way
helm install monitoring \
  --namespace=default \
  prometheus-community/kube-prometheus-stack \
  --version 96.11.1 \
  -f monitoring-values.yaml

# Wait for monitoring stack to be ready
kubectl wait --for=condition=Available deployment --all -n default --timeout=600s
```

The file `monitoring-values.yaml` runs Grafana on `kafka-worker4`, and sends scaling alerts to Koperator. This tutorial creates no scaling alerts. To use them, see [Broker autoscaling]({{< relref "/docs/autoscale.md" >}}).

### Verify Prometheus Installation

```bash
# Check monitoring pods
kubectl get pods -l release=monitoring

# Check monitoring services
kubectl get svc -l release=monitoring

# Check Prometheus targets (optional)
kubectl get prometheus -o wide
```

**Expected output:**
```
NAME                                                   READY   STATUS    RESTARTS   AGE
monitoring-kube-prometheus-prometheus-node-exporter-*  1/1     Running   0          3m
monitoring-kube-state-metrics-*                       1/1     Running   0          3m
monitoring-prometheus-operator-*                      1/1     Running   0          3m
monitoring-grafana-*                                  3/3     Running   0          3m
```

## Access Monitoring Dashboards

### Get Grafana Admin Password

```bash
# Get Grafana admin password
kubectl get secret --namespace default monitoring-grafana \
  -o jsonpath="{.data.admin-password}" | base64 --decode
echo ""
```

### Set Up Port Forwarding (Optional)

You can access the monitoring dashboards using port forwarding:

```bash
# Prometheus (in a separate terminal)
kubectl --namespace default port-forward svc/monitoring-kube-prometheus-prometheus 9090 &

# Grafana (in a separate terminal)
kubectl --namespace default port-forward svc/monitoring-grafana 3000:80 &

# AlertManager (in a separate terminal)
kubectl --namespace default port-forward svc/monitoring-kube-prometheus-alertmanager 9093 &
```

Access the dashboards at:
- **Prometheus**: http://localhost:9090
- **Grafana**: http://localhost:3000 (admin/[password from above])
- **AlertManager**: http://localhost:9093

## Verification Summary

Verify all dependencies are properly installed:

```bash
echo "=== cert-manager ==="
kubectl get pods -n cert-manager

echo -e "\n=== ZooKeeper ==="
kubectl get pods -n zookeeper
kubectl get zookeepercluster -n zookeeper

echo -e "\n=== Monitoring ==="
kubectl get pods -l release=monitoring

echo -e "\n=== All Namespaces ==="
kubectl get namespaces
```

## Troubleshooting

### cert-manager Issues

```bash
# Check cert-manager logs
kubectl logs -n cert-manager deployment/cert-manager

# Check webhook connectivity
kubectl get validatingwebhookconfigurations
```

### ZooKeeper Issues

```bash
# Check ZooKeeper operator logs
kubectl logs -n zookeeper deployment/zookeeper-operator

# Check ZooKeeper cluster events
kubectl describe zookeepercluster zk -n zookeeper
```

### Prometheus Issues

```bash
# Check Prometheus operator logs
kubectl logs -l app.kubernetes.io/name=prometheus-operator

# Check Prometheus configuration
kubectl get prometheus -o yaml
```

## Next Steps

With all dependencies successfully installed, you can now proceed to install the Koperator itself. Continue to the [Koperator Installation]({{< relref "koperator-install.md" >}}) section.

---

> **Note**: The monitoring stack will start collecting metrics immediately. You can explore the Grafana dashboards to see cluster metrics even before deploying Kafka.
