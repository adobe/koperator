---
title: Disaster Recovery Scenarios
weight: 70
---

In this section, you'll test various failure scenarios to understand how the Koperator handles disasters and recovers from failures. The commands use the `kafka` namespace that you set in the previous section.

## Overview

We'll test the following disaster scenarios:

1. **Broker JVM crash** - Process failure within a pod
2. **Broker pod deletion** - Kubernetes pod failure
3. **Node failure simulation** - Worker node unavailability
4. **Persistent volume validation** - Data persistence across failures
5. **Network partition simulation** - Connectivity issues
6. **ZooKeeper failure** - Dependency service failure

## Prerequisites

Before starting disaster recovery tests, ensure you have:

```bash
# Verify cluster is healthy
kubectl get kafkacluster kafka -n kafka
kubectl get pods -n kafka -l app=kafka

# Create a test topic
kubectl run kafka-create-dr --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic disaster-recovery-test \
  --create --partitions 3 --replication-factor 3

# Write data to it
kubectl run kafka-producer-dr --rm -i \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-console-producer.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic disaster-recovery-test <<EOF
message-1-before-disaster
message-2-before-disaster
message-3-before-disaster
EOF
```

## 1. Initial State Documentation

### Record Current State

Document the initial state before testing disasters:

```bash
echo "=== Initial Kafka Cluster State ==="

# Get broker pods
echo "Kafka Broker Pods:"
kubectl get pods -l app=kafka -n kafka -o wide

# Get persistent volumes
echo -e "\nPersistent Volumes:"
kubectl get pv | grep kafka

# Get persistent volume claims
echo -e "\nPersistent Volume Claims:"
kubectl get pvc -n kafka | grep kafka

# Get broker services
echo -e "\nKafka Services:"
kubectl get svc -n kafka | grep kafka

# Save state to file for comparison
kubectl get pods -l app=kafka -n kafka -o yaml > /tmp/kafka-pods-initial.yaml
kubectl get pvc -n kafka -o yaml > /tmp/kafka-pvc-initial.yaml
```

**Expected output:**
```
Kafka Broker Pods:
NAME               READY   STATUS    RESTARTS   AGE   IP           NODE
kafka-101-x7k2p    1/1     Running   0          30m   10.244.1.5   kafka-worker
kafka-102-x7k2p    1/1     Running   0          30m   10.244.2.5   kafka-worker2
kafka-201-x7k2p    1/1     Running   0          30m   10.244.3.5   kafka-worker3
kafka-202-x7k2p    1/1     Running   0          30m   10.244.4.5   kafka-worker4
kafka-301-x7k2p    1/1     Running   0          30m   10.244.5.5   kafka-worker5
kafka-302-x7k2p    1/1     Running   0          30m   10.244.6.5   kafka-worker6
```

## 2. Broker JVM Crash Test

### Simulate JVM Crash

Kill the Java process inside a broker pod:

```bash
# Get a broker pod name
BROKER_POD=$(kubectl get pods -n kafka -l app=kafka -o jsonpath='{.items[0].metadata.name}')
echo "Testing JVM crash on pod: $BROKER_POD"

# Kill the Java process
kubectl exec -n kafka $BROKER_POD -c kafka -- bash -c 'kill -s KILL $(pidof java)'

# The operator deletes the failed pod and creates a new one
kubectl get pods -n kafka -l app=kafka -w
# Press Ctrl+C when the new pod runs
```

### Verify Recovery

```bash
# The pod of the broker has a new name
kubectl get pods -n kafka -l app=kafka

# The new pod uses the same PVC
kubectl get pods -n kafka -l app=kafka \
  -o custom-columns='POD:.metadata.name,PVC:.spec.volumes[*].persistentVolumeClaim.claimName'

# Test data persistence
kubectl run kafka-consumer-dr --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-console-consumer.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic disaster-recovery-test \
  --from-beginning \
  --timeout-ms 10000
```

**Expected result**: The operator replaces the pod, the new pod uses the same PVC, and the data is still there.

## 3. Broker Pod Deletion Test

