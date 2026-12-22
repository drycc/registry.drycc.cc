#!/usr/bin/env bash
# Local full-stack smoke test. Brings up deploy/docker-compose.yaml, pushes a
# tiny image through signpostd, waits for syncd to mirror it into RustFS, then
# proves the redirect and a client pull.
#
#   make test-compose
#
# This is a manual target: it needs docker with the compose plugin and the
# daemon's permission to build and run containers. It is not part of `make test`.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
compose=(docker compose -f "$root/deploy/docker-compose.yaml")
reference="127.0.0.1:8080/drycc/smoke:compose"
work="$(mktemp -d)"
cleanup() { rm -rf "$work"; }
trap cleanup EXIT

if ! docker info >/dev/null 2>&1; then
	echo "docker is not reachable; this target needs a running daemon" >&2
	exit 1
fi

if [ ! -f "$root/deploy/.env" ]; then
	cp "$root/deploy/.env.example" "$root/deploy/.env"
	echo "created deploy/.env with development credentials"
fi

echo "starting the stack"
"${compose[@]}" up -d --build --wait

echo "building $reference"
# The classic builder keeps the pushed manifest single-arch, so every digest in
# it is a blob that syncd must copy. BuildKit may attach provenance and turn
# the tag into an index instead.
mkdir -p "$work/image"
printf 'signpost local stack smoke test\n' >"$work/image/hello.txt"
cat >"$work/image/Dockerfile" <<'EOF'
FROM scratch
COPY hello.txt /hello.txt
EOF
DOCKER_BUILDKIT=0 docker build -q -t "$reference" "$work/image" >/dev/null

echo "pushing through signpostd"
docker push "$reference" >/dev/null

manifest="$(curl -fsS "http://127.0.0.1:5000/v2/drycc/smoke/manifests/compose")"
mapfile -t digests < <(grep -o 'sha256:[a-f0-9]\{64\}' <<<"$manifest" | sort -u)
if [ "${#digests[@]}" -eq 0 ]; then
	echo "could not read any blob digest from the pushed manifest" >&2
	exit 1
fi

echo "waiting for syncd to mirror ${#digests[@]} blob(s) into RustFS"
for digest in "${digests[@]}"; do
	hex="${digest#sha256:}"
	deadline=$((SECONDS + 180))
	until curl -fsI "http://127.0.0.1:9000/drycc-blobs/sha256/$hex" >/dev/null 2>&1; do
		if [ "$SECONDS" -ge "$deadline" ]; then
			echo "blob $digest did not reach RustFS within 180s" >&2
			exit 1
		fi
		sleep 2
	done
done

echo "waiting for signpostd to redirect blob requests to RustFS"
first_hex="${digests[0]#sha256:}"
deadline=$((SECONDS + 60))
while :; do
	status="$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' \
		"http://127.0.0.1:8080/v2/drycc/smoke/blobs/sha256:$first_hex")"
	[ "${status%% *}" = "307" ] && break
	if [ "$SECONDS" -ge "$deadline" ]; then
		echo "blob request still answers $status instead of a redirect" >&2
		exit 1
	fi
	sleep 2
done
echo "redirect: $status"

echo "pulling back through signpostd"
docker pull -q "$reference" >/dev/null

echo "backup tag snapshot present"
"${compose[@]}" --profile tools run --rm --build signctl \
	list-backup --config /etc/signpost/sync.yaml --repo-prefix drycc/

echo "local stack smoke test passed"