# signpost — Agent Instructions

> This repository is standalone infrastructure, not a Drycc Workflow component.
> It does not follow the component chart, release, or CI conventions, and it
> does not use the component build variables. The general discipline in
> `../workflow/AGENTS.md` (language, design, testing) applies as guidance;
> the component-specific CI structure does not. Update this file in the same
> commit that changes these rules.

## Project Purpose

`signpost` is an OCI distribution index and redirector. It proxies the write
path to an authoritative registry, serves manifests from it, and redirects
content-addressed blob requests to object-storage mirrors. It never stores
image bytes itself.

Drycc runs it as `registry.drycc.dev`. Anyone can run it for their own hostname.

## Project Structure

```
signpost/
  cmd/signpostd/        Public HTTP entry: token passthrough, push proxy,
                          manifest serving, blob redirect
  cmd/syncd/              Copies blobs from the origin to mirrors
  cmd/signctl/            Operator CLI: validate, explain, sync-status, restore
  cmd/geoipupdate/        Refreshes the MaxMind GeoLite2 Country database
  Dockerfile              Published image: s6 supervision of signpostd + syncd
                            + geoipupdate
  docker/root/            s6 service definitions and entrypoint for that image
  internal/config/        YAML load, validate and compile; SIGHUP reload
  internal/rules/         Routing rules compiled into a decision function
  internal/geoip/         mmdb handle and GeoLite2 updater for the rule matchers
  internal/origin/        Origin client: token endpoint, manifests, signed blob URLs
  internal/mirror/        Mirror abstraction: blob_base plus HEAD probe
  internal/probe/         Existence cache, singleflight, circuit breaker
  internal/select/        Weighted rendezvous hashing and health filtering
  internal/proxy/         Push streaming proxy, Location rewrite, upload sessions
  internal/httpapi/       /v2 routing and handlers
  internal/sync/          Local task queue, worker, S3 writer
  internal/obs/           slog setup, metrics, trace ids
  configs/                Example configuration (no secrets)
  deploy/                 Caddyfile, systemd units, the local full-stack compose
                            file with its images and configs, and the integration
                            compose file
  docs/specs/             Design specification
  docs/plans/             Implementation plans
  test/                   Fixtures and the opt-in external harness
```

## Code Style

- `gofmt` and `goimports` clean; `make test-style` fails on any unformatted file.
- Package names are single lower-case words. No `util`, `common`, `helpers`, or
  `types` packages; put a helper in the package that uses it.
- Return errors; do not panic outside `main`. Wrap with `%w`. Use sentinel
  errors only where a caller must branch, and prefer `errors.Is` on them.
- `context.Context` is the first parameter of anything doing I/O.
- Logging uses `log/slog` with structured fields. Never log `Authorization`,
  cookies, or any credential.
- No cgo. `CGO_ENABLED=0 go build ./...` must succeed.
- Comments explain why a rule exists, not what the line does. English only.

## Safety Invariants

These are release-blocking. A change that violates one is not merged.

- `signpostd` must not be able to read cloud credentials. Only `syncd`
  receives write credentials, through its own environment file and its own
  system user. `sync.yaml` may hold credentials as literals or `${VAR}`
  references and is readable only by syncd's user; `signpostd` receives only
  the queue path and target names through its own environment.
- The origin token endpoint is taken from configuration and never built from
  request input. A malformed or unexpected upstream is an error, not a rewrite.
- `/token` forwards only scopes naming a repository under an allowed repository
  prefix and only the `pull` and `pull,push` actions. Everything else is `403`.
- Manifests are never redirected. They are served by `signpostd` from the
  origin.
- Blob routing never produces `404`. A `404` is only ever the origin's own
  response; a routing failure falls back to the origin and, if the origin is
  unreachable, returns `502`.
- Blob paths never buffer a whole object in memory. Push and sync use streaming
  copies.
- The published image supervises `signpostd`, `syncd` and `geoipupdate` with
  s6 as three different users. Its entrypoint keeps bucket credentials in a
  syncd-only file and MaxMind credentials in a geoipupdate-only file, and
  clears both from the supervisor environment, so `signpostd` still cannot
  read them.
- `routing.yaml` contains no credentials. Bucket credentials live in
  `sync.yaml` as literals or `${VAR}` references, or in syncd's environment; a
  `sync.yaml` that holds literals is mode 0600 owned by syncd's user.
- Mirrors are probed with `HEAD` before a redirect. A redirect is only issued
  for content the probe confirmed.
- The origin is the last candidate in every group and is never removed from the
  selection list. An open breaker never fails a request; it only removes a
  mirror.
- A probe reports present, absent, or failed. Only `404` is absent, only `2xx`
  is present, and only network errors, `5xx`, and `429` count toward the
  breaker. Other `4xx` responses do not open the breaker.
- `GET` resolves the origin's signed URL; `HEAD` does not. A `HEAD` request is
  never downgraded to `GET`.
- A mirror's open breaker suppresses sync enqueues for that mirror.
- Blob digests are validated as `sha256:<64 lowercase hex>` before being used
  in a URL.
- Push and sync streams are bounded by a read deadline and never by the client's
  total size.
- Buckets deny `ListBucket`. Public read is by key only; keys are content
  addresses.
- Mirrors carry public content only. Content that must not be readable without
  a credential is never mirrored; it is served from the origin's signed URL.
  Mirror URLs are permanent and unsigned by design: the digest is the
  capability. Expiry, signing or referer checks are never added to a mirror
  URL; bandwidth abuse is controlled at the edge, not by URL lifetime.

## Design and Simplicity

- Reference implementation: `kubernetes/registry.k8s.io` (Apache-2.0). It is a
  semantic reference, not a local style guide. Port
  `pkg/net/cloudcidrs`, `pkg/net/cidrs/triemap.go`,
  `pkg/net/clientip/clientip.go`, and the existence-cache, singleflight and
  breaker logic in `cmd/archeio/internal/app/upstream.go`, keeping the
  upstream copyright headers.
- Do not port the parts of that project that assume a different origin: the
  trace-only token, the `tags/list` `child` repository listing, and the
  `sha256:<digest>` object-key layout.
- One S3 implementation covers every mirror. Provider differences live in
  configuration (`endpoint`, `region`, `bucket`, `path_style`); there is no
  per-provider code path.
- Do not add a web framework, an ORM, a state-machine library, or
  `s3manager`. The standard library and the AWS SDK's client type are enough.
- The sync queue is a local SQLite WAL file owned by one process. It is a
  single-writer local store, not a shared service; do not replace it with a
  database server, and do not add a second table for derived state.
- No speculative fields, lifecycle states, compatibility envelopes, or
  extension points. Add them when a requirement exists, in the commit that
  introduces the requirement.

## Configuration Conventions

- `configs/routing.yaml` and `configs/sync.yaml` are separate files with
  separate readers. Routing holds URLs and no secrets. Sync holds bucket
  coordinates and optionally credentials, as literals or `${VAR}` references;
  signpostd reads only routing.yaml and its own environment.
- Unknown YAML keys are an error. Decode with known-field enforcement.
- The last rule entry must be `MATCH`. Validation rejects a document that
  lacks it and reports the offending index.
- A failed reload keeps the previous configuration and logs at `error`. A
  process never starts with an invalid configuration.
- `blob_base` values end in `/`. The redirector concatenates the digest hex; it
  never rewrites a path.
- Object keys are `<prefix>sha256/<hex>`. The prefix is per target and may be
  empty; it is set when a bucket also holds content owned by something else. A
  non-empty prefix ends with `/` and has no leading `/`, and the mirror's
  `blob_base` ends with the same `<prefix>sha256/`.
