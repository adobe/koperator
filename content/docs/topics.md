---
title: Provisioning Kafka Topics
shorttitle: Kafka topics
weight: 280
---

## Create topic

You can create Kafka topics either:

- directly against the cluster with command line utilities, or
- via the `KafkaTopic` CRD.

Below is an example `KafkaTopic` CR you can apply with kubectl.

{{< include-code "create-topic.sample" "yaml" >}}

For a full list of configuration options, see the [official Kafka documentation](https://kafka.apache.org/documentation/#topicconfigs).

### Topics in another namespace {#cluster-ref-namespace}

`spec.clusterRef.namespace` names the namespace of the `KafkaCluster`. If it is empty, the operator looks for the cluster in the namespace of the `KafkaTopic`. A `KafkaTopic` can refer to a cluster in any namespace that the operator watches, and can create, change, and delete topics there.

{{< warning >}}The operator does not check whether the owner of the `KafkaTopic` may change that cluster. All namespaces that one operator watches must trust each other. If they do not, install one operator for each owner, and let each one watch only the namespaces of its owner.{{< /warning >}}

### Topics that already exist in Kafka {#existing-topics}

By default, a `KafkaTopic` whose `spec.name` already exists in Kafka takes over that topic: the operator overwrites its configuration, and deleting the `KafkaTopic` deletes the topic and its data.

To prevent this by mistake, install the chart with `webhook.enabled=true`, which needs a cluster admin. The webhook then rejects such a `KafkaTopic`. To take over a topic on purpose, add the annotation `managedBy: koperator` to the `KafkaTopic`, and use the partition count, replication factor, and configuration that the topic has in Kafka.

## Update topic

If you want to update the configuration of the topic after it's been created, you can either:

- edit the manifest and run `kubectl apply` again, or 
- run `kubectl edit -n kafka kafkatopic my-topic` and then update the configuration in the editor that gets spawned.

You can increase the partition count for a topic the same way, or by running the following one-liner using `patch`:

```shell
kubectl patch -n kafka kafkatopic my-topic --patch '{"spec": {"partitions": 5}}' --type=merge

kafkatopic.kafka.banzaicloud.io/my-topic patched
```

Kafka cannot reduce the number of partitions, and the operator does not change the replication factor of a topic.

> Note: The operator does not watch the topics in Kafka. If you delete a topic with Kafka tools, the operator does not create it again. If you change its configuration with Kafka tools, the operator overwrites the change the next time it processes the `KafkaTopic`.

## Delete topic

When you delete a `KafkaTopic`, the operator deletes the topic and its data in Kafka. When you delete the whole cluster, this depends on the mode of the cluster: see [Delete a cluster]({{< relref "/docs/operations.md#delete-a-cluster" >}}).
