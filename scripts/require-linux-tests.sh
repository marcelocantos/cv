#!/bin/sh
# Exit 0 only when <commit> already has a successful release.yml run whose
# Linux amd64 and arm64 jobs passed. A branch push starts that run. A tag
# is too late to be the first Linux result: v0.27.0 was tagged first, and
# its Linux jobs failed after the tag existed.
set -eu
if [ $# -ne 1 ]; then
	echo "usage: require-linux-tests.sh <commit>" >&2
	exit 2
fi
commit=$(git rev-parse --verify "$1^{commit}")
found=0
ids=$(gh run list --commit "$commit" --workflow release.yml --limit 30 \
	--json databaseId,conclusion --jq '.[] | select(.conclusion=="success") | .databaseId')
for id in $ids; do
	names=$(gh run view "$id" --json jobs --jq '.jobs[] | select(.conclusion=="success") | .name')
	amd=0
	arm=0
	printf '%s\n' "$names" | grep -q 'linux, amd64' && amd=1
	printf '%s\n' "$names" | grep -q 'linux, arm64' && arm=1
	if [ "$amd" = 1 ] && [ "$arm" = 1 ]; then
		found=1
		break
	fi
done
if [ "$found" != 1 ]; then
	echo "linux tests: $commit has no successful release.yml run covering linux amd64 and arm64" >&2
	exit 1
fi
echo "linux tests: $commit has a green release.yml run on linux amd64 and arm64"
