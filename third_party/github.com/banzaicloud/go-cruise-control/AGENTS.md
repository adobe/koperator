# AGENTS.md - go-cruise-control

A hand-written Go client for the REST API of Cruise Control. Koperator uses it in `pkg/scale`. Nothing generates it
from the server, so it goes stale without any error: a renamed response field stays zero, a new parameter cannot be
sent, and a wrong name fails only when somebody sends it.

## Cross-check with the server

Do this when the Cruise Control image changes (`DefaultCruiseControlImage` in `api/v1beta1/kafkacluster_types.go`,
at the root of the repository), and when you change `pkg/api` or `pkg/types`.

Compare with the image that Koperator runs, from [adobe/cruise-control](https://github.com/adobe/cruise-control), not
with `linkedin/cruise-control`. The script needs only Docker:

```bash
python3 -I hack/crosscheck.py                  # the image of DefaultCruiseControlImage
python3 -I hack/crosscheck.py <another image>  # for example, before an upgrade
```

It reads the jar in the image: `webroot/openapi.json`, the OpenAPI document that the build of Cruise Control generates
from its annotations, and the compiled classes for the values that the document does not list. It compares the
endpoints, the parameters with their types and values, and the response fields. It exits with 0 and `0 findings` if the
client matches. Check a finding in the server source before you fix the client: the document can be wrong.

The source of the image is the tag of `adobe/cruise-control` that is the image tag:
`gh api repos/adobe/cruise-control/tarball/<tag>`.

### Limits of the OpenAPI document

It is generated from annotations in the server, so it is only as right as they are. Images up to
`3.1.0-adbe-20261229` have wrong defaults in it: cross-check with `3.1.0-adbe-20261231` or newer.

- It does not list the values of `goals` and `replica_movement_strategies`. The script reads them from the classes.
- A default that the server takes from its configuration, such as `min_valid_partition_ratio`, shows the built-in
  value of that configuration. An installation can set another one.

### What the script does not check

Read the server source for these, in `cruise-control/src/main/java/com/linkedin/kafka/cruisecontrol/`:

| What | Where in the server | Where in the client |
|---|---|---|
| Which parameters exclude each other | `servlet/parameters/*Parameters.java`, `initParameters` | `Validate` in `pkg/api` |
| Formats of string parameters, for example `brokerid_and_logdirs` | `servlet/parameters/ParameterUtils.java` | `MarshalParams` |
| Authentication | `servlet/security/` | `pkg/client/auth.go` |
| A reply that is still in progress | `servlet/ServletRequestHandler.java` | `pkg/client` |

## Rules for the client

- Send only what the caller sets, so that the configuration of Cruise Control applies. A `...RequestWithDefaults`
  function sets no limit, such as a movement concurrency or a check interval.
- A `bool` with `omitempty` cannot send `false`. If the server's default is `true`, or if the server tells an unset
  parameter apart from `false`, use `*bool`.
- A request field needs a `param` tag. A field with only a `json` tag is never sent.
- Append new enum values at the end of the `const` block. Add them to `String`, `UnmarshalJSON` and, for goals, `All`.
- `permissions` is not supported: nothing needs it.

## Tests

- `go test ./pkg/...`: no cluster needed.
- `make integration-test`: starts Kafka and Cruise Control in Docker Compose, and takes several minutes. In CI it runs
  only when this directory or the Cruise Control image changes. A test must wait for the work that it starts and undo
  its changes, because the tests share one cluster and run in random order.
  Poll after a task: Cruise Control serves the cluster state and load from a cache that lags behind Kafka.
  It also plans from metadata that is up to 10 seconds old, so `waitForTask` waits that long. To repeat
  the order of a run, set `GINKGO_SEED` to the `Random Seed` that it printed. CI uses the number of the pull request.