- The client repository path is the origin path; there is no mapping. Every
  repository path and every token scope must name a repository under one of
  `allowed_repository_prefixes`. Anything else is refused, so the service is
  not an open proxy to the origin.
- Mirrors are artifact agnostic. A Helm chart archive mirrors exactly like an
  image layer; `repo_prefix` is an escape hatch, not the mechanism for charts.
- Manifests and tag snapshots are mirrored under the same object-storage prefix
  as blobs, so the registry can be rebuilt without the origin. The restore path
  is verified by a drill into a scratch registry; an untested backup is not a
  backup.
- GeoIP uses MaxMind GeoLite2. Database files are never committed; the README
  carries the attribution line the data licence requires. `geoipupdate` reads
  its credentials from the environment, checks the remote `Last-Modified`
  before downloading, validates the new mmdb, replaces the file atomically and
  keeps no old copy. A missing database makes geoip rules fall through to
  `MATCH`; `signpostd` reloads when the database file changes.
- Mirrors are addressed by provider-native HTTPS endpoints. A mirror entry holds
  a URL only; credential values or `${VAR}` references live in the sync
  configuration.

## HTTP Contract

| Request | Response |
|---|---|
| `GET /` | `307` to `info_url` |
| `GET /privacy` | `307` to `privacy_url` |
| `GET /healthz` | `200` |
| `GET /metrics` | `200`, bound to loopback only |
| `GET /v2/`, `GET /v2` | `401` with the realm challenge, or `200` when a bearer token is present |
| `GET /token` | Proxied origin token response |
| `GET /v2/_catalog` | `404` |
| `POST /v2/<name>/blobs/uploads/` | Proxied, with `Location` rewritten to this host |
| `PATCH`, `PUT` on an upload session | Streamed to the origin |
| `PUT /v2/<name>/manifests/<ref>` | Proxied; blob set enqueued for sync after success |
| `GET`, `HEAD` on a manifest | Proxied from the origin and cached by digest |
| `GET`, `HEAD` on a blob | Probed mirror redirect, origin fallback |
| `GET /v2/<name>/tags/list` | Proxied from the origin |
| Any other method | `405` |

## Testing

- Unit tests are mandatory for new logic: rule matching, hashing, probe cache,
  breaker transitions, manifest parsing, `Location` rewriting, queue
  transitions, configuration validation.
- Tests are hermetic. Fakes are `httptest` servers and `t.TempDir()` SQLite
  files. Nothing in `make test` reaches the network, a package manager, or a
  real registry.
- The integration target is a separate make target and never runs as part of
  `make test`. The local full-stack smoke (`make test-compose`) needs docker and
  is manual; it never runs as part of `make test`.
- The restore target rebuilds a registry from object storage and verifies every
  digest with an independent tool. It is a separate make target, uses the
  object-storage credentials, and is required before release.
- Any test that needs the real origin is guarded by `GHCR_PAT` and skipped when
  it is unset. Report skipped external checks explicitly.
- Client compatibility (docker, containerd, podman, helm OCI, buildkit) is
  manual. Record the result in the change description; do not claim it ran
  when it did not.
- The full verification matrix, including the restore drill and the failure
  injection cases, is in `docs/plans/verification-plan.md`.

## Build and Test Commands

```sh
make build              # ./bin/{signpostd,syncd,signctl,geoipupdate}
make build-binary       # static binaries for linux/amd64 and linux/arm64 into _dist/
make build-release      # per-architecture tar.gz with the binaries and LICENSE
make test-style         # gofmt check + golangci-lint
make test-unit          # go test ./... with -race
make test               # test-style + test-unit
make test-integration   # integration tests; not part of `make test`
make test-compose       # local full stack smoke; needs docker compose
make test-restore       # restore drill; needs object-storage credentials
make test-clients       # manual client compatibility matrix
make test-external      # real-origin checks; skipped without GHCR_PAT
```

