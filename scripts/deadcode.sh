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

# Fails on functions that neither the operator nor a test can reach.
# Usage: scripts/deadcode.sh <path to the deadcode binary>
#
# Each module has its own dependency versions, so one run cannot load them all. A library is also used by the
# operator, so a function of a library is dead only if the run of the operator and the runs of the library both
# report it. Nothing imports a test module, so its own run decides.
set -euo pipefail
export LC_ALL=C

deadcode=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
cd "$(dirname "$0")/.."
root=$PWD
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Prints "<file> <function>" for each unreachable function that a run in module $1 finds.
run() {
	local module=$1
	shift
	(cd "$module" && "$deadcode" -test "$@" \
		-f '{{range .Funcs}}{{.Position.File}} {{.Name}}{{println}}{{end}}' ./...) |
		sed -e '/^$/d' -e "s#^$root/##" | sort -u
}

run . -filter='^github\.com/banzaicloud/' >"$tmp/operator"

grep -vE '^(api|properties|third_party)/' "$tmp/operator" >"$tmp/dead" || true

# <library> <other module that calls it>
while read -r library caller; do
	# Paths of a run are relative to the module, so make them relative to the repository.
	run "$library" | sed "s#^\([^/]\)#$library/\1#" | sed "s#^$library/$root/##" >"$tmp/library"
	comm -12 "$tmp/operator" "$tmp/library" >"$tmp/both"
	if [ -n "$caller" ]; then
		run "$caller" -filter='^github\.com/banzaicloud/' >"$tmp/caller"
		comm -12 "$tmp/both" "$tmp/caller" >"$tmp/all"
		mv "$tmp/all" "$tmp/both"
	fi
	cat "$tmp/both" >>"$tmp/dead"
done <<EOF
api
properties
third_party/github.com/banzaicloud/operator-tools
third_party/github.com/banzaicloud/k8s-objectmatcher third_party/github.com/banzaicloud/k8s-objectmatcher/tests
third_party/github.com/banzaicloud/go-cruise-control third_party/github.com/banzaicloud/go-cruise-control/integration_test
EOF

# <test module> <its import path> <build tags>
while read -r module path tags; do
	run "$module" ${tags:+-tags "$tags"} -filter="^${path//./\\.}" | sed "s#^\([^/]\)#$module/\1#" >>"$tmp/dead"
done <<EOF
tests/e2e github.com/banzaicloud/koperator/tests/e2e e2e
third_party/github.com/banzaicloud/k8s-objectmatcher/tests github.com/banzaicloud/k8s-objectmatcher/tests
third_party/github.com/banzaicloud/go-cruise-control/integration_test github.com/banzaicloud/go-cruise-control/integration_test
EOF

if [ -s "$tmp/dead" ]; then
	cat "$tmp/dead"
	echo "deadcode: the functions above are unreachable" >&2
	exit 1
fi
