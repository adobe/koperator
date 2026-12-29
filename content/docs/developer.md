---
title: Developer Guide
weight: 1000
---



## Contributing

If you find this project useful here's how you can help:

- Send a pull request with your new features and bug fixes
- Help new users with issues they may encounter
- Support the development of this project and [star this repo](https://github.com/adobe/koperator/)!

When you are opening a PR to Koperator the first time we will require you to sign a standard CLA.

## How to run Koperator in your cluster with your changes

Koperator is built on the [kubebuilder](https://github.com/kubernetes-sigs/kubebuilder) project.

To build the operator and run the tests, run `make`. For the other test commands, see [Testing Koperator](https://github.com/adobe/koperator/blob/main/docs/test.md).

If you make changes and would like to try your own version, create your own image:

1. `make docker-build IMG={YOUR_USERNAME}/kafka-operator:v0.0.1`
2. `make docker-push IMG={YOUR_USERNAME}/kafka-operator:v0.0.1`
3. `make deploy IMG={YOUR_USERNAME}/kafka-operator:v0.0.1`

Watch the operator's logs with:

`kubectl logs -f -n kafka -l control-plane=controller-manager -c manager`

Alternatively, run the operator on your machine:

1. Set `KUBECONFIG` to the file of your test cluster, for example `export KUBECONFIG=~/.kube/config`.
2. `make install`
3. `make run-dev`. It runs the operator without webhooks, and needs `jq`.

Create a `KafkaCluster` resource, and let the operator set up Kafka in your cluster. The KRaft sample needs no ZooKeeper:

`kubectl create -n kafka -f config/samples/kraft/simplekafkacluster_kraft.yaml`

## Limitations on minikube {#limitations-on-minikube}

By default, a `Service` of the type `LoadBalancer` gets no external IP address on minikube, so the operator waits for it when your cluster has an external listener. To give it an address, run [`minikube tunnel`](https://minikube.sigs.k8s.io/docs/handbook/accessing/#loadbalancer-access) in another terminal.
