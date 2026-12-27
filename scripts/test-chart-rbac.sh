#!/usr/bin/env bash
# Copyright 2026 Adobe. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Checks the cluster-scoped objects and the permissions that each chart setting creates.
# Run from the repository root with Helm and yq v4 on PATH.
set -euo pipefail

render() {
  settings="$*"
  local args=()
  for setting in "$@"; do args+=(--set "$setting"); done
  rendered=$(helm template kafka-operator charts/kafka-operator --namespace team-a ${args[@]+"${args[@]}"})
}

expect() {
  local expected=$1 query=$2 actual
  actual=$(yq eval-all "[$query] | unique | sort | join(\" \")" - <<< "$rendered")
  if [[ "$actual" != "$expected" ]]; then
    printf 'settings=[%s]: %s\nexpected "%s", got "%s"\n' "$settings" "$query" "$expected" "$actual" >&2
    exit 1
  fi
}

cluster_scoped='select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding" or .kind == "ValidatingWebhookConfiguration") | .kind'
cluster_resources='select(.kind == "ClusterRole") | .rules[].resources[]'
role_namespaces='select(.kind == "Role") | .metadata.namespace'
watched='select(.kind == "Deployment") | .spec.template.spec.containers[].args[] | select(. == "--namespaces=*")'
rbac_objects='ClusterRole ClusterRoleBinding'

render
expect "" "$cluster_scoped"
expect "team-a" "$role_namespaces"
expect "--namespaces=team-a" "$watched"
expect "metrics" 'select(.kind == "Service" and .metadata.name == "kafka-operator-operator") | .spec.ports[].name'

# No port left for the operator Service.
render prometheusMetrics.enabled=false
expect "" 'select(.kind == "Service" and .metadata.name == "kafka-operator-operator") | .metadata.name'

render 'operator.namespaces= kafka-a\, kafka-b '
expect "" "$cluster_scoped"
expect "kafka-a kafka-b team-a" "$role_namespaces"
expect "--namespaces=kafka-a,kafka-b" "$watched"

render webhook.enabled=true
expect "ValidatingWebhookConfiguration" "$cluster_scoped"

render certSigning.enabled=true
expect "$rbac_objects" "$cluster_scoped"
expect "certificatesigningrequests certificatesigningrequests/approval clusterissuers signers" "$cluster_resources"
expect "cert-manager team-a" "$role_namespaces"
expect "--namespaces=team-a,cert-manager" "$watched"

render certManager.enabled=true certManager.namespace=pki
expect "$rbac_objects" "$cluster_scoped"
expect "clusterissuers" "$cluster_resources"
expect "--namespaces=team-a,pki" "$watched"

render prometheusMetrics.authProxy.enabled=true
expect "$rbac_objects" "$cluster_scoped"
expect "subjectaccessreviews tokenreviews" "$cluster_resources"

# The proxy runs in the operator pod, so its permissions must go to the account of that pod.
render prometheusMetrics.authProxy.enabled=true operator.serviceAccount.create=false operator.serviceAccount.name=custom
expect "custom" 'select(.kind == "ClusterRoleBinding") | .subjects[].name'
expect "custom" 'select(.kind == "Deployment") | .spec.template.spec.serviceAccountName'

render rbac.nodeAccess.enabled=true
expect "$rbac_objects" "$cluster_scoped"
expect "nodes" "$cluster_resources"

render operator.namespaces=
expect "$rbac_objects" "$cluster_scoped"
expect "team-a" "$role_namespaces"
expect "" "$watched"
expect "pods" "$cluster_resources | select(. == \"pods\" or . == \"namespaces\")"

# Blank is the same as empty, and no cert-manager namespace is added to the watched list.
render 'operator.namespaces= \, ' certManager.enabled=true
expect "" "$watched"
expect "team-a" "$role_namespaces"

render 'operator.namespaces=team-a\,team-b' rbac.create=false
expect "" "$cluster_scoped"
expect "team-a" "$role_namespaces"
expect "team-a" 'select(.kind == "RoleBinding") | .metadata.namespace'
expect "--namespaces=team-a,team-b" "$watched"

echo "chart RBAC checks passed"
