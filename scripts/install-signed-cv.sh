#!/bin/bash
# Copyright 2026 The cv Authors
# SPDX-License-Identifier: Apache-2.0
#
# Install a tree build or release at the single path used by both agents.
# Never run a staging file or rename or hard-link the live executable to
# save it. macOS can attribute a running worker to the remaining link and
# ask for removable-volume access under the backup name.
set -euo pipefail

live="$HOME/.local/bin/cv"
: "${CV_SIGN_IDENTITY:?set CV_SIGN_IDENTITY to the existing Developer ID Application identity}"
mkdir -p "$(dirname "$live")"
if [[ -L "$live" || ( -e "$live" && ( ! -f "$live" || "$(stat -f %l "$live")" != 1 ) ) ]]; then
    echo "install-local: $live must be a regular file without aliases" >&2
    exit 1
fi
stage=$(mktemp "$live.new.XXXXXXXX")
trap 'rm -f "$stage"' EXIT
cp "$1" "$stage"
chmod u+w "$stage"
codesign --force --options runtime --timestamp --identifier cv --sign "$CV_SIGN_IDENTITY" "$stage"
codesign --verify --strict -R='identifier cv and anchor apple generic' "$stage"
chmod 555 "$stage"

if [[ -f "$live" ]]; then
    requirement=$(codesign -d -r- "$live" 2>&1 | sed -n 's/^designated => //p')
    if [[ -z "$requirement" ]]; then
        echo "install-local: $live has no designated requirement" >&2
        exit 1
    fi
    codesign --verify --strict -R="$requirement" "$stage"
    backup=$(mktemp "$live.rollback.XXXXXXXX")
    cp -p "$live" "$backup"
    cmp "$live" "$backup"
    echo "Rollback copy saved at $backup"
fi
mv -f "$stage" "$live"
"$live" --version
