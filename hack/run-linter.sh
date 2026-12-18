#!/bin/bash

# Copyright 2025 Flant JSC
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

set -euo pipefail

tags="ce ee se seplus csepro"
args=()
while (($#)); do
    case "$1" in
        -h|--help)
            cat <<EOF
Usage: $0 [OPTIONS]
Run the same full workspace check as CI on Linux/amd64.
Requires Go with toolchain selection, jq and access to private Go modules.

    -t, --tags TAGS          Space-separated editions (default: ce ee se seplus csepro)
    -f, --fix                Apply automatic fixes locally
    -n, --new-from-base SHA  Only report issues on new lines since the merge base
    -h, --help               Show this help
EOF
            exit 0 ;;
        -t|--tags) tags="${2:?Missing editions}"; shift 2 ;;
        -f|--fix) args+=(--fix); shift ;;
        -n|--new-from-base) args+=("--new-from-merge-base=${2:?Missing revision}"); shift 2 ;;
        *) echo "Unknown option: $1" >&2; exit 2 ;;
    esac
done

cd "$(dirname "$0")/.."
root=$PWD
read -ra editions <<< "$tags"
if ((${#editions[@]} == 0)) || [[ $(uname -sm) != "Linux x86_64" ]]; then
    echo "Expected Linux/amd64 and at least one edition" >&2
    exit 2
fi

version=v2.16.0
toolchain=$(awk '$1 == "go" {print "go" $2}' go.work)
export GOTOOLCHAIN="${toolchain:?Missing Go version in go.work}"
export GOOS=linux GOARCH=amd64 GOFLAGS='' GOWORK="$root/go.work"
go version
modules=$(go work edit -json | jq -er '.Use[].DiskPath')
printf 'Modules:\n%s\nEditions: %s\n' "$modules" "$tags"
sha256sum .golangci.yaml

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
GOWORK=off GOBIN="$tmp" go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$version"
"$tmp/golangci-lint" version

# Keep relative use paths intact while isolating Go's writes to go.work.sum.
GOWORK=$(mktemp "$root/.lint-XXXXXXXX.work")
trap 'rm -rf -- "$tmp"; rm -f -- "$GOWORK" "$GOWORK.sum"' EXIT
cp go.work "$GOWORK"
cp go.work.sum "$GOWORK.sum"

failed=0
while IFS= read -r dir; do
    for edition in "${editions[@]}"; do
        echo "Running linter in $dir (edition: $edition)"
        if ! (cd "$dir" && "$tmp/golangci-lint" run --config "$root/.golangci.yaml" \
            --modules-download-mode=readonly --allow-parallel-runners --build-tags "$edition" \
            --max-issues-per-linter=0 --max-same-issues=0 "${args[@]}") </dev/null; then
            echo "Linter FAILED in $dir (edition: $edition)" >&2
            failed=1
        fi
    done
done <<< "$modules"

if ! diff -u go.work.sum "$GOWORK.sum"; then
    echo "go.work.sum needs updating" >&2
    failed=1
fi
exit "$failed"