Target names are stable so CI and humans share one interface. Tests run with
the locally installed Go toolchain; there is no required development container.

## CI

GitHub Actions, under `.github/workflows/`:

| Workflow | Trigger | Purpose |
|---|---|---|
| `test.yml` | push, pull request | style and unit tests, both architectures |
| `integration.yml` | push, pull request | fake origin |
| `release.yml` | tag | per-architecture tar.gz and a GitHub release |
| `image.yml` | tag, manual | multi-architecture `ghcr.io/drycc/signpost` image |
| `restore-drill.yml` | manual, weekly schedule | restore drill with bucket credentials |

Only `restore-drill.yml` uses cloud credentials, and only from repository
secrets. `image.yml` uses the repository `GITHUB_TOKEN` with `packages: write`
and publishes only the container image.

## Release

A tag builds static binaries, packages them into one
`signpost_<version>_linux_<arch>.tar.gz` per architecture with `LICENSE`, and
attaches the archives and `SHA256SUMS` to a GitHub release. The same tag
publishes `ghcr.io/drycc/signpost:<version>` and `latest`, a multi-architecture
image that runs `signpostd`, `syncd` and `geoipupdate` under s6 in one
container (Gitea's docker/root pattern). The systemd deployment remains
supported.

The four binaries are independent. `signpostd` and `syncd` are the server-side
daemons; `geoipupdate` refreshes the MaxMind database; `signctl` is the
operator tool and can be run anywhere.

## Dependencies

- Go 1.27, matching the sibling repositories (`github.com/drycc/builder`,
  `controller-sdk-go`, `workflow-cli`, `pkg`). Module path is
  `github.com/drycc/signpost`.
- `aws-sdk-go-v2` (S3 client and signer).
- `oschwald/maxminddb-golang/v2` (mmdb lookups).
- `modernc.org/sqlite` (pure Go, no cgo).
- `prometheus/client_golang`, `gopkg.in/yaml.v3`.

Standard library first. A new dependency needs a reason in the change
description.

## Environment

| Variable | Consumer | Purpose |
|---|---|---|
| `ROUTING_CONFIG` | `signpostd` | Path to `routing.yaml` |
| `SYNC_CONFIG` | `syncd` | Path to `sync.yaml`; may hold credentials, mode 0600 |
| `SYNC_QUEUE_PATH` | `signpostd` | Path to the sync queue; enables enqueueing |
| `SYNC_TARGETS` | `signpostd` | Comma-separated sync target names for manifest enqueues |
| `ORIGIN_USERNAME`, `ORIGIN_PAT` | `syncd` | Origin read credential for mirroring; unset for anonymous pulls |
| `LISTEN_ADDR` | `signpostd` | Defaults to `127.0.0.1:8080` |
| per-target `${VAR}` variables named in `sync.yaml` | `syncd` | Credentials referenced from a target's `auth` block |
| `AWS_*` | `syncd` | Default credential chain for targets without an `auth` block |
| `GEOIP_COUNTRY_DB`, `GEOIP_ASN_DB` | `signpostd` | Override database paths from the routing file |
| `GEOIP_COUNTRY_DB`, `GEOIP_REFRESH_INTERVAL` | `geoipupdate` | Database destination (default `/var/lib/GeoIP/GeoLite2-Country.mmdb`) and check interval (default 24h) |
| `MAXMIND_ACCOUNT_ID`, `MAXMIND_LICENSE_KEY` | `geoipupdate` | MaxMind download credentials; missing values disable updates without stopping the service |
| `METRICS_ADDR` | `syncd` | Optional loopback address for the sync metrics endpoint |

## Out of Scope

Recording these keeps the boundary explicit; none of them has a design here.

- Registry features beyond distribution: garbage collection, tag indexing,
  multi-tenant authorization.
- Application images: those live in the per-cluster registry, not here.
- Additional registries as redirect targets.
- Synchronous completion of mirror writes during a push.