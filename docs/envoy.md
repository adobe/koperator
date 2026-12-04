# Envoy ingress: connection logs and admin access

When `ingressController: envoy` is used, Koperator renders the Envoy bootstrap
(`envoy.yaml` in the `envoy-config-*` ConfigMap) with:

- per-connection access logs on every filter chain, **off by default** and
  switched on at runtime, without a restart;
- a catch-all filter chain for connections whose SNI matches no broker;
- a PROXY protocol listener filter;
- an admin API that is reachable on the admin port only through a gate.

None of this is configured through the `KafkaCluster` resource; it is always
rendered.

## Filter chains and log knobs

| Chain (`chain=` in the log) | Matches | Upstream | Knob |
|---|---|---|---|
| `broker_<id>` | SNI of that broker's hostname | `broker-<id>` | `access_log.broker_sni_sample_rate` |
| `anycast` | SNI of `hostnameOverride` | `all-brokers` | `access_log.broker_sni_sample_rate` |
| `unmatched_sni` | any other or missing SNI (TLS listeners only) | `unmatched-sni-blackhole`, closed with `flags=UH` | `access_log.unmatched_sni_sample_rate` |
| `listener_rejected` | closed before a chain was chosen, such as a malformed PROXY header (TLS listeners only) | none | `access_log.unmatched_sni_sample_rate` |

Each knob is a rate out of **10000**: `0` (the default) logs nothing, `100` logs
1% of lines and `10000` logs every line. Each line is sampled independently, so
below 100% a connection may be only partly logged.

A sampled connection logs a line when the upstream connects
(`type=TcpUpstreamConnected`), every 60s while open (`type=TcpPeriodic`) and when
it closes (`type=TcpConnectionEnd`). Lines go to the Envoy container's stdout:

```text
[2026-12-04T13:52:49.585Z] chain=broker_7 type=TcpConnectionEnd src=192.168.65.1:37813 peer=192.168.65.1:37813 local=172.18.0.3:29092 sni="kafka-7.test" bytes_recv=4 bytes_sent=4 duration=7 flags=- upstream_cluster=broker-7 upstream_host=172.18.0.2:9094 upstream_local=172.18.0.3:40012 upstream_attempts=1 upstream_failure="-"
[2026-12-04T13:53:46.919Z] chain=unmatched_sni type=TcpConnectionEnd src=192.168.65.1:56955 peer=192.168.65.1:56955 local=172.18.0.3:29092 sni="nope.test" bytes_recv=0 bytes_sent=0 duration=1 flags=UH upstream_cluster=unmatched-sni-blackhole upstream_host=- upstream_local=- upstream_attempts=0 upstream_failure="-"
```

- `src` is the client address. If a PROXY header is present it is the address
  the header carries, otherwise it equals `peer`.
- `peer` is always the address of the directly connected peer, for example the
  load balancer. Connections without a PROXY header are accepted, so unless the
  load balancer sends PROXY, `src` can be set by any client; trust `peer`.

## Changing the knobs

The admin port (`envoyConfig.adminPort`, default `8081`) accepts every `GET`
and `POST /runtime_modify` requests that set only the two keys above. Any other
request gets `403`. Values live in each pod's memory, so **set them on every
Envoy pod**: a request through the Service reaches only one pod.

```bash
NS=<kafka-namespace>
SELECTOR=app=envoyingress,kafka_cr=<kafka-cluster-name>

envoy_admin() {  # envoy_admin <query string>
  for pod in $(kubectl -n "$NS" get pods -l "$SELECTOR" -o name); do
    kubectl -n "$NS" port-forward "$pod" 18081:8081 >/dev/null &
    pf=$!
    sleep 2
    echo "$pod: $(curl -s -X POST "localhost:18081/runtime_modify?$1")"
    kill "$pf"
  done
}

# log 1% of broker/anycast lines and every unmatched-SNI line
envoy_admin 'access_log.broker_sni_sample_rate=100&access_log.unmatched_sni_sample_rate=10000'

# reset to the rendered default (0); an empty value removes the override
envoy_admin 'access_log.broker_sni_sample_rate=&access_log.unmatched_sni_sample_rate='
```

From inside the cluster you can also call `http://<envoy-pod-ip>:8081` directly.
Check the current values on a pod with `GET /runtime`:

```bash
curl -s localhost:18081/runtime
```

Read the lines with:

```bash
kubectl -n "$NS" logs -l "$SELECTOR" --prefix | grep ' chain='
```

Values are lost when an Envoy pod restarts, including the rolling restart
Koperator performs when the rendered config changes. A reconcile that does not
change the config leaves them untouched.

## Admin API access

Envoy's admin API listens on the abstract Unix socket `@koperator-envoy-admin`,
private to the pod's network namespace. The `admin_gate` listener on the admin
port forwards allowed requests to it, so Prometheus scraping
(`GET /stats/prometheus`), `GET /runtime` and the knobs work on the same port as
before.

Other endpoints, such as `/quitquitquit`, `/drain_listeners`, `/logging` and
`/healthcheck/fail`, are not reachable through the admin port. If one is
needed, reach the socket from a debug container in the pod, which shares its
network namespace:

```bash
kubectl -n "$NS" debug -it <envoy-pod> --image=alpine/socat -- \
  socat - ABSTRACT-CONNECT:koperator-envoy-admin
```

Then type an HTTP/1.1 request followed by an empty line, for example:

```text
POST /logging?level=debug HTTP/1.1
Host: admin
Connection: close

```
