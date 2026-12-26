# signpost Implementation Plan

This plan implements `docs/specs/design.md`. Repository-wide rules live in
`AGENTS.md` and `../workflow/AGENTS.md`; they apply to every task below and are
not repeated here.

## Constraints That Shape the Work

- Tests are hermetic. Anything needing the network, a container, or a real
  registry is a separate make target, never part of `make test`.
- Each phase ends with `make test` passing and the change description stating
  which external checks ran and which were skipped.
- One commit per phase, `type(scope): subject`, English.
- No speculative fields or extension points. A phase adds only what its tasks
  require.
- The verification matrix, including the restore drill and the failure
  injection cases, is in `docs/plans/verification-plan.md`. A phase is accepted
  only when its row there passes.

## Repository Layout

Defined in `AGENTS.md` under Project Structure. Tasks below name the packages
they create or change.

---

## P0 — Configuration, Rules, Selection

No network. Fully unit-testable.

### T0.1 Skeleton and make targets

**Deliverable**: `go.mod`, `Makefile`, `cmd/signctl/main.go`, `internal/obs`.

**Requirements**
- `go.mod` declares module `github.com/drycc/signpost` and Go 1.27.
- `make build` produces `bin/signpostd`, `bin/syncd`, `bin/signctl`.
- `make test-style` runs `gofmt -l` and `golangci-lint`; `make test-unit` runs
  `go test ./... -race`; `make test` runs both.
- `CGO_ENABLED=0 go build ./...` succeeds.

**Verification**
```sh
make build && make test
```

### T0.2 Configuration load, validate, compile

**Deliverable**: `internal/config`, `configs/routing.example.yaml`,
`configs/sync.example.yaml`.

**Requirements**
- Load `routing.yaml` and `sync.yaml` with unknown-field rejection.
- Reject a rule list whose last entry is not `MATCH`; the error names the index.
- Reject a `blob_base` that does not end in `/`.
- Reject a `prefix` that is non-empty and does not end in `/`, or that starts
  with `/`.
- Compile `rules` into `func(ctx, ip, repo) (group string, ruleID string)` at
  load time; the request path never parses YAML.
- `SIGHUP` reloads; a failed reload keeps the previous configuration and logs
  at `error`.

**Verification**
```sh
bin/signctl validate configs/routing.example.yaml   # exit 0
# with the trailing MATCH removed: non-zero, message names the rule index
make test-unit
```

### T0.3 Rule engine and GeoIP

**Deliverable**: `internal/rules`, `internal/geoip`.

**Requirements**
- Matchers: `repo_prefix`, `geoip`, `asn`, `ip_cidr`, `MATCH`.
- `ip_cidr` matches through a radix trie ported from the reference project with
  its copyright header.
- GeoIP databases are opened memory-mapped and reloaded on `SIGHUP`. A missing
  database makes the geoip and asn conditions not match; the process still
  starts and the rules fall through to `MATCH`.
- At most two database lookups per match: one country, one ASN.

**Verification** — table-driven cases in `internal/rules`:

| Client IP | Repository | Expected group |
|---|---|---|
| CN address | `drycc/controller` | `domestic` |
| HK address | `drycc/controller` | `overseas` |
| `10.0.0.5` | `drycc/controller` | `origin` |
| any, no rule matches | `drycc/controller` | `overseas` |
| any, GeoIP database missing | `drycc/controller` | `overseas` |

### T0.4 Weighted rendezvous selection

**Deliverable**: `internal/select`.

**Requirements**
- Weighted rendezvous hashing over the healthy member list supplied by the
  caller; an empty healthy list yields no member, and the router then falls back
  to the origin.
- Stateless: the same client IP maps to the same member across restarts.

**Verification** — unit tests assert: stable across repeated calls; a 200-IP
sample follows a 60/40 weight split within 10 percent; removing one member
remaps only the clients that used it.

### T0.5 Operator CLI

**Deliverable**: `cmd/signctl` subcommands `validate` and `explain`.

**Requirements**: `explain <ip> <repo>` prints client address, country, ASN,
repository, the matched rule, the group, the ordered members, and the selected
member. It prints `unknown` for a missing database.

**Verification**: `explain` output for the table in T0.3 matches the expected
group on every row.

---

## P1 — Token Passthrough and Push Proxy

This phase carries the highest risk in the project. Do not start P2 until the
push verification below passes.