### Delete a Broker Pod

```bash
# Get another broker pod
BROKER_POD_2=$(kubectl get pods -n kafka -l app=kafka -o jsonpath='{.items[1].metadata.name}')
echo "Testing pod deletion on: $BROKER_POD_2"

# Record the broker ID and the PVC
BROKER_ID=$(kubectl get pod -n kafka $BROKER_POD_2 -o jsonpath='{.metadata.labels.brokerId}')
kubectl get pod -n kafka $BROKER_POD_2 -o jsonpath='{.spec.volumes[*].persistentVolumeClaim.claimName}{"\n"}'

# Delete the pod
kubectl delete pod -n kafka $BROKER_POD_2

# Monitor recreation
kubectl get pods -n kafka -l app=kafka -w
# Press Ctrl+C after new pod is running
```

### Verify Pod Recreation

```bash
# Check new pod is running
kubectl get pods -n kafka -l app=kafka

# The new pod must use the same PVC
kubectl get pods -n kafka -l app=kafka,brokerId=$BROKER_ID \
  -o jsonpath='{.items[0].spec.volumes[*].persistentVolumeClaim.claimName}{"\n"}'

# Test cluster functionality
kubectl run kafka-test-after-deletion --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --list
```

**Expected result**: The operator creates a new pod with the same PVC, and the cluster works.

The smoke test can do the same check for you. It deletes the pod of one broker, and then checks the storage, the replicas, and the records:

```bash
cd $TUTORIAL_DIR/k8s-kafka-the-hard-way
python3 -B tests/smoke_kafka.py --replace-broker
```

## 4. Node Failure Simulation

### Cordon and Drain a Node

```bash
# Get a worker node with Kafka pods
NODE_WITH_KAFKA=$(kubectl get pods -n kafka -l app=kafka -o wide | grep kafka | head -1 | awk '{print $7}')
echo "Simulating failure on node: $NODE_WITH_KAFKA"

# Get pods on this node before cordoning
echo "Pods on node before cordoning:"
kubectl get pods -n kafka -l app=kafka -o wide | grep $NODE_WITH_KAFKA

# Cordon the node (prevent new pods)
kubectl cordon $NODE_WITH_KAFKA

# Drain the node (evict existing pods)
kubectl drain $NODE_WITH_KAFKA --ignore-daemonsets --delete-emptydir-data --force
```

### Look at the Broker

```bash
# The new pod of the broker stays Pending
kubectl get pods -n kafka -l app=kafka -o wide
```

In this tutorial, the new pod cannot start on another node. The storage of kind is local to a node, so the pod must run on the node of its PVC. With network storage and a free node in the same zone, the pod starts there. The other brokers continue to serve the data.

### Restore Node

```bash
# Uncordon the node
kubectl uncordon $NODE_WITH_KAFKA

# Verify node is ready
kubectl get nodes | grep $NODE_WITH_KAFKA
```

**Expected result**: The broker starts again on its node with the same PVC after you uncordon the node.

## 5. Persistent Volume Validation

### Detailed PVC Analysis

```bash
echo "=== Persistent Volume Analysis ==="

# List all Kafka PVCs
kubectl get pvc -n kafka | grep kafka

# Check PV reclaim policy
kubectl get pv | grep kafka | head -3

# Verify PVC-PV binding
for pvc in $(kubectl get pvc -n kafka -o jsonpath='{.items[*].metadata.name}' | grep kafka); do
  echo "PVC: $pvc"
  kubectl get pvc -n kafka $pvc -o jsonpath='{.spec.volumeName}'
  echo ""
done
```

### Test Data Persistence Across Multiple Failures

```bash
# Create a test topic
kubectl run kafka-create-persistence --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic persistence-test \
  --create --partitions 3 --replication-factor 3

# Write data to it
kubectl run kafka-persistence-test --rm -i \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-console-producer.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic persistence-test <<EOF
persistence-message-1
persistence-message-2
persistence-message-3
EOF

# Delete multiple broker pods simultaneously
kubectl delete pods -n kafka -l app=kafka

# Wait until the operator created the new pods and they are ready
sleep 60
kubectl wait --for=condition=Ready pod -l app=kafka -n kafka --timeout=300s

# Verify data survived
kubectl run kafka-persistence-verify --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-console-consumer.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic persistence-test \
  --from-beginning \
  --timeout-ms 10000
```

