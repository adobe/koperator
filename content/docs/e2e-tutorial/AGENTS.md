# Agent instructions for the e2e tutorial

Use these instructions to run the tutorial on a local kind cluster. They are not a page of the website.

## Source of truth

- The pages in this directory have the commands, versions, namespaces and service names. Run them in the order of [_index.md](_index.md).
- `files/` has the manifests, Helm values and tests. Use this checkout, and set `TUTORIAL_FILES` to its `files` directory instead of cloning again.
- The pages are Hugo sources. Replace `{{< param "latest_version" >}}` with `latest_version` from `config/_default/config.toml`.
- If the user asks for a local deployment, run it. Do not stop after you describe the commands. Continue until the checks in [Done means](#done-means) pass, or report what blocks you, with evidence.
- If the user asks only for a documentation change, do not start a cluster.
- Keep ZooKeeper. Kafka 4 and KRaft need a separate request.

## Safety

- Use only the kind cluster `kafka` with the context `kind-kafka`. Check that the context is this local cluster before each step.
- Set the context and the namespace on every `kubectl` command, and `--kube-context` on every `helm` command, also where the page does not.
- Use a separate kubeconfig for the session. Do not change the kubeconfig, the current context or the shell profile of the user.
- Look at the existing clusters, Helm releases and volumes first. Ask before you replace a cluster, delete data, install software with more privileges, or change the resources of Docker.
- Read each command before you run it. Example output and pod names are not commands.
- Remove the TTY flags of the Kafka client commands if you have no terminal.
- Wait with a time limit. Do not use an endless `-w`, and do not take a fixed `sleep` as proof that something is ready.
- Before you retry a step, look at the current state. Do not hide errors.
- Keep the cluster after the deployment. Delete it only when the user asks.

## Before the deployment

1. Read all pages and the manifests that they use.
2. Check `docker info`, `kind version`, `kubectl version --client`, `helm version`, and the versions of `jq`, `yq` and Python. `kubectl` must be within one minor version of the cluster.
3. Check that Docker has enough CPU, memory and disk for six brokers, three ZooKeeper servers, Cruise Control, KMinion and the monitoring stack. All kind nodes share the resources of Docker.
4. If resources are missing, report it. Ask before you reduce brokers, replicas, storage or resource requests.

Optional: load the images into kind before the deployment, for example when the registry is slow or limits downloads.

- Take the exact image versions from the manifests and from the charts, rendered with the values in `files/`. Include init containers, hooks and helper images.
- Load them with `kind load docker-image --name kafka <image>`. Each node keeps its own copy of an image, so check the free disk space first.
- `monitoring-values.yaml` runs Grafana only on `kafka-worker4`, so its image is needed only there: `--nodes kafka-worker4`.
- Check the result with `docker exec <node> crictl images`.

## Check each step

1. `cluster-setup.md`: seven nodes are `Ready`, and each of the three zones has two workers. Enforce the PVC sizes before anything creates a PVC, and run `files/tests/test_pvc_size_limit.sh kind-kafka`.
2. `dependencies.md`: the deployments of cert-manager and the ZooKeeper operator are available. ZooKeeper has three ready replicas and bound PVCs. Prometheus, Grafana and Alertmanager are ready.
3. `koperator-install.md`: the CRDs are established and the operator is ready before you create the `KafkaCluster`.
4. `kafka-deployment.md`: all six brokers and Cruise Control are ready. `kminion_exporter_up` is `1`. Grafana shows the three dashboards.
5. `testing.md`: run the smoke test below. Run the large performance tests only when the user asks.
6. `disaster-recovery.md` and `autoscaling.md`: run them only when the user asks. Run the smoke test before you create the scaling alerts, because they can remove brokers.

Bind port-forwards to the loopback address only. Write down their process IDs, and test each address with a request before you report it.

If you run a step again, use the healthy resources that exist instead of repeating `create` or `helm install`. Keep the values of an existing Helm release when you change it.

## Smoke test

Run `python3 -B tests/smoke_kafka.py` in `files/`. It creates its own topic with three partitions and three replicas, writes 100 records, reads them again, checks the lag in KMinion, and removes what it created.

Use `--replace-broker` only when the user asks, and only while the scaling alerts do not exist. It deletes one broker pod.

## Done means

- All nodes, ZooKeeper servers and brokers are healthy, all PVCs are `Bound`, and no required pod is `Pending`, `CrashLoopBackOff` or `ImagePullBackOff`.
- The smoke test passes, and no partition is offline or under-replicated.
- The Prometheus targets of Kafka, Cruise Control, ZooKeeper and KMinion are up. The targets of the controller manager, the scheduler, etcd and kube-proxy are always down in kind.
- The `Kafka Looking Glass` dashboard shows data of the cluster. An HTTP 200 from Grafana is not enough.

## If something fails

- Look at the events and logs of the pod, the logs of the operator, the status of the custom resource, the Helm status and the PVCs. [troubleshooting.md](troubleshooting.md) has the commands.
- If monitoring shows no data, check the labels, the namespace, the service ports and the metric names.
- If the tutorial itself is wrong, fix the page or the manifest with a small change. Do not change versions unless the user agrees.
- Do not remove health checks, turn off components or change the topology to make a step pass.

In the report, give the context, the deployed versions, the results of the checks, the addresses of the dashboards, the port-forward processes, and what is left to do. Say what you tested on the cluster and what you checked only offline. Explain how to read the Grafana password from its Secret, but do not copy it.

## Keep files together

| Change | Also change |
| --- | --- |
| File, namespace or resource name | All pages and `files/tests` |
| Kafka image | `simplekafkacluster.yaml`, `kafkacluster-prometheus-autoscale.yaml` and the client commands in the pages |
| Chart version | The CRD addresses in the same page |
| Metric or label | Both monitoring manifests, `kminion-values.yaml`, the scaling alerts, and the dashboards in `content/docs/monitoring/grafana-dashboards` |

Renovate updates the versions with the rules in `renovate.json` on `main`. After a change, build the site with `hugo --panicOnWarning` and run the offline tests in `files/tests`.