### T1.1 Challenge and token passthrough

**Deliverable**: `internal/httpapi/auth.go`, `internal/origin/token.go`.

**Requirements**
- Serve the static routes from the contract: `307` for `/` and `/privacy`,
  `200` for `/healthz`, and `404` for `/v2/_catalog`.
- `GET /v2/` without a bearer token returns `401` with
  `WWW-Authenticate: Bearer realm="https://<host>/token",service="<host>"`;
  with a bearer token it returns `200`.
- `GET /token` forwards to the configured origin token URL with `service`
  rewritten to the origin service, the client `Authorization` header passed
  through, and the origin response returned unchanged.
- A scope whose repository does not start with the configured prefix, or an
  action outside `pull` and `pull,push`, returns `403`.
- Per-IP rate limit on `/token`: 10 requests per second, burst 50, `429` over.

**Verification** — hermetic tests against an `httptest` origin assert the
challenge header, the rewritten `service` parameter, pass-through of
`Authorization`, the `403` cases, and the `429` case.

### T1.2 Push streaming proxy

**Deliverable**: `internal/proxy`, `internal/httpapi/uploads.go`.

**Requirements**
- `POST /v2/<name>/blobs/uploads/` is proxied to the origin; the returned
  `Location` is rewritten to this host and the local session identifier is
  stored against the origin session URL and the repository path.
- A request for a repository outside the configured prefix is refused with `404`
  before any origin call.
- `PATCH` and `PUT` on a local session are streamed to the origin with
  `io.Copy`. No buffering of the body, no temporary files.
- `Content-Length`, `Content-Range`, `Expect: 100-continue`, and
  `Transfer-Encoding` are forwarded.
- After a successful `PUT`, the origin's `Docker-Content-Digest` is compared
  with the requested digest; a mismatch is logged at `error`.
- Sessions expire after 30 minutes and are swept periodically. Losing them on
  restart is acceptable; the client retries.

**Verification** — hermetic tests with an `httptest` origin assert: the
`Location` host is this host; the upstream session URL receives the same bytes
and headers; a multi-request `PATCH` sequence is forwarded one-to-one; a digest
mismatch is logged.

**External check (manual, not part of `make test`)**

```sh
docker login registry.drycc.dev -u drycc -p "$GHCR_PAT"
docker tag alpine:3.20 registry.drycc.dev/drycc/test:dev
docker push registry.drycc.dev/drycc/test:dev
crane digest ghcr.io/drycc/test:dev      # must equal the pushed digest
```

Repeat with `podman push`, `buildx --push`, and `ctr images push`. Record the
client versions and results in the change description.

### T1.3 Upload regression harness

**Deliverable**: `test/` push harness, run by `make test-integration`.

**Requirements**: drives the fake origin through a complete push and asserts
every request the client sent reached the origin in order.

---

## P2 — Manifests, Blob Redirect, Probe

### T2.1 Manifest serving and caching

**Deliverable**: `internal/origin/manifest.go`, `internal/httpapi/manifest.go`.

**Requirements**
- Refuse a repository outside the configured prefix with `404` before any origin
  call.
- Proxy the origin request with the client `Authorization` and `Accept`
  headers preserved.
- Cache by digest indefinitely; cache a tag to digest mapping for 30 seconds.
- Preserve the origin `Content-Type` and `Docker-Content-Digest` on the
  response.
- Never issue a redirect for a manifest request.

**Verification**: hermetic tests assert cache hit behaviour for digest and tag,
that `Accept` is forwarded, and that a manifest response is a `200` and never a
`3xx`.

### T2.2 Probe cache, singleflight, breaker

**Deliverable**: `internal/probe`, `internal/mirror`.

**Requirements**
- `HEAD <blob_base><hex>`: `2xx` is present, `404` is absent, anything else is
  a failed probe and is not cached.
- Present entries are cached indefinitely; absent entries for 10 minutes with a
  10000-entry bound; failed probes are not cached.
- Concurrent probes of one digest issue one upstream request.
- Five consecutive failures on a mirror open its breaker for 30 seconds. While
  open the mirror is skipped and enqueues for it are suppressed. After the
  cooldown it is half-open: one probe is allowed through, and it either closes
  the breaker or reopens it.

**Verification**: hermetic tests assert each rule: five `500` responses suppress
the sixth request; a probe after cooldown closes the breaker on success and
reopens it on failure; 100 concurrent probes produce one upstream request; a
`404` does not trip the breaker; an open breaker suppresses enqueues.

### T2.3 Blob routing

**Deliverable**: `internal/httpapi/blob.go`.

**Requirements**
- Select a group by rules, then an ordered member list by group strategy.
- Reject a digest that is not `sha256:<64 lowercase hex>` with `400`.
- For each non-origin member whose breaker allows a probe, probe; on a present
  result return `307` to `<blob_base><hex>?rid=<trace id>`.
- On an absent result, enqueue a sync job for that digest and target at high
  priority, then continue to the next member. An open breaker suppresses the
  enqueue.
- On `GET`, when the list is exhausted, resolve the origin blob URL with a `GET`
  that does not follow the redirect, capture `Location`, and return it as `307`.
  Cache the signed URL for no more than four minutes.
- On `HEAD`, answer `200` when a mirror has the content and proxy a `HEAD` to
  the origin otherwise; never issue a redirect body or downgrade to `GET`.
- If the origin is unreachable, return `502`.

**Verification**: hermetic tests assert each branch, including that the origin
probe uses `GET` rather than `HEAD`, that a `HEAD` request does not resolve a
signed URL, that the signed URL cache expires, that an invalid digest is `400`,
and that no branch returns `404`.

### T2.4 Byte-path check

**Verification**: after the push in T1.2, `docker pull` through the redirector
succeeds and the process's outbound byte counter stays within the manifest
budget. Do the same for `helm pull oci://registry.drycc.dev/drycc/charts/workflow`,
whose chart archive is a mirrored blob. Record the measured counters in the
change description.

---

## P3 — GeoIP Routing and Multiple Mirrors

### T3.1 GeoIP wiring

**Deliverable**: rule matchers in `internal/rules` using `internal/geoip`.

**Requirements**: the table in T0.3 passes against real databases when present
and against stubs in the hermetic suite.

### T3.2 Group strategies and health

**Deliverable**: `internal/select` strategy implementations, health probing.

**Requirements**
- `primary-fallback` walks members in order skipping unhealthy ones.
- `sticky-round-robin` uses the selection from T0.4.
- Members are mirrors only; the router appends the origin as the final
  candidate.
- A health check issues `HEAD <blob_base>`; any HTTP response counts as
  reachable, a connection error or `5xx` counts as a failure. Checks run on the
  configured interval with the configured failure and recovery thresholds.

**Verification**: with a single mirror in the group, every request selects it;
when its health probe fails, requests fall back to the origin and the log
records the breaker transition.

### T3.3 GeoIP data handling

**Requirements**
- No database file is committed. `scripts/update-geoip.sh` refreshes it using
  `geoipupdate` and credentials from the environment.
- `README.md` carries the MaxMind attribution line required by the data licence.
- The hermetic suite passes with no database present.

**Verification**
```sh
git ls-files | grep -c mmdb    # must print 0
make test
```

---

## P4 — Sync Worker

### T4.1 Queue

**Deliverable**: `internal/sync/queue.go`.

**Requirements**
- One table keyed by `(digest, target)` with `repo`, `status`, `priority`,
  `attempts`, `next_try_at`, `last_error`. `repo` is the repository path from
  the request, recorded at enqueue time.
- Enqueue is idempotent. Claim is a single transaction that marks a row
  running.
- Backoff 10s, 30s, 2m, 10m, 1h. The fifth failure marks the row `dead`.

**Verification**: hermetic tests with a temporary SQLite file assert
idempotency, single-claim under concurrency, the backoff sequence, the `dead`
transition, and that a re-enqueued pair keeps its original `repo`.

### T4.2 S3 writer

**Deliverable**: `internal/sync/s3.go`.

**Requirements**
- One implementation using the AWS SDK client with a configurable endpoint,
  region, bucket, prefix, path style, and credential values or ${VAR} references.
- A target without an `auth` block uses the SDK default credential chain; a
  target with one reads the two named environment variables.
- The object key is `<prefix>sha256/<hex>`; an empty prefix writes at the bucket
  root.
- Always set `ContentLength` from the size the manifest reports.
- Large objects use explicit multipart calls. Do not use the SDK's transfer
  manager.
- Never validate with ETag.
- `--dry-run` prints target, key, and size without writing.

**Verification**: hermetic tests assert the request carries `Content-Length`,
that no chunked transfer is used, that a multipart upload is issued for an
object above the part threshold, that the key includes the configured prefix,
and that `--dry-run` writes nothing. The integration target writes to a local
S3-compatible endpoint from the compose file and reads the object back at the
prefixed key.

### T4.3 Trigger wiring

**Deliverable**: `internal/sync/worker.go`, manifest parsing in `internal/origin`.

**Requirements**
- On a successful manifest `PUT`, parse the manifest, resolve index children
  from the origin, and enqueue every blob for every target.
- On a probe miss, enqueue at high priority.
- Hourly reconciliation enqueues blobs missing from any target for the most
  recent N tags, default 50.
- Upload concurrency defaults to 4; origin request rate defaults to 80 per
  second.

**Verification**: hermetic tests assert the enqueued digest set for a single
manifest and for an index, that a probe miss enqueues, and that reconciliation
enqueues only missing pairs. The integration target asserts a pushed image's
blobs appear in the local S3 endpoint within one minute.

### T4.4 Sync status

**Deliverable**: `signctl sync-status <digest>`.

**Requirements**: prints one line per target with status, attempts, and last
error. Reads the queue read-only.

### T4.5 Manifest and tag backup

**Deliverable**: manifest backup in `internal/sync`, `signctl restore`.

**Requirements**
- On a successful manifest `PUT`, store the raw manifest bytes, its media type,
  and the tag snapshot under the object-storage prefix, on every target.
- Reconciliation stores the same for every tag under the configured prefix,
  including index child manifests by digest.
- Object keys: `<prefix>manifests/sha256/<hex>`, `<prefix>manifests/sha256/<hex>.type`,
  `<prefix>tags/<repo>/<tag>.json`.
- `signctl restore --to <registry>` pushes blobs, then child manifests, then
  the manifest under its tag, in that order.

**Verification**: hermetic tests assert that a manifest `PUT` writes the three
objects, that reconciliation covers an untagged child manifest by digest, and
that restore issues blob uploads before manifest writes. The external check is a
full restore into a scratch registry followed by a digest comparison with an
independent tool; record the result.

---

## P5 — Production Readiness

| Task | Deliverable | Verification |
|---|---|---|
| T5.1 Metrics | Prometheus collectors in `internal/obs` | `/metrics` lists request, probe, breaker, and sync series |
| T5.2 Trace ids | `internal/obs`, redirect `rid` parameter | One pull's log lines share a trace id |
| T5.3 Deployment | `deploy/Caddyfile`, systemd units | Service starts, TLS issued, `/v2/` answers |
| T5.4 Credential separation | Separate system users and environment files | `signpostd` environment contains no cloud credential |
| T5.5 Rollback procedure | `docs/` runbook | Switching DNS back to the previous registry restores service |
| T5.6 Stability notice | `README.md` | Matches the reference project's notice |
| T5.7 Release artifacts | `make build-release`, `Dockerfile`, `Dockerfile.example` | Per-architecture tar.gz with the binaries and `LICENSE`, plus `SHA256SUMS`, on a GitHub release; multi-architecture `ghcr.io/drycc/signpost` image |

---

## Decisions

Recorded so the implementation does not re-litigate them.

- The CI credential changes to an origin token with `write:packages`. The
  hostname and protocol are unchanged, so the token passthrough in T1.1 applies
  as designed.
- Mirrors are object-storage buckets on the sponsored providers, in domestic and
  overseas regions.
- GeoIP is MaxMind GeoLite2. The country database is required; the ASN database
  is optional and is only read when a rule names an ASN.
- Mirrors are addressed through provider-native HTTPS endpoints. No custom
  domain and no CDN are configured.
- An object-storage account opened after a provider's public-endpoint policy
  change cannot use the default domain for data operations. Confirm account age
  before enabling such a target; a provider without that restriction is the
  fallback.

---

## Phase Order

```
P0  config, rules, selection         no network
P1  token, push proxy                highest risk, first external check
P2  manifests, blob redirect, probe  byte path verified here
P3  geoip, mirrors, health
P4  sync worker
P5  production readiness
```

P3 and P4 may run in parallel once P2 passes. Every phase ends with
`make test` green, the design specification updated if it drifted, and the
change description listing the verification that ran and the verification that
was skipped.