**Expected result**: The consumer shows all messages.

## 6. Network Partition Simulation

### Create Network Policy to Isolate Broker

```bash
# Create a network policy that isolates one broker
kubectl apply -n kafka -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: isolate-broker
  namespace: kafka
spec:
  podSelector:
    matchLabels:
      app: kafka
      brokerId: "101"
  policyTypes:
  - Ingress
  - Egress
  ingress: []
  egress: []
EOF
```

### Monitor Cluster Behavior

```bash
# Check cluster state during network partition
kubectl run kafka-network-test --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic persistence-test \
  --describe

# List the partitions that miss a replica
kubectl run kafka-under-replicated --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --describe --under-replicated-partitions
```

### Remove Network Partition

```bash
# Remove the network policy
kubectl delete networkpolicy isolate-broker -n kafka

# Verify cluster recovery
sleep 30
kubectl run kafka-recovery-test --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic persistence-test \
  --describe
```

**Expected result**: The replicas of broker 101 leave the ISR, the other brokers serve the partitions, and the ISR is complete again after you delete the policy.

## 7. ZooKeeper Failure Test

### Scale Down ZooKeeper

```bash
# Check current ZooKeeper state
kubectl get pods -n zookeeper

# Scale down ZooKeeper to 1 replica (simulating failure)
kubectl patch zookeepercluster zk -n zookeeper --type='merge' -p='{"spec":{"replicas":1}}'

# Monitor Kafka behavior
kubectl logs -n kafka -l app=kafka,brokerId=101 --tail=-1 | grep -i zookeeper | tail -10
```

### Test Kafka Functionality During ZK Degradation

```bash
# Try to create a topic (should fail or be delayed)
timeout 30 kubectl run kafka-zk-test --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic zk-failure-test \
  --create --partitions 3 --replication-factor 3 || echo "Topic creation failed as expected"

# Test existing topic access (should still work)
kubectl run kafka-existing-test --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-console-producer.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic persistence-test <<EOF
message-during-zk-failure
EOF
```

### Restore ZooKeeper

```bash
# Scale ZooKeeper back to 3 replicas
kubectl patch zookeepercluster zk -n zookeeper --type='merge' -p='{"spec":{"replicas":3}}'

# Wait for ZooKeeper recovery
kubectl wait --for=condition=Ready pod -l app=zk -n zookeeper --timeout=300s

# Verify Kafka functionality restored
kubectl run kafka-zk-recovery --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --topic zk-recovery-test \
  --create --partitions 3 --replication-factor 3
```

**Expected result**: Clients can still use the existing topics while ZooKeeper is degraded, and you can create topics again after ZooKeeper recovers.

## 8. Final Health Check

```bash
kubectl get kafkacluster kafka -n kafka
kubectl get pods -n kafka -l app=kafka
kubectl get pvc -n kafka
```

If a broker pod fails again and again, the operator waits longer before each new pod. See {{% xref "/docs/operations.md#failed-pods" %}}.

## 9. Cleanup

```bash
# Clean up test topics
kubectl run kafka-cleanup --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --delete --topic disaster-recovery-test

kubectl run kafka-cleanup-2 --rm -i --tty=true \
  --image=ghcr.io/adobe/koperator/kafka:2.13-3.9.2-jdk21.0.13.1 \
  --restart=Never \
  -- /opt/kafka/bin/kafka-topics.sh \
  --bootstrap-server kafka-headless:29092 \
  --delete --topic persistence-test

# Remove temporary files
rm -f /tmp/kafka-pods-initial.yaml /tmp/kafka-pvc-initial.yaml
```

## Next Steps

Continue to the [Troubleshooting]({{< relref "troubleshooting.md" >}}) section to learn about common issues and debugging techniques.
