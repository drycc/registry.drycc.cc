#!/usr/bin/env bash
# Client compatibility matrix. Manual: it needs real clients and a real
# registry. Every row is attempted with the clients that are installed and
# reported as SKIP otherwise; no row is reported as passing without a run.
#
# Required environment:
#   REGISTRY   host clients push to and pull from, for example registry.drycc.dev
#   REPO       repository path under the allowed prefix, for example drycc/test
# Optional:
#   TAG        tag used for the test image (default client-matrix)
#   IMAGE      image copied by the test (default alpine:3.20)
#   HELM_CHART OCI chart reference for helm (default oci://<REGISTRY>/drycc/charts/workflow)
set -uo pipefail

: "${REGISTRY:?set REGISTRY to the host under test}"
: "${REPO:?set REPO to a repository under the allowed prefix}"
: "${TAG:=client-matrix}"
: "${IMAGE:=alpine:3.20}"
: "${HELM_CHART:=oci://$REGISTRY/drycc/charts/workflow}"

reference="$REGISTRY/$REPO:$TAG"
failures=0

record() {
	local client="$1" case_name="$2" result="$3"
	printf '%-12s %-18s %s\n' "$client" "$case_name" "$result"
}

push_and_pull() {
	local client="$1"
	if ! command -v "$client" >/dev/null 2>&1; then
		record "$client" "push/pull" "SKIP (not installed)"
		return
	fi
	"$client" pull "$IMAGE" >/dev/null 2>&1 || { record "$client" "push/pull" "FAIL (cannot pull base image)"; failures=$((failures + 1)); return; }
	"$client" tag "$IMAGE" "$reference" >/dev/null 2>&1 || { record "$client" "push/pull" "FAIL (tag)"; failures=$((failures + 1)); return; }
	if ! "$client" push "$reference" >/dev/null 2>&1; then
		record "$client" "push/pull" "FAIL (push)"
		failures=$((failures + 1))
		return
	fi
	if ! "$client" pull "$reference" >/dev/null 2>&1; then
		record "$client" "push/pull" "FAIL (pull by tag)"
		failures=$((failures + 1))
		return
	fi
	record "$client" "push/pull" "PASS"
}

push_and_pull docker
push_and_pull podman

# buildkit is exercised through the docker buildx plugin.
if docker buildx version >/dev/null 2>&1; then
	if echo "FROM $IMAGE" | docker buildx build --push -t "$reference-x" - >/dev/null 2>&1; then
		record buildx "push" "PASS"
	else
		record buildx "push" "FAIL"
		failures=$((failures + 1))
	fi
else
	record buildx "push" "SKIP (buildx not installed)"
fi

if command -v ctr >/dev/null 2>&1; then
	if ctr images pull "$IMAGE" >/dev/null 2>&1 && ctr images push --plain-http=false "$reference" >/dev/null 2>&1; then
		record containerd "pull/push" "PASS"
	else
		record containerd "pull/push" "FAIL"
		failures=$((failures + 1))
	fi
else
	record containerd "pull/push" "SKIP (ctr not installed)"
fi

if command -v helm >/dev/null 2>&1; then
	if helm pull "$HELM_CHART" --destination /tmp >/dev/null 2>&1; then
		record helm "OCI pull" "PASS"
	else
		record helm "OCI pull" "FAIL"
		failures=$((failures + 1))
	fi
else
	record helm "OCI pull" "SKIP (helm not installed)"
fi

echo
echo "record these rows, with client versions, in the change description"
if [ "$failures" -ne 0 ]; then
	exit 1
fi