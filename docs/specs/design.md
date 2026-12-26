# signpost Design Specification

Status: draft
Related: `docs/plans/implementation-plan.md`, `AGENTS.md`

---

## 1. Scope

`signpost` is an OCI distribution index and redirector: it proxies the write
path to an authoritative registry, serves manifests from that registry, and
redirects content-addressed blob requests to object-storage mirrors. It never
stores image bytes. Drycc runs it as `registry.drycc.dev`.

Requirements:

1. Users keep the existing hostname for pulls.
2. CI keeps the existing hostname for pushes.
3. Image bytes are carried by the origin registry and by object storage, not by
   this service.
4. No backend failure produces a `404` that the client would not have received
   from the origin.

Out of scope: registry features beyond distribution, application images,
additional registries as redirect targets, and synchronous completion of mirror
writes during a push.

---

## 2. Terms

| Term | Meaning |
|---|---|
| origin | The single authoritative registry. Owns pushes, manifests, tag lists, and the token endpoint. |
| mirror | An object-storage endpoint that serves blob bytes by digest. No token, no signature, permanent URL. |
| redirector | The `signpostd` process behind `registry.drycc.dev`. |
| sync worker | The `syncd` process that copies blobs from the origin to mirrors. |
| probe | `HEAD <blob_base><hex>` against a mirror. |
| group | An ordered candidate set of mirrors plus the origin. |
| rule | A matcher over client address and repository that selects a group. |

---

## 3. Architecture

```
                         +----------------------------------------------+
 docker push ----------->|  registry.drycc.dev  (Caddy -> signpostd)     |
 docker pull ----------->|                                              |
                         |  /token         -> origin token endpoint      |
                         |  /v2/ writes    -> streamed proxy to origin   |
                         |  /v2/ manifests -> proxied from origin        |
                         |  /v2/ blobs     -> rule, probe, 307           |
                         +----------------------------------------------+
                              | push                      | 307 blob
                              v                           v
                        origin registry            +------+------+
                              |                    | mirror      | mirror
                              | sync worker        | (region A)  | (region B)
                              +------------------->+------+------+
```

### Invariants

1. Manifests are never redirected; `signpostd` serves them from the origin.
2. Only content-addressed blobs take part in routing.
3. A mirror's entire contract is `GET <blob_base><hex>` returning the bytes.
4. `signpostd` holds no write credential and no cloud credential.
5. Every error path falls back to the origin. Routing never returns `404`.

---

## 4. Components

### 4.1 signpostd

HTTP entry, token passthrough, push proxy, manifest serving, blob routing.

Not responsible for: storing blobs, issuing tokens, holding cloud credentials.

### 4.2 syncd

Reads blobs from the origin and writes them to every mirror. Owns the task
queue and the bucket credentials.

### 4.3 signctl

Operator CLI: `validate`, `explain`, `sync-status`, `restore`.

---

## 5. HTTP Contract

| Method and path | Behaviour |
|---|---|
| `GET /` | `307` to the configured information page |
| `GET /privacy` | `307` to the configured privacy page |
| `GET /healthz` | `200` |
| `GET /metrics` | `200`, loopback only |
| `GET /v2/`, `GET /v2` | `401` with the realm challenge when no bearer token is present, `200` otherwise |
| `GET /token` | Proxied origin token response |
| `GET /v2/_catalog` | `404` |
| `POST /v2/<name>/blobs/uploads/` | Proxied; `Location` rewritten to this host |
| `PATCH`, `PUT` on an upload session | Streamed to the origin |
| `PUT /v2/<name>/manifests/<ref>` | Proxied; blob set enqueued for sync on success |
| `GET`, `HEAD` on a manifest | Proxied from the origin and cached by digest |
| `GET`, `HEAD` on a blob | Probe, then `307`; origin fallback |
| `GET /v2/<name>/tags/list` | Proxied from the origin |
| Other methods | `405` |

### 5.0 Repository prefix enforcement

The client-facing repository path is the origin path. No mapping is applied.
Every repository path and every token scope must name a repository under one of
`allowed_repository_prefixes`; anything else is refused with `404`, so the
service cannot be used as an open proxy to the origin.

### 5.1 Token passthrough

The origin is the only authority, so `signpostd` issues no tokens.

```
client  GET /v2/
        <- 401 WWW-Authenticate: Bearer realm="https://registry.drycc.dev/token",
                                 service="registry.drycc.dev",
                                 scope="repository:drycc/controller:pull"
client  GET /token?service=registry.drycc.dev&scope=...
        -> signpostd rewrites service to the origin service, forwards the
           client Authorization header, and returns the origin response
```

Constraints:

- The origin token URL comes from configuration and is never built from request
  input.
- `scope` must name a repository under one of `allowed_repository_prefixes`;
  actions are limited to `pull` and `pull,push`. Anything else is `403`.
- `/token` is rate limited per client address.
- `Authorization` is never written to logs.

### 5.2 Push proxy

```
POST  /v2/<n>/blobs/uploads/   -> origin returns a session URL
                               <- Location rewritten to this host
PATCH <local session>          -> looked up, streamed to the origin session
PUT   <local session>?digest=  -> streamed, completed, digest compared
```

- The body is copied with `io.Copy`. No full-body buffering, no temporary file.
- `Content-Length`, `Content-Range`, `Expect: 100-continue`, and
  `Transfer-Encoding` are forwarded unchanged.
- Session records live in memory with a 30-minute expiry. Losing them on
  restart is acceptable.
- The origin's `Docker-Content-Digest` is compared with the requested digest
  after completion; a mismatch is logged at `error`.

### 5.3 Manifest serving

- Forward the client `Authorization` and `Accept` headers.
- Cache responses by digest indefinitely; cache tag to digest mappings for 30
  seconds.
- Preserve the origin `Content-Type` and `Docker-Content-Digest`.
- Never redirect.

### 5.4 Blob routing

```
1. rules.Match(client address, repository) -> group
2. group.Select(client address) -> ordered mirror candidates
   (the router appends the origin as the final candidate)
3. for each mirror candidate whose breaker is closed or half-open:
       if probe(candidate, digest) is present:
           return 307 Location: <blob_base><hex>?rid=<trace id>
       if the probe reports absent:
           enqueue a sync job for this digest and target at high priority
4. origin fallback:
       GET the origin blob without following redirects
       capture Location (a signed URL) and return it as 307
5. origin unreachable, or an origin 5xx on a read path -> 502
```

Probe cache rules:

| Observation | Cache |
|---|---|
| present | indefinitely; content is immutable |
| absent | 10 minutes, bounded to 10000 entries |
| probe failed | not cached; counts toward the breaker |

Concurrent probes of the same digest share one upstream request.

Breaker: five consecutive failures on a mirror open its breaker for 30 seconds.
While open the mirror is skipped, and enqueues for it are suppressed so the
sync queue cannot fill with requests for a backend that is down. After the
cooldown it is half-open: a single probe is allowed through and the rest of its
traffic moves to the next candidate. A successful probe closes it and restarts
the positive cache; a failed one reopens it.

An open breaker never fails a request by itself. The origin remains the final
candidate.

Signed URL cache: the origin's signed blob URL has a short lifetime; cache it
for at most four minutes.

### 5.5 HEAD semantics

A `HEAD` on a blob follows the same selection and probe path as a `GET`, but it
never resolves the origin's signed URL and never returns a redirect body. It
answers `200` when the selected mirror has the content, carrying the mirror's
`Content-Length` and `Content-Type` so a client can skip an upload of a blob it
already holds, and falls back to the origin with a `HEAD` when no mirror does.
The client's request is never downgraded to `GET`.

### 5.6 Digest validation

A blob request must carry a digest of the form `sha256:<64 lowercase hex>`. Any
other value is `400`. The digest is used to build an object key, so it is
validated before it reaches a URL or a bucket name.

### 5.7 Limits

| Limit | Value |
|---|---|
| `/token` per client address | 10 requests/second, burst 50 |
| Mirror probe timeout | 3 seconds |
| Origin request timeout, headers | 2 minutes by default (`origin.header_timeout`, configurable in `routing.yaml` and `sync.yaml`) |
| Origin request timeout, body read | 5 minutes |
| Mirror probe concurrency per mirror | 32 (enforced in the probe cache) |
| Redirect body | Fixed, small |

A request exceeding a timeout fails as a probe failure and the breaker counts
it; a client that cancels its own request is never counted against a mirror.
Traffic is added after the last rule, and never after the origin. Timeouts are configuration. The per-address `/token` rate is fixed at the
documented 10 per second with a burst of 50; the routing file does not carry a
limit block yet.

---

## 6. Origin Protocol Constraints

The origin's protocol behaviour that the implementation depends on:

| Observation | Consequence |
|---|---|
| `GET /v2/` and manifest requests without `Authorization` return `401` with a bearer challenge | `signpostd` must present a real origin token; a synthetic trace-only token is not usable |
| An anonymous token is issued by the origin token endpoint without credentials | Public images need no stored credential |
| `GET` on a blob returns `307` to a signed URL with a short expiry | The fallback path must resolve the URL with a `GET`, not a `HEAD` |
| `HEAD` on a blob returns `200` without a redirect | `HEAD` proves existence but does not yield the signed URL |
| A `HEAD` request to the origin root returns `405` | Health checks must use `GET` |

Verification of these constraints belongs to an opt-in harness guarded by
`GHCR_PAT`; it is not part of the hermetic suite.

---

## 7. Mirror Contract

A mirror satisfies one operation:

```
GET|HEAD <blob_base><hex>  ->  200 present, 404 absent
```

- No authentication, no signature, permanent URL.
- Does not understand OCI; accepts no pushes; serves no manifests.
- Artifact agnostic: an image layer and a Helm chart archive are both just
  content-addressed blobs and are served the same way.
- Key layout is `<prefix>sha256/<hex>` without a colon, avoiding URL
  normalisation differences between CDNs. The prefix is per target and may be
  empty; it is set when a bucket also holds content owned by something else.
  The matching `blob_base` ends with `<prefix>sha256/`.
- Supports range requests.

### Access model

A mirror is public read by key and its URLs are permanent. This is deliberate,
not an omission:

- The content address is the capability. A URL names `sha256:<hex>`; clients
  verify the digest, so a wrong or tampered object is rejected by the client.
  The reference project states the same boundary: clients must trust the
  redirector and the source registry, not the buckets.
- Every mirrored blob is public content. Content that must not be readable
  without a credential is never mirrored: it is served from the origin's signed
  URL. The origin fallback is the only expiring URL in the system, and its
  cached lifetime is capped at four minutes.
- Expiry, signing or referer checks are never added to a mirror URL. A
  per-request signature fragments shared caches (and a cache that ignores the
  signature serves the same bytes to everyone), and presigning requires the
  redirector to hold a cloud credential, which the safety invariants forbid.
- Bandwidth abuse is controlled at the edge: rate limits and a CDN in front of
  the bucket, never by shortening the URL's life.

A repository that is not public is pinned to the origin by rule, and its blobs
are never enqueued for a mirror. A target-level `public` flag can replace the
rule when a deployment needs it; until then the rule is the control.

### Endpoint requirements

| Requirement | Reason |
|---|---|
| Public read by key | The redirector carries no credentials |
| Range requests supported | Clients fetch layers in parallel and resume |
| Bucket listing denied | Keys are content addresses and must not be enumerable |
| Provider-native HTTPS endpoint | No certificate or custom domain to operate |

ListBucket is denied to public readers; the operator credentials used by
`signctl restore` and the restore drill may list the backup prefix, which is
how the tag snapshots are discovered.

A mirror may be fronted by a CDN later; if one is introduced, it must exclude
the `rid` query parameter from the cache key, cache blobs with a long TTL, and
fetch from the object store's internal endpoint on a miss.

---

## 8. Routing

### 8.1 Configuration shape

`configs/routing.yaml` holds URLs and rules. It contains no secrets.

```yaml
info_url: https://github.com/drycc/signpost
privacy_url: https://www.linuxfoundation.org/privacy

origin:
  registry: https://ghcr.io
  token_url: https://ghcr.io/token
  allowed_repository_prefixes:
    - drycc/
    - drycc-addons/
  signed_url_ttl: 4m
  header_timeout: 2m

mirrors:
  aliyun_cn:
    blob_base: https://drycc-blobs-cn-hz.oss-cn-hangzhou.aliyuncs.com/sha256/
    weight: 50
  tencent_cn:
    blob_base: https://drycc-blobs-cn-gz.cos.ap-guangzhou.myqcloud.com/sha256/
    weight: 50
  aws_us:
    blob_base: https://drycc-blobs-us.s3.us-east-1.amazonaws.com/sha256/
    weight: 70
  tencent_sg:
    blob_base: https://drycc-blobs-sg.cos.ap-singapore.myqcloud.com/sha256/
    weight: 30

groups:
  domestic:
    strategy: sticky-round-robin
    members: [aliyun_cn, tencent_cn]
  overseas:
    strategy: sticky-round-robin
    members: [aws_us, tencent_sg]

rules:
  - match: {ip_cidr: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]}
    target: origin
  - match: {geoip: CN}
    target: domestic
  - match: MATCH
    target: overseas

health:
  interval: 30s
  timeout: 3s
  failures: 3
  recover: 2

probe:
  ttl_missing: 10m
  max_missing_entries: 10000
  breaker_threshold: 5
  breaker_cooldown: 30s

geoip:
  country_db: /var/lib/GeoIP/GeoLite2-Country.mmdb
  asn_db: /var/lib/GeoIP/GeoLite2-ASN.mmdb
```

### 8.2 Rules

- Ordered; the first match wins. `MATCH` must be last and validation rejects a
  document without it.
- Rules apply to blob routing only.
- Matchers:

| Matcher | Semantics |
|---|---|
| `repo_prefix` | Repository name prefix |
| `geoip` | List of country or region codes |
| `asn` | List of autonomous system numbers |
| `ip_cidr` | List of CIDR blocks, matched through a radix trie |
| `MATCH` | Always true |

- At most two database lookups per request: one country, one ASN.
- Rules are compiled into a decision function at load time.
- `repo_prefix` matches the repository path as the client sends it, which is
  also the origin path. It exists to pin a repository to the origin when a
  client turns out not to follow redirects; charts are not special-cased and
  mirror like any image.

### 8.3 Group strategies

Group members are mirrors only. The origin is appended as the final candidate
by the router, so a group never lists it and never needs a weight for it.

`primary-fallback` walks members in order, skipping unhealthy ones.

`sticky-round-robin` uses weighted rendezvous hashing:

```
for m in healthy members:
    u = hash64(client address || m.name) / 2^64
    score = m.weight / -ln(u)
pick the maximum score
```

Properties: stateless and stable across restarts; removing a member remaps only
the clients that used it; weights are honoured.

### 8.4 Failure handling

| Condition | Behaviour |
|---|---|
| GeoIP database missing or unreadable | geoip and asn conditions do not match; rules fall through to `MATCH` |
| GeoIP database replaced by the updater | `signpostd` detects the change and reloads routing; a failed reload keeps the previous database |
| Rule list without `MATCH` | Configuration rejected at load |
| Every mirror probe fails or is absent | Fall back to the origin |
| Origin unreachable | `502` with an explicit error body; log at `error` |
| Reload failure | Keep the previous configuration; log at `error` |

---

## 9. Synchronisation

### 9.1 Triggers

| Trigger | Origin of the event | Purpose |
|---|---|---|
| Manifest write | Successful `PUT` on a manifest | Mirror a release promptly |
| Probe miss | A blob request finding the digest absent on a mirror | Mirror what is actually pulled |
| Reconciliation | Hourly scan of recent tags | Recover missed events |

All three write to the same idempotent queue.

### 9.2 Queue

A single local SQLite file owned by one process.

```sql
CREATE TABLE IF NOT EXISTS sync_jobs (
  digest      TEXT    NOT NULL,
  repo        TEXT    NOT NULL,
  target      TEXT    NOT NULL,
  kind        TEXT    NOT NULL DEFAULT 'blob',  -- blob | manifest
  tag         TEXT    NOT NULL DEFAULT '',      -- set on tagged manifest jobs
  status      TEXT    NOT NULL DEFAULT 'pending',
  priority    INTEGER NOT NULL DEFAULT 1,
  attempts    INTEGER NOT NULL DEFAULT 0,
  next_try_at INTEGER NOT NULL DEFAULT 0,
  last_error  TEXT,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (digest, target, tag)
);
CREATE INDEX IF NOT EXISTS idx_ready
  ON sync_jobs(status, next_try_at, priority DESC);
```

`repo` is the repository path from the request, recorded when the job is
enqueued so the worker can fetch the blob by digest without any further lookup.
`kind` distinguishes a blob copy from a manifest backup, and `tag` carries the
tag whose snapshot a manifest job writes; it is part of the primary key so two
tags that point at one digest each keep their own snapshot row. A manifest job
for an index enqueues one job per child manifest; a job for an image manifest
enqueues its blobs. Enqueue is idempotent for a live row and revives a `dead`
row, keeping the repository recorded first.

- Enqueue is `INSERT ... ON CONFLICT (digest, target) DO NOTHING`.
- Claim is a single transaction that marks rows running.
- Failure increments `attempts` and schedules a retry after 10s, 30s, 2m, 10m,
  or 1h. The fifth failure marks the row `dead`.

### 9.3 Worker

```
for each claimed job (digest, repo, target):
    if HEAD <target.blob_base><hex> is 200: mark done; warm the probe cache
    read the blob from the origin as a stream using the stored repo path
    write to <target.bucket>/<prefix>sha256/<hex> with an explicit Content-Length
    mark done; warm the probe cache
```

Constraints:

- Set `ContentLength` explicitly on every write.
- Do not use the SDK transfer manager.
- Do not validate with ETag; the digest is the only identity.
- Global upload concurrency defaults to 4; origin request rate defaults to 80
  per second. The claim loop keeps claiming while jobs are in flight and is
  bounded by a slot per upload, so one slow target does not stop the others.
- Pull tokens are cached until shortly before the origin expires them, and a
  401 from the origin drops the cached token and retries once.
- Targets retry independently. A dry run reports what it would do and leaves
  the queue row running, so the next real start releases it.
- The redirector's probe cache lives in a different process, so the worker's
  "warm the probe cache" step only helps an embedded worker; a probe miss
  recorded by the redirector is re-probed after `probe.ttl_missing` (10
  minutes) once the blob is in the bucket.

### 9.4 Reconciliation

Hourly: list tags for repositories under the configured prefix, take the most
recent N tags (default 50), resolve each manifest and its index children, and
enqueue any blob missing from any target at low priority.

### 9.5 Manifest and tag backup

Blobs are already content-addressed in object storage. What the origin alone
holds is the manifest bytes and the tag to digest mapping, so those are mirrored
too, under the same prefix:

```
<prefix>manifests/sha256/<hex>        raw manifest bytes, index or image manifest
<prefix>manifests/sha256/<hex>.type   the Content-Type used when it was fetched
<prefix>tags/<repo>/<tag>.json        {"digest":..., "mediaType":..., "updated":...}
```

Written on two paths: when a manifest `PUT` succeeds, and during reconciliation
for every tag under the configured prefix. The `PUT` path does not write object
storage itself: `signpostd` enqueues a manifest job and `syncd` performs the
write, because `signpostd` must not be able to read a cloud credential. An index's child manifests are stored
by digest as well, because they are manifests, not blobs.

The same target list is used as for blobs: manifests and tag snapshots are
written to every mirror. The total is a few megabytes, so redundancy across
providers costs nothing and makes any surviving provider sufficient for a
restore. These keys are recovery data; clients never request them.

Restore pushes the backed-up content into any OCI Distribution compliant
registry, in dependency order: blobs, then child manifests deepest first, then
the index or image manifest under its tag. Tag discovery lists the
`tags/` prefix, which is allowed for the operator credentials the drill uses;
public access to a bucket still denies listing and reads by key only. A registry rejects a manifest whose blobs are
missing, so the order is mandatory. `signctl restore` performs this and
takes the target registry as an argument.

Manifest bytes are pushed unchanged, so the digest survives the move and
references pinned by digest keep working. A target that rewrites manifests
would break that, which is why the drill compares digests instead of only
checking that a pull succeeds. A target that requires repositories to exist
before a push gets them created by the restore command.

Limits: a manifest that was never tagged is recoverable only if the push path
stored it; a tag created after the last reconciliation is missing until the next
one. Signature and attestation manifests are covered only if reconciliation
walks every tag.

A restore drill is required, not optional: the backup counts as verified only
after a full restore into a scratch registry and a digest comparison performed
with an independent tool.

---

## 10. Configuration and Credential Separation

| File | Content | Credentials |
|---|---|---|
| `routing.yaml` | Origin, mirror URLs, groups, rules, health, probe, geoip paths | None |
| `sync.yaml` | Targets (endpoint, region, bucket, credentials), queue path, limits | Literals or `${VAR}` references |
| Environment | Values for a target's `${VAR}` references, origin read token | Yes |
| `geoipupdate` environment | MaxMind account ID and license key | Yes |

`signpostd` runs as a system user whose environment contains no cloud or
MaxMind credential and never opens `sync.yaml`. It receives only the queue path
and the target names from its own environment (`SYNC_QUEUE_PATH`,
`SYNC_TARGETS`). `syncd` runs as a different user, reads `sync.yaml`, and
resolves each credential: a literal string is used as it is, `${NAME}` is read
from its own environment. A `sync.yaml` that holds literals is mode 0600 owned
by syncd's user. `geoipupdate` runs as a third user with the MaxMind
credentials and writes only the GeoIP database; `signpostd` watches that file
and reloads the routing configuration when it changes.

---

## 11. Object Storage

One implementation of the S3 protocol covers every mirror. Provider differences
live in configuration:

```yaml
targets:
  aliyun_cn:
    endpoint: https://s3.oss-cn-hangzhou.aliyuncs.com
    region: cn-hangzhou
    bucket: drycc-blobs-cn-hz
    prefix: registry/
    path_style: false
    auth:
      access_key: ${ALIYUN_ACCESS_KEY_ID}
      secret_key: ${ALIYUN_ACCESS_KEY_SECRET}
  aws_us:
    endpoint: https://s3.us-east-1.amazonaws.com
    region: us-east-1
    bucket: drycc-blobs-us
    prefix: registry/
    path_style: false
```

A target without an `auth` block uses the SDK default credential chain, which is
correct when the worker runs under an instance role on that provider. A target
with an `auth` block resolves both values when the worker starts: a literal
string is used as it is, and a `${NAME}` reference that occupies the whole
value is read from the worker's environment and is an error when unset. Partial
interpolation and the unbraced `$NAME` form are not supported. The reference is
resolved by `syncd` only, so a configuration file can be validated without the
credentials.

Constraints that apply to every provider:

1. The object key is `<prefix>sha256/<hex>`. `prefix` may be empty; a non-empty
   prefix ends with `/` and has no leading `/`. The mirror's `blob_base` in the
   routing file ends with the same `<prefix>sha256/`.
2. `Content-Length` is set explicitly; chunked transfer is never used.
3. Multipart uploads use explicit calls, never the SDK transfer manager.
4. ETag is never used for validation.
5. Public read is by key only; `ListBucket` is denied.
6. A provider that requires a custom domain for data operations is configured
   with that domain as its endpoint.

---

## 12. Observability

Logs are structured JSON. Fields: timestamp, level, message, trace id, method,
path, request kind, matched rule, group, backend, probe result, status, bytes,
duration.

Trace id precedence: a 32-hex `Authorization` bearer value, then `traceparent`,
then a generated value. It is returned in `X-Request-Id` and appended to
redirect targets as `rid`.

Metrics: request counts by method, kind, rule, backend and status; probe counts
and duration by backend; breaker state by backend; queue depth by status; sync
bytes and duration by target. `signpostd` serves them on `/metrics`, bound to the
loopback peer. `syncd` has no public listener; it serves its own series only when
`METRICS_ADDR` names a loopback address.

Alerts: origin error ratio above one percent over five minutes; any breaker open
for more than five minutes; any `dead` job; probe miss ratio above thirty
percent.

---

## 13. Deployment

```
Caddy (443, ACME)  ->  signpostd (127.0.0.1:8080)
                   ->  syncd (no listener)
```

- One host. The service handles index traffic only, so a small instance is
  sufficient.
- `deploy/docker-compose.yaml` runs the same components locally with RustFS as
  the mirror: it is a development stack with a token stub and an
  unauthenticated origin, not a production deployment.
- Separate system users and environment files for `signpostd` and `syncd`.
- The hostname has a short DNS TTL so a failure can be redirected to the
  previous registry.
- The README states the stability notice and the direct origin pull path.

### Failure modes

| Failure | Effect | Recovery |
|---|---|---|
| `signpostd` down | All pulls and pushes fail | Repoint DNS to the previous registry |
| Origin down | Manifests and pushes fail; mirrored blobs remain available | Restore the origin; if that is not possible, `signctl restore --to <new registry>` rebuilds it and the origin entry is repointed |
| One mirror down | Breaker opens; traffic falls back | Automatic |
| `syncd` down | New releases are not mirrored; pulls fall back to the origin | Restart; the queue resumes |

---

## 14. Testing

| Layer | Content | Dependency |
|---|---|---|
| Unit | Rules, selection, probe cache, breaker, manifest parsing, `Location` rewriting, queue transitions, configuration validation | None |
| Integration | Fake origin and a local S3-compatible endpoint through the compose file | Docker |
| External | Real origin: pull by tag and digest, index resolution | `GHCR_PAT`, skipped when unset |
| Manual | docker, containerd, podman, helm OCI, buildkit | Real hosts |

The unit suite is hermetic and is the only suite `make test` runs.

---

## 15. Decisions

- The CI credential changes to an origin token with `write:packages`; the
  hostname and protocol are unchanged.
- Mirrors are object-storage buckets on the sponsored providers, in domestic and
  overseas regions.
- GeoIP uses MaxMind GeoLite2, the database most open-source tooling targets.
  The country database is required; the ASN database is optional and is used
  only when a rule names an ASN. Database files are never committed, and the
  attribution line in `README.md` is required by the data licence.
- Mirrors are reached through provider-native HTTPS endpoints. No custom domain
  and no CDN are configured.
- An object-storage account opened after a provider's public-endpoint policy
  change cannot use the default domain for data operations. Confirm account age
  before enabling such a target; a provider without that restriction is the
  fallback.

---

## Appendix A: Reference Project

`kubernetes/registry.k8s.io` (Apache-2.0) is the semantic reference for the data
plane. Reusable parts, with copyright headers preserved:

| Path | Use |
|---|---|
| `pkg/net/cloudcidrs/` | Cloud provider address ranges mapped to regions |
| `pkg/net/cidrs/triemap.go` | CIDR rule matching |
| `pkg/net/clientip/clientip.go` | Client address extraction behind proxies |
| `cmd/archeio/internal/app/upstream.go` | Existence cache, singleflight, breaker |
| `cmd/archeio/internal/app/buckets.go` | Per-backend existence cache |
| `cmd/geranos/` | Blob copy loop, digest deduplication, rate limiting |

Not reusable: the trace-only token, the `tags/list` `child` repository listing,
and the colon-bearing object key layout.

## Appendix B: Stability Notice

The README carries a notice stating that the service is community maintained
with no SLA, that endpoints and backends may change, that users needing an
allow-list or availability guarantee should mirror to a location they control,
and that implementation details must not be depended on.
