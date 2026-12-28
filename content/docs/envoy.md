---
title: Envoy connection logs and admin port
shorttitle: Envoy logs and admin port
weight: 710
---

If your cluster uses `ingressController: envoy`, you can make Envoy log the connections of your clients. For example, you can find clients that use a wrong hostname. The logs are off by default. You turn them on in the running Envoy pods, without a restart.

## Connection logs {#connection-logs}

Two settings control the logs. The value is the number of log lines out of 10000 that Envoy writes: `0` (the default) writes none, `100` writes 1%, and `10000` writes all. Envoy decides for each line, so below `10000` some lines of a connection can be missing.

| Setting | Log lines with | Connections |
| --- | --- | --- |
| `access_log.broker_sni_sample_rate` | `chain=broker_<id>` | To one broker |
| `access_log.broker_sni_sample_rate` | `chain=anycast` | To the address for all brokers |
| `access_log.unmatched_sni_sample_rate` | `chain=unmatched_sni` | With a hostname (SNI) that matches no broker, or without one. Envoy closes them. Only on TLS listeners. |
| `access_log.unmatched_sni_sample_rate` | `chain=listener_rejected` | Closed before Envoy read the hostname, for example because of a wrong PROXY header. Only on TLS listeners. |

Envoy writes a line when it connects to the broker (`type=TcpUpstreamConnected`), every 60 seconds while the connection is open (`type=TcpPeriodic`), and when the connection ends (`type=TcpConnectionEnd`):

```text
[2026-12-04T13:52:49.585Z] chain=broker_7 type=TcpConnectionEnd src=192.168.65.1:37813 peer=192.168.65.1:37813 local=172.18.0.3:29092 sni="kafka-7.test" bytes_recv=4 bytes_sent=4 duration=7 flags=- upstream_cluster=broker-7 upstream_host=172.18.0.2:9094 upstream_local=172.18.0.3:40012 upstream_attempts=1 upstream_failure="-"
```

- `peer` is the address that connected to Envoy, for example the load balancer.
- `src` is the address of the client from the PROXY header. Without this header, it is the same as `peer`. Envoy accepts the header from everyone, so a client can set any `src`, unless your load balancer always sends the header. If you are not sure, trust only `peer`.

## Change the settings {#change-the-settings}

Each Envoy pod keeps the settings in its memory, so you must change them in every pod:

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

# Log 1% of the lines for the brokers, and all lines for unknown hostnames
envoy_admin 'access_log.broker_sni_sample_rate=100&access_log.unmatched_sni_sample_rate=10000'

# Turn the logs off again
envoy_admin 'access_log.broker_sni_sample_rate=&access_log.unmatched_sni_sample_rate='
```

To read the logs, run:

```bash
kubectl -n "$NS" logs -l "$SELECTOR" --prefix | grep ' chain='
```

A pod loses the settings when it restarts, also when the operator restarts the pods because their configuration changed.

## Admin port {#admin-port}

The admin port of Envoy (`envoyConfig.adminPort`, by default 8081) accepts every `GET` request, for example `/stats/prometheus` for the metrics and `/runtime` for the current settings. Of the requests that change something, it accepts only a `POST` to `/runtime_modify` with the two settings on this page. It answers all others with `403`.

If you need another endpoint, for example `/logging`, use the admin socket of Envoy from a debug container in the pod:

```bash
kubectl -n "$NS" debug -it <envoy-pod> --image=alpine/socat -- \
  socat - ABSTRACT-CONNECT:koperator-envoy-admin
```

Then type an HTTP request that ends with an empty line, for example:

```text
POST /logging?level=debug HTTP/1.1
Host: admin
Connection: close

```
