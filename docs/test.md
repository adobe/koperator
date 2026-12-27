# Testing Koperator

Run the Make commands from the repository root.

| Command | Tests |
| --- | --- |
| `make test-unit` | Go tests that do not need a Kubernetes control plane. They live beside the code they test. The command includes `api`, `properties`, the unit tests in `tests/e2e`, and the unit tests in the local `operator-tools`, `k8s-objectmatcher`, and `go-cruise-control` modules. |
| `make test-integration` | The suites under [`tests/integration`](../tests/integration). They use `envtest` to start a local Kubernetes API server and etcd, its data store. |
| `make test-e2e` | The live end-to-end suite under [`tests/e2e`](../tests/e2e). It uses the Kubernetes context in `KUBECONFIG`, or in `~/.kube/config` if that variable is unset. Use a disposable cluster such as Kind. |
| `make test` | All unit and integration tests, with the existing coverage reports. `make check` also runs the linters. |

The integration suites cover controller behavior, Cluster Registry watches, Contour startup, and alert status writes.

The `e2e` build tag enables the live end-to-end suite. Unit tests in that module use no build tag. To run just those unit tests, use `go -C tests/e2e test ./...`.

To run one scenario, set `E2E_SCENARIO`. For example, run `make test-e2e E2E_SCENARIO=batched-broker-removal`. Each run includes setup and teardown for the selected scenario. Leave `E2E_SCENARIO` empty to run the full suite.

| Scenario | What it checks |
| --- | --- |
| `plaintext` | Internal Kafka messaging, metrics, broker crash recovery, labels-only broker pod updates, and messaging through Envoy with TLS |
| `tls` | Internal Kafka messaging with TLS and metrics |
| `disk-removal` | Multi-disk removal and disk removal during a configuration change |
| `batched-broker-removal` | One completed operation for two brokers, recovery of the remaining brokers, and deletion of the removed brokers' volume claims |
| `kraft` | Upgrade from Kafka 3.9 to 4.x, internal messaging, metrics, their collection by Prometheus, Kafka admin operations, and normal broker exit before controller deletion in a split-role KRaft cluster |
| `namespaced` | Chart install with default values as a namespace admin, then create, scale, rolling upgrade, and broker crash recovery, with messaging through Envoy with TLS before and after |

The `kraft` scenario creates its cluster on Kafka 3.9 and upgrades it to the image of the sample before its other checks. When upgrades from Kafka 3.9 are no longer supported, remove this part: the comment of `testKafkaUpgradeFromV39toV4` in [`tests/e2e/test_kafka_upgrade.go`](../tests/e2e/test_kafka_upgrade.go) says how.

The `namespaced` scenario installs no dependencies, so it is not part of the full suite. It needs a cluster without the Koperator CRDs. It is the only scenario that adds a broker, so run it too after a change to scaling.

CI runs the unit tests once. It runs the integration and end-to-end suites on both Kubernetes versions in [`config/kubernetes-versions.env`](../config/kubernetes-versions.env). Local integration tests use the maximum version by default. Set `ENVTEST_K8S_VERSION` to test a different version.
