# signpost Verification Plan

This plan defines how the service is proven correct. It complements
`implementation-plan.md`: that file says what to build, this one says what must
be demonstrated before each phase is accepted and before release.

## Test Layers

| Layer | Make target | Dependencies | Runs in CI |
|---|---|---|---|
| Style | `make test-style` | gofmt, golangci-lint | `test.yml` |
| Unit | `make test-unit` | None, `-race` | `test.yml` |
| Hermetic total | `make test` | None | `test.yml` |
| Integration | `make test-integration` | docker, compose file | `integration.yml` |
| Restore drill | `make test-restore` | Object-storage credentials | `restore-drill.yml` (manual/schedule) |
| Client matrix | `make test-clients` | docker, podman, buildkit, containerd, helm | Manual, recorded in the change |
| External origin | `make test-external` | `GHCR_PAT` | Manual, recorded in the change |

Rules:

- `make test` never reaches the network, a package manager, or a real registry.
- Every skipped or impossible check is reported. A change description lists the
  checks that ran and the checks that were skipped.
- A feature is not complete until its layer passes and the layers below it
  still pass.

## Phase Acceptance

### P0 — Configuration, Rules, Selection

| Case | Expected |
|---|---|
| `signctl validate` on the example config | exit 0 |
| Rule list without trailing `MATCH` | non-zero, error names the index |
| `blob_base` without trailing `/` | rejected |
| `prefix` with leading `/` or without trailing `/` | rejected |
| Unknown YAML key | rejected |
| Rule table (CN, HK, private CIDR, no match, missing GeoIP) | matches the table in the implementation plan |
| Selection: repeated calls | stable |
| Selection: 200 IPs at 60/40 weight | within 10 percent |
| Selection: member removed | only its clients remap |
| Reload with an invalid file | previous config retained, error logged |

### P1 — Token and Push

| Case | Expected |
|---|---|
| `/v2/` without bearer | `401` with the realm challenge |
| `/v2/` with bearer | `200` |
| `/token` rewrites `service` to the origin | origin receives the origin service |
| `/token` forwards `Authorization` | origin receives the same header |
| `/token` scope outside the prefix | `403` |
| `/token` action other than `pull`/`pull,push` | `403` |
| `/token` over the per-IP limit | `429` |
| Push `POST` | `Location` host is this host |
| Push `PATCH` sequence | forwarded one-to-one, same bytes and headers |
| Push `PUT` digest mismatch | logged at error |
| Repository outside the prefix | `404`, no origin call |
| Body larger than memory | streamed, no buffering |

### P2 — Manifests, Blobs, Probes

| Case | Expected |
|---|---|
| Manifest by digest | cached indefinitely |
| Manifest by tag | tag mapping cached 30s |
| Manifest response | preserves `Content-Type` and `Docker-Content-Digest`, never `3xx` |
| Probe `2xx` | present, cached indefinitely |
| Probe `404` | absent, cached 10 minutes |
| Probe `500` | failed, not cached, breaker counted |
| Probe other `4xx` | not present, breaker not counted |
| 100 concurrent probes of one digest | one upstream request |
| Five consecutive probe failures | breaker opens, mirror skipped |
| Cooldown then success | breaker closes |
| Cooldown then failure | breaker reopens |
| Open breaker | enqueues suppressed |
| Blob `GET` mirror hit | `307` to `<blob_base><hex>?rid=` |
| Blob `GET` all mirrors absent | `307` to the origin's signed URL |
| Signed URL cache | expires within four minutes |
| Blob `HEAD` | never resolves a signed URL, never downgraded to `GET` |
| Invalid digest | `400` |
| Origin unreachable | `502` |
| Any routing branch | never returns `404` |
| Byte-path check | process egress stays within the manifest budget |

### P3 — GeoIP and Mirrors

| Case | Expected |
|---|---|
| CN client | `domestic` group |
| HK client | `overseas` group |
| Private CIDR client | `origin` |
| Missing GeoIP database | falls through to `MATCH`, service still starts |
| Health probe failure | mirror removed, origin fallback |
| Health probe recovery | mirror restored |
| `git ls-files \| grep mmdb` | empty |
| Unit suite without any database | passes |

### P4 — Sync Worker

| Case | Expected |
|---|---|
| Repeated enqueue of one `(digest,target)` | one row |
| Concurrent claim | single owner |
| Backoff sequence | 10s, 30s, 2m, 10m, 1h |
| Fifth failure | `dead` |
| Re-enqueue | original `repo` retained |
| S3 write | `Content-Length` set, no chunked encoding |
| Large object | explicit multipart |
| Key layout | `<prefix>sha256/<hex>` |
| `--dry-run` | writes nothing |
| Manifest `PUT` | all blobs enqueued for all targets |
| Index manifest | children resolved and enqueued |
| Probe miss | high-priority enqueue |
| Reconciliation | only missing pairs enqueued |
| Rate limit | origin QPS does not exceed the configured value |

