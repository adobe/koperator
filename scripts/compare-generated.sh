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

# Shows how the objects that the operator generates for the sample clusters differ between a base commit and the working
# tree. Both sides run the test and the samples of the working tree. Exits 0 with or without a difference, and 1 if it
# could not compare.
#
# With COMPARE_GENERATED_REPORT=<dir> it also writes summary.txt, diff.txt and restart.txt there. restart.txt names what
# changed that restarts brokers, and is empty if nothing did.

set -euo pipefail

base="${1:-}"
root="$(git rev-parse --show-toplevel)"
test_file="pkg/resources/generated_objects_test.go"
samples="pkg/resources/testdata/sample-clusters"

tmp="$(mktemp -d)"
report="${COMPARE_GENERATED_REPORT:-$tmp/report}"
mkdir -p "$report"
: > "$report/summary.txt"
: > "$report/diff.txt"
: > "$report/restart.txt"

cleanup() {
  if [ -d "$tmp/base" ]; then
    git -C "$root" worktree remove --force "$tmp/base" || true
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT

fail() {
  echo "Could not compare with ${base:-<no base>}: $1" | tee "$report/summary.txt" >&2
  exit 1
}

# generate <repository> <package> <output directory>
generate() {
  (cd "$1" && GENERATED_OBJECTS_DIR="$3" go test "./$2" -run '^TestGeneratedObjects$' -count=1) > "$tmp/test.log" 2>&1
}

[ -n "$base" ] || fail "give a commit or a tag"
commit="$(git -C "$root" rev-parse --verify --quiet "${base}^{commit}")" || fail "no such commit"
git -C "$root" worktree add --quiet --detach "$tmp/base" "$commit" || fail "cannot check it out"

# A directory of its own: the other tests of the base do not matter.
package="pkg/resources/comparegenerated"
mkdir -p "$tmp/base/$package/testdata"
cp "$root/$test_file" "$tmp/base/$package/"
cp -R "$root/$samples" "$tmp/base/$package/testdata/"

if ! generate "$tmp/base" "$package" "$tmp/old"; then
  tail -n 30 "$tmp/test.log" >&2
  fail "the test does not build or does not pass on the base"
fi
if ! generate "$root" "$(dirname "$test_file")" "$tmp/new"; then
  tail -n 30 "$tmp/test.log" >&2
  fail "the test does not build or does not pass on the working tree"
fi
[ -d "$tmp/old" ] && [ -d "$tmp/new" ] || fail "the test wrote no objects"

# diff exits 1 on a difference, and more than 1 on an error.
(cd "$tmp" && diff -ruN old new) > "$report/diff.txt" || [ $? -eq 1 ] || fail "diff failed"

# One line "<sample>/<kind>_<name>.yaml" for each object that differs.
changed="$(cd "$tmp" && { diff -rqN old new || true; } | sed -E 's/^Files old\/(.*) and new\/.* differ$/\1/')"

{
  echo "Compared $base ($(git -C "$root" rev-parse --short "$commit")) with the working tree."
  if [ -z "$changed" ]; then
    echo "No difference in the generated objects."
  else
    echo "Objects that differ, over all sample clusters:"
    sed -E 's#^[^/]*/##; s#(_.*)?\.(yaml|txt)$##' <<< "$changed" | sort | uniq -c
    restart=""
    if grep -q '/Pod_' <<< "$changed"; then
      restart="pod definition"
    fi
    if grep -q '/ConfigMap_kafka-config-' <<< "$changed"; then
      restart="${restart:+$restart and }broker configuration"
    fi
    printf '%s' "$restart" > "$report/restart.txt"
    echo "Pods or broker configs changed: ${restart:-no}."
  fi
} > "$report/summary.txt"

cat "$report/diff.txt"
cat "$report/summary.txt"
