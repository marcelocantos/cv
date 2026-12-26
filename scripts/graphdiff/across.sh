#!/usr/bin/env bash
# Copyright 2026 The cv Authors
# SPDX-License-Identifier: Apache-2.0
#
# Compare the graph each cvfile gives in four places (🎯T72.2):
#
#   live   the working tree on this Mac
#   mac    its snapshot, on this Mac
#   linux  the same snapshot, in a Linux container
#   bare   the same, in a container without python3 or git
#
#   scripts/graphdiff/across.sh ~/work/github.com/me/a ~/work/github.com/me/b
#
# It runs no recipe. The containers have no network and cannot write to the
# tree. Everything it writes is in a directory it makes and removes.
set -euo pipefail

linux_image=${LINUX_IMAGE:-golang:1.27}
bare_image=${BARE_IMAGE:-alpine:3}
cd "$(dirname "$0")/../.."
export GOWORK=off PYTHONDONTWRITEBYTECODE=1

tmp=$(mktemp -d "${GRAPHDIFF_SCRATCH_ROOT:-${TMPDIR:-/tmp}}/graphdiff.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
readonly_profile='(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null"))'

go build -o "$tmp/graphdiff" ./scripts/graphdiff
docker run --rm -v "$PWD:/src:ro" -v "$(go env GOMODCACHE):/go/pkg/mod:ro" -v "$tmp:/out" -w /src \
    -e GOWORK=off "$linux_image" go build -buildvcs=false -tags "sqlite_omit_load_extension osusergo netgo" \
    -ldflags "-linkmode external -extldflags -static" -o /out/graphdiff-linux ./scripts/graphdiff

status=0
collect() {
    local rc=0
    "$@" || rc=$?
    if [ "$rc" -gt "$status" ]; then status=$rc; fi
    return "$rc"
}
for tree in "$@"; do
    echo "=== $tree"
    copy=$(mktemp -d "$tmp/tree.XXXXXX")
    resolve() {
        if ! collect "$@" > "$copy/$place.json"; then
            echo "$place: graph resolution failed" >&2
        fi
    }
    place=live resolve sandbox-exec -p "$readonly_profile" "$tmp/graphdiff" resolve "$tree"
    if ! collect "$tmp/graphdiff" snapshot "$tree" "$copy/work"; then continue; fi
    place=mac resolve sandbox-exec -p "$readonly_profile" "$tmp/graphdiff" resolve "$copy/work"
    for place in linux bare; do
        image=$linux_image
        [ "$place" = linux ] || image=$bare_image
        resolve docker run --rm --network none -e PYTHONDONTWRITEBYTECODE=1 \
            -v "$copy/work:/ws/work:ro" -v "$tmp/graphdiff-linux:/graphdiff:ro" \
            --entrypoint /graphdiff "$image" resolve /ws/work
    done
    for pair in "live mac" "mac linux" "linux bare"; do
        set -- $pair
        echo "-- $1 (a) and $2 (b)"
        if ! collect "$tmp/graphdiff" compare "$copy/$1.json" "$copy/$2.json"; then
            echo "$1 and $2: comparison did not establish complete agreement" >&2
        fi
    done
    rm -rf "$copy"
done
exit "$status"