### P5 — Production

| Case | Expected |
|---|---|
| `/metrics` | request, probe, breaker, and sync series present |
| One pull | all log lines share a trace id |
| Redirect target | carries `rid` |
| `signpostd` environment | no cloud credential |
| DNS rollback | previous registry restored |
| README | stability notice present |

## Restore Drill

The drill proves the backup is usable, not just present. It is required before
release and on a schedule afterwards.

```sh
# 1. Start a scratch registry.
podman run -d --name restore-target -p 127.0.0.1:5000:5000 registry:2

# 2. Restore from the object-storage prefix.
bin/signctl restore \
  --config /etc/signpost/sync.yaml \
  --to http://127.0.0.1:5000 \
  --repo-prefix drycc/

# 3. Verify with an independent tool.
for repo_tag in $(bin/signctl list-backup --config /etc/signpost/sync.yaml); do
  expected=$(bin/signctl backup-digest --config /etc/signpost/sync.yaml "$repo_tag")
  actual=$(crane digest "127.0.0.1:5000/$repo_tag")
  test "$expected" = "$actual" || exit 1
done

# 4. Pull one image through the restored registry.
crane pull 127.0.0.1:5000/drycc/controller:<tag> /tmp/restored.tar

# 5. Clean up.
podman rm -f restore-target
```

Acceptance:

- Every backed-up tag is restored.
- Every restored digest equals the backup digest.
- A multi-architecture index restores with all its children.
- The total restore time and any failures are recorded.

## Client Compatibility Matrix

Manual, recorded in the change description. Each row is a real client against
the running service.

| Client | Push | Pull by tag | Pull by digest | Multi-arch | Helm OCI |
|---|---|---|---|---|---|
| docker | | | | | n/a |
| podman | | | | | n/a |
| buildkit | | | | | n/a |
| containerd | n/a | | | | n/a |
| helm | n/a | | n/a | n/a | |

## Failure Injection

| Injected fault | Expected behaviour |
|---|---|
| Mirror returns `404` for everything | All blobs fall back to origin; sync queue grows only for absent digests |
| Mirror returns `500` | Breaker opens after five failures; origin fallback |
| Mirror times out | Same as `500`, bounded by the probe timeout |
| Origin returns `500` | `502` to the client, alert fires |
| Origin unreachable | `502` to the client, alert fires |
| GeoIP database deleted | Rules fall through to `MATCH`, service keeps running |
| Invalid config on reload | Previous config kept, error logged |
| Sync worker killed mid-upload | Job remains claimable after restart |
| Disk full on the queue | Worker logs and pauses; service unaffected |

## Coverage Expectations

- `internal/rules`, `internal/select`, `internal/probe`, `internal/proxy`:
  branch coverage of every documented case.
- `internal/config`: every rejection path has a test.
- `internal/httpapi`: every row of the HTTP contract has a test.
- `internal/sync`: queue transitions and the S3 writer's constraints have
  tests.
- Restore: the drill is the coverage. A unit test does not replace it.

## Release Gate

A release is allowed only when:

1. `make test` passes.
2. `make test-integration` passes.
3. The restore drill passes and its output is attached.
4. The client matrix is filled in, with versions.
5. The failure-injection cases have been run or explicitly waived.
6. No open breaker or `dead` sync job is present in the test environment.

## Release Artifacts

A tag produces one archive per architecture and a checksum file on a GitHub
release, plus a multi-architecture `ghcr.io/drycc/signpost` image.

```
signpost_0.1.0_linux_amd64.tar.gz
signpost_0.1.0_linux_arm64.tar.gz
SHA256SUMS
ghcr.io/drycc/signpost:0.1.0
```

Each archive holds the four binaries (`signpostd`, `syncd`, `signctl`, `geoipupdate`) and
`LICENSE`. All binaries are built with `CGO_ENABLED=0` and stripped. The version
string is injected at build time and printed by each binary's version flag.

Verification after download:

```sh
sha256sum -c SHA256SUMS
tar -xzf signpost_0.1.0_linux_amd64.tar.gz
./signpostd --version
```

The image runs both daemons under s6 in one container and is verified with
`docker run --rm ghcr.io/drycc/signpost:<version> signctl version`. A user who
wants a custom image can still build one from the release binaries; the README
carries the example Dockerfile.
