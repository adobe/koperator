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

# Sets each default of the chart to null, which makes Helm remove it. The chart must then either render usable objects
# or fail with an error that names the setting.
# Run from the repository root with Helm and yq v4 on PATH.
set -euo pipefail

chart=charts/kafka-operator
features=(--set webhook.enabled=true --set certManager.enabled=true --set prometheusMetrics.authProxy.enabled=true
  --set prometheusMetrics.podMonitor.enabled=true)
# Fields that the API server or the operator rejects when they are empty.
unusable='^ *(- )?(name|secretName|port|containerPort): *(""|":[^"]*")?$|image: ":|image: "[^"]*:"$|- --[a-z-]+=$|--namespaces=.*,$'
failed=0

fail() {
  printf '%s=null: %s\n' "$1" "$2" >&2
  failed=1
}

paths=$(yq '.. | select(path | length > 0) | path | join(".")' "$chart/values.yaml")
for path in $paths; do
  for mode in default features; do
    args=(--set "$path=null")
    if [[ "$mode" == features ]]; then args=("${features[@]}" "${args[@]}"); fi
    if output=$(helm template kafka-operator "$chart" "${args[@]}" 2>&1); then
      if bad=$(grep -E "$unusable" <<< "$output"); then fail "$path" "renders an unusable object: $bad"; fi
    elif ! grep -qE "missing propert(y|ies) '${path##*.}'|is required when" <<< "$output"; then
      fail "$path" "$output"
    fi
  done
done

if [[ "$failed" != 0 ]]; then
  echo "Add '# @schema required' to the setting in values.yaml, or handle null in the template." >&2
  exit 1
fi
echo "chart null value checks passed"
