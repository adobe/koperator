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

# Adds, once, to the Changed group of a release in the changelog that the upgrade can restart the brokers.

set -euo pipefail

usage="Usage: $0 <release-tag> <previous-tag> <what changed> [changelog]"
tag="${1:?$usage}"
previous="${2:?$usage}"
what="${3:?$usage}"
changelog="${4:-CHANGELOG.md}"

start="- (kafka) Upgrading from ${previous} can restart the brokers"
if grep -qF -- "$start" "$changelog"; then
  exit 0
fi

new="$(mktemp)"
trap 'rm -f "$new"' EXIT

awk -v heading="## [${tag}]" -v entry="${start}, one at a time: the generated ${what} changed." '
  # Prints the section of the release with the entry at the end of its Changed group.
  function flush(    i, at, changed) {
    for (i = 1; i <= count; i++) if (line[i] == "### Changed") { changed = i; break }
    at = count + 1
    if (changed) {
      for (i = changed + 1; i <= count; i++) if (line[i] ~ /^### /) { at = i; break }
    } else {
      for (i = 1; i <= count; i++) if (line[i] ~ /^### (Deprecated|Removed|Fixed|Security)$/) { at = i; break }
    }
    while (at > 1 && line[at - 1] == "") at--
    for (i = 1; i < at; i++) print line[i]
    if (!changed) { print ""; print "### Changed"; print "" }
    print entry
    for (i = at; i <= count; i++) print line[i]
    inside = 0
  }
  index($0, heading) == 1 { inside = found = 1; count = 0; print; next }
  inside && (/^## \[/ || /^\[[^]]+\]: /) { flush() }
  inside { line[++count] = $0; next }
  { print }
  END {
    if (inside) flush()
    if (!found) exit 1
  }
' "$changelog" > "$new" || { echo "No section ${tag} in ${changelog}" >&2; exit 1; }
cat "$new" > "$changelog"
