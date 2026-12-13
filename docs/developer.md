# Developer Guide

## How to run Koperator in your cluster with your changes

Koperator (formerly called Banzai Cloud Kafka Operator) is built on the [kubebuilder](https://github.com/kubernetes-sigs/kubebuilder) project.

To build the operator and run tests:

1. Run `make`

If you make changes and would like to try your own version, create your own image:

1. `make docker-build IMG={YOUR_USERNAME}/kafka-operator:v0.0.1`
2. `make docker-push IMG={YOUR_USERNAME}/kafka-operator:v0.0.1`
3. `make deploy IMG={YOUR_USERNAME}/kafka-operator:v0.0.1`

Watch the operator's logs with:

`kubectl logs -f -n kafka kafka-operator-controller-manager-0 -c manager`

Alternatively, run the operator on your machine:

1. `export $KUBECONFIG`
2. `make install`
3. `make run`

Create CR and let the operator set up Apache Kafka in your cluster (you can change the `spec` of `Kafka` for your needs in the yaml file):

> Remember you need Zookeeper server to run Apache Kafka

`kubectl create -n kafka -f config/samples/simplekafkacluster.yaml`

## Deleting Kafka clusters

When you delete a KRaft cluster, Koperator removes the `KafkaTopic` and `KafkaUser` objects without deleting topics or ACLs in Kafka.

For a ZooKeeper cluster, use background cascading deletion. Koperator deletes managed topics through Kafka. It verifies removal with a validate-only create request because a deleting topic can disappear from broker listings early. This request requires Kafka topic creation permission and does not create a topic.

Koperator then removes ACLs for `KafkaUser` grants before it removes broker credentials. It reads existing user certificates when it needs a principal, the identity named in an ACL. If Kafka is unavailable or cleanup cannot finish, Koperator retries and leaves teardown pending.

If a user certificate is missing or invalid, Koperator logs that it cannot recover the principal and finishes user deletion without removing Kafka ACLs. Check for remaining ACLs and remove them manually when you know the principal. API read failures still cause retries.

When users share a principal, Koperator keeps bindings that other live `KafkaUser` objects still declare in its watched namespaces. This includes consumer-group permissions shared by grants for different topics.

On a live cluster, deleting a managed `KafkaTopic` or `KafkaUser` still removes its managed topics or ACLs through Kafka. Koperator does not provision new user certificates during cluster deletion.

## Deleting split-role KRaft clusters

Use the default background cascading deletion. This keeps the KRaft controllers, their Services, and credentials available while broker-only Pods shut down. Koperator requests normal deletion for the broker Pods after the Kubernetes `KafkaTopic` objects are gone. It starts user and certificate cleanup after the brokers exit or their wait expires.

If a broker does not report an exit by its Pod deletion deadline plus 30 seconds, Koperator logs `BrokerShutdownWaitExpired` and stops waiting for that Pod. It does not force-delete the Pod. Check the Pod and node to confirm what happened.

Broker-first ordering requires permission to read the cluster-scoped `Namespace` resource. If the operator lacks that permission, it logs `Broker-first shutdown unavailable` and skips broker-first ordering. Foreground, orphan, and namespace deletion do not provide broker-first ordering. Combined-role and unknown-role Pods do not have an ordering guarantee.

## Limitations on minikube

Minikube does not have a load balancer implementation, thus our envoy service will not get an external IP and the operator will get stuck at this point.

A possible solution to overcome this problem is to use https://github.com/elsonrodriguez/minikube-lb-patch. The operator will be able to proceed if you run the following command:
```go
kubectl run minikube-lb-patch --replicas=1 --image=elsonrodriguez/minikube-lb-patch:0.1 --namespace=kube-system
``` 
