---
title: Broker autoscaling and alert actions
shorttitle: Autoscaling
weight: 610
---

Koperator can change a KafkaCluster in response to a Prometheus alert.
Prometheus evaluates the rule, delivers the alert to Koperator's action receiver,
and Koperator updates the desired resources. Reconciliation and
[Cruise Control]({{< relref "/docs/cruisecontroloperation.md" >}})
perform the broker and replica changes.

An alert activates an action through its `command` annotation. There is no
separate per-cluster autoscaling enable flag. The Helm setting
`alertManager.enable` controls the receiver and defaults to `true`.

Do not apply the upstream
[monitoring sample](https://github.com/adobe/koperator/blob/{{< param "latest_version" >}}/config/samples/kafkacluster-prometheus.yaml)
without reviewing its actions. It contains `upScale`, `downScale`, and
`resizePvc` commands and routes Prometheus directly to Koperator. Its thresholds
are examples, not capacity recommendations. The diagnostic rules in the
[tutorial]({{< relref "/docs/e2e-tutorial/kafka-deployment.md" >}})
do not contain action commands.

## Prepare a policy

Keep human notification rules separate from action rules. Before enabling
broker actions:

1. Measure CPU, memory, disk, network, request latency, replication health, and
   partition placement under representative load.
2. Make sure that Cruise Control is healthy and that its goals redistribute
   replicas usefully after a broker joins.
3. Before scale-in, make sure that the remaining data brokers preserve
   replication factor, minimum ISR, rack placement, and workload capacity.
4. Define a stabilization interval that prevents opposing actions after a
   broker change.
5. Test the rules and delivery path in a disposable cluster, including missing
   metrics, broker startup, uneven load, and overlapping alerts.

Koperator has no timed cooldown. An alert's `for` duration measures how long its
expression remains true, not the time since the last action. Enforce
stabilization in the policy or an external coordinator. Keep scale-in manually
approved until that control is in place.

## Set broker-count limits

Add positive limits to the existing KafkaCluster manifest:

```yaml
spec:
  alertManagerConfig:
    downScaleLimit: 3
    upScaleLimit: 4
```

These sample limits allow three to four entries in `spec.brokers`. The count
includes dedicated KRaft controllers. For three controllers and three to four
data brokers, use limits of six and seven instead.

Scale-in is skipped at or below `downScaleLimit`. Scale-out is skipped at or
above `upScaleLimit`. Omitted or non-positive limits do not provide an effective
bound. The limits apply to alerts, not manual edits, and do not establish
replication or capacity safety.

## Define an action alert

Broker action alerts need `namespace` and `kafka_cr` labels and a `command`
annotation. The following rule shows their shape:

```yaml
alert: KafkaScaleOutExample
expr: max by (namespace, kafka_cr) (kafka_server_replicamanager_partitioncount) > 100
for: 5m
labels:
  severity: warning
annotations:
  command: upScale
  brokerConfigGroup: default
```

Do not install this rule unchanged. The threshold of 100 partitions is an
example, not a validated capacity limit. Replace its expression with your tested
policy. The expression retains the cluster and namespace labels from the metrics.

The named `brokerConfigGroup` must exist. In KRaft mode, select a group with
`processRoles: [broker]`, not a controller-only group. If the group does not
exist, the receiver uses annotations such as `image`, `mountPath`, `diskSize`,
`storageClass`, and `brokerAnnotations` to construct the new broker.

The supported commands are:

| Command | Action |
| --- | --- |
| `upScale` | Add a broker. |
| `downScale` | Remove a broker through the desired broker list. |
| `addPvc` | Add storage to a broker. |
| `resizePvc` | Increase an existing PVC's requested size. |

Storage actions need their own labels and annotations. See the
[receiver validators](https://github.com/adobe/koperator/tree/{{< param "latest_version" >}}/internal/alertmanager/currentalert)
before defining them.

## Route alerts to the receiver

Koperator {{< param "latest_version" >}} accepts direct Prometheus delivery and
standard Alertmanager webhooks. For direct delivery,
merge this fragment into the Prometheus custom resource that selects your
action rules:

```yaml
spec:
  alerting:
    alertmanagers:
      - namespace: kafka
        name: kafka-operator-alertmanager
        port: http-alerts
```

This is Koperator's receiver Service, not a separate Alertmanager deployment.
With the default Helm release name, it listens on port 9001. If you change the
release name, namespace, or `alertManager.port`, use the resulting Service.
`alertManager.port` changes only the port of the Service. The operator always
listens on port 9001.
Keep the route for your human-notification Alertmanager when adding this route.
The receiver ignores alerts without a supported `command` annotation.

Allow Prometheus to reach the Service through your network policies. Keep the
receiver private because a supported action can change the KafkaCluster.

To test reachability without triggering an action, port-forward the Service:

```bash
kubectl port-forward -n kafka svc/kafka-operator-alertmanager 9001:9001
```

In another terminal, send an empty alert array:

```bash
curl --fail-with-body -i -H 'Content-Type: application/json' \
  --data '[]' http://127.0.0.1:9001/
```

The expected response is HTTP 202. This tests the receiver, not the rule
expression, scaling policy, or Cruise Control.

## Alertmanager delivery

The receiver also accepts the standard Alertmanager webhook object with an
`alerts` array. Configure its webhook URL as
`http://kafka-operator-alertmanager.kafka.svc:9001/`, adapting the release name
and namespace to your deployment. Route only separately approved action alerts
to this receiver. Keep notification alerts on their existing routes.

## Scale-in selection

Without a `brokerId` label, the receiver selects a desired data broker with the
fewest reported replicas and excludes controller-only nodes in KRaft mode.
An explicit `brokerId` selects that broker instead; make sure it is a data
broker that is safe to remove. Broker actions are skipped while a broker has
a pending or running Cruise Control task. `downScale` is also skipped while the
cluster is
[`ClusterDegraded`]({{< relref "/docs/operations.md#cluster-health" >}}).
The other actions still run in that state. These checks do not replace the
capacity and replication checks in your scaling policy.
