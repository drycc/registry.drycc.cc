#!/usr/bin/env bash
# Restore drill: rebuild a scratch registry from the object-storage backup and
# verify every digest with an independent tool (crane).
#
# Required environment:
#   SYNC_CONFIG            path to sync.yaml (no credentials in it)
#   target credentials     the two variables each target's auth block names
# Optional:
#   REPO_PREFIX            only restore repositories under this prefix (default drycc/)
#   CONTAINER_RUNTIME      podman (default) or docker
#   RESTORE_REGISTRY_IMAGE scratch registry image (default registry:2)
#   RESTORE_PORT           host port for the scratch registry (default 5000)
set -euo pipefail

: "${SYNC_CONFIG:?set SYNC_CONFIG to the path of sync.yaml}"
: "${REPO_PREFIX:=drycc/}"
: "${CONTAINER_RUNTIME:=podman}"
: "${RESTORE_REGISTRY_IMAGE:=registry:2}"
: "${RESTORE_PORT:=5000}"

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
container="signpost-restore-$$"

cleanup() {
	"$CONTAINER_RUNTIME" rm -f "$container" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

if ! command -v crane >/dev/null 2>&1; then
	echo "crane is required for the digest comparison" >&2
	exit 1
fi

echo "building signctl"
(cd "$root" && CGO_ENABLED=0 go build -o "$work/signctl" ./cmd/signctl)

echo "starting scratch registry on 127.0.0.1:$RESTORE_PORT"
"$CONTAINER_RUNTIME" run -d --name "$container" -p "127.0.0.1:$RESTORE_PORT:5000" "$RESTORE_REGISTRY_IMAGE" >/dev/null
curl -sf --retry-connrefused --retry 60 --retry-delay 1 -o /dev/null "http://127.0.0.1:$RESTORE_PORT/v2/"

echo "restoring $REPO_PREFIX from the backup"
started=$(date +%s)
"$work/signctl" restore --config "$SYNC_CONFIG" \
	--to "http://127.0.0.1:$RESTORE_PORT" --repo-prefix "$REPO_PREFIX"
restore_seconds=$(( $(date +%s) - started ))
echo "restore time: ${restore_seconds}s"

echo "comparing digests"
failures=0
tags=0
while read -r repo_tag; do
	[ -n "$repo_tag" ] || continue
	tags=$((tags + 1))
	expected="$("$work/signctl" backup-digest --config "$SYNC_CONFIG" "$repo_tag")"
	actual="$(crane digest "127.0.0.1:$RESTORE_PORT/$repo_tag")"
	if [ "$expected" != "$actual" ]; then
		echo "MISMATCH $repo_tag: backup $expected, restored $actual" >&2
		failures=$((failures + 1))
	fi
done < <("$work/signctl" list-backup --config "$SYNC_CONFIG" --repo-prefix "$REPO_PREFIX")

# A restored image must also be pullable, not only digest-equal.
if [ "$failures" -eq 0 ] && [ "$tags" -gt 0 ]; then
	first="$(tail -n 1 <<< "$("$work/signctl" list-backup --config "$SYNC_CONFIG" --repo-prefix "$REPO_PREFIX")")"
	if [ -n "$first" ]; then
		if ! crane pull "127.0.0.1:$RESTORE_PORT/$first" "$work/pulled.tar" >/dev/null; then
			echo "FAILED to pull restored image $first" >&2
			failures=$((failures + 1))
		fi
	fi
fi

echo "tags checked: $tags, mismatches: $failures, restore time: ${restore_seconds}s"
if [ "$tags" -eq 0 ]; then
	echo "the backup held no tags under $REPO_PREFIX" >&2
	exit 1
fi
if [ "$failures" -ne 0 ]; then
	exit 1
fi
echo "restore drill passed"