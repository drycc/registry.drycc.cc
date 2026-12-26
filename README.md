# signpost

An OCI distribution index and redirector: it proxies the write path to an
authoritative registry, serves manifests from it, and redirects
content-addressed blob requests to object-storage mirrors. It never stores
image bytes.

Drycc runs it as `registry.drycc.dev`. You can run it for your own hostname.

- Users and CI keep using the same hostname; no address changes.
- Image bytes are carried by the origin registry and by object-storage mirrors,
  never by this service.
- The service only performs token passthrough, manifest serving, push proxying,
  and blob redirects.

## Documentation

| Document | Content |
|---|---|
| [`AGENTS.md`](AGENTS.md) | Repository rules for contributors and agents |
| [`docs/specs/design.md`](docs/specs/design.md) | Architecture, protocol, routing, synchronisation, deployment |
| [`docs/plans/implementation-plan.md`](docs/plans/implementation-plan.md) | Phased tasks with acceptance criteria |
| [`docs/plans/verification-plan.md`](docs/plans/verification-plan.md) | Test layers, phase acceptance, restore drill, client matrix, failure injection |

## Layout

```
cmd/signpostd/      Public entry: token passthrough, push proxy,
                      manifest serving, blob redirect
cmd/syncd/            Copies blobs from the origin to mirrors
cmd/signctl/          Operator CLI: validate, explain, sync-status, restore
cmd/geoipupdate/      Refreshes the MaxMind GeoLite2 Country database
internal/             Implementation packages
scripts/              GeoIP refresh, restore drill and client matrix helpers
configs/              Example configuration (no secrets)
deploy/               Caddyfile, systemd units, integration compose file
docs/                 Design specification and implementation plans
```

## Usage

```sh
make build                     # ./bin/{signpostd,syncd,signctl,geoipupdate}
make build-binary              # static binaries into _dist/
make build-release             # per-architecture tar.gz into _dist/
make test                      # style and unit tests

bin/signctl validate configs/routing.example.yaml
bin/signctl explain 203.0.113.1 drycc/controller
bin/signctl sync-status sha256:...        # queue rows for one digest
bin/signctl list-backup --repo-prefix drycc/
bin/signctl restore --to http://127.0.0.1:5000 --repo-prefix drycc/
```

## Deployment

The service runs as a systemd service on a single host behind Caddy. A release
attaches one archive per architecture (`signpost_<version>_linux_<arch>.tar.gz`,
holding `signpostd`, `syncd`, `signctl`, `geoipupdate` and `LICENSE`) and
`SHA256SUMS`; unpack the archive, install the binaries and use the units in
`deploy/`.

A tag also publishes `ghcr.io/drycc/signpost:<version>` (and `latest`), a
multi-architecture image that supervises `signpostd`, `syncd` and `geoipupdate`
with s6 in one container. Mount `routing.yaml`, `sync.yaml` and the queue
directory, pass the bucket credentials in the environment (or use the compose
stack in `deploy/`), and pin a version tag. For GeoIP routing, also mount a
writable volume at `/var/lib/GeoIP` and pass `MAXMIND_ACCOUNT_ID` and
`MAXMIND_LICENSE_KEY`; the updater refreshes the database in place and
`signpostd` reloads it when the file changes. A command argument runs `signctl`
directly:

```sh
docker run --rm ghcr.io/drycc/signpost:<version> signctl version
```

To build your own image from the release binaries instead:

```sh
make build-binary
docker build -f Dockerfile.example --build-arg TARGETARCH=amd64 -t signpostd:local .
```

## Local full stack

`deploy/docker-compose.yaml` runs the whole loop on one host:

- `rustfs` - object-storage mirror (`:9002` internal S3 API, `:9001` Console)
- `mirror` - public mirror endpoint (`:9000`); it drops the registry credential a client may keep on a same-host redirect
- `registry` + `origin` - a local origin registry and a token stub in front of it (`:5000`)
- `signpostd` - the public entry (`:8080`); it does not mount `sync.yaml` and gets only the queue path and target names from its environment
- `syncd` - the sync worker; `reconcile.interval` in `deploy/compose/sync.yaml` is the scheduled pass
- `signctl` - operator commands under the `tools` profile
- `prometheus` - optional metrics scraper under the `metrics` profile

All services use host networking with loopback addresses, so the redirect target
(`http://127.0.0.1:9000/...`) is reachable by clients on the host and by
signpostd itself.

```sh
cd deploy
cp .env.example .env      # local development credentials
docker compose up -d --build --wait
```

Push and pull:

```sh
mkdir -p /tmp/smoke
printf 'hello\n' >/tmp/smoke/hello
printf 'FROM scratch\nCOPY hello /hello\n' >/tmp/smoke/Dockerfile
docker build -t 127.0.0.1:8080/drycc/smoke:local /tmp/smoke
docker push 127.0.0.1:8080/drycc/smoke:local
docker pull 127.0.0.1:8080/drycc/smoke:local
```

`make test-compose` does the same automatically and also waits for syncd to
mirror the blobs into RustFS, checks the redirect and lists the backup tag.
Docker treats `127.0.0.1` as an insecure registry by default; podman needs
`--tls-verify=false` or an insecure entry in `registries.conf`.

Operator commands:

```sh
docker compose --profile tools run --rm --build signctl validate /etc/signpost/routing.yaml
docker compose --profile tools run --rm --build signctl list-backup --config /etc/signpost/sync.yaml --repo-prefix drycc/
docker compose --profile tools run --rm --build signctl sync-status --config /etc/signpost/sync.yaml sha256:<hex>
```

Metrics: `docker compose --profile metrics up -d`, then Prometheus at
`http://127.0.0.1:9091`; signpostd serves `/metrics` on `127.0.0.1:8080` and
syncd on `127.0.0.1:9190`.

The origin token endpoint is an unsigned stub and the origin registry has no
authentication; keep the stack on loopback. For GeoIP rules, mount a MaxMind
directory at `/var/lib/GeoIP` and add the `geoip` block to the routing file.

## Design Invariants

1. Manifests are never redirected; they are served from the origin.
2. Only content-addressed blobs participate in routing; a mirror only has to
   serve `GET <blob_base><hex>`.
3. The redirector holds no cloud credential; write access exists only in the
   sync worker.
4. Every error path falls back to the origin. Routing never returns `404`.
5. One S3 implementation covers every mirror; provider differences are
   configuration only.

## Stability

`registry.drycc.dev` is a community-maintained free service with **no uptime
SLA**. Beyond serving an OCI Distribution compliant interface, backends, IP
addresses, and endpoints may change at any time to keep the service
sustainable.

If you need availability guarantees or must allow-list domains and IPs, mirror
the images to a location you control instead.

**Do not depend on the implementation details of this service.**

Direct pull path, always available:
`docker pull ghcr.io/drycc/<image>:<tag>`

## GeoIP data

This product includes GeoLite2 data created by MaxMind, available from
https://www.maxmind.com.

The database files are never committed to this repository. The published image
runs `geoipupdate`, which checks MaxMind's `Last-Modified` header at startup
and then every `GEOIP_REFRESH_INTERVAL` (default 24h), downloads only when the
build changed, validates the mmdb, and atomically replaces
`GEOIP_COUNTRY_DB` (default `/var/lib/GeoIP/GeoLite2-Country.mmdb`). Credentials
come from `MAXMIND_ACCOUNT_ID` and `MAXMIND_LICENSE_KEY` in the updater's own
environment file; `signpostd` reloads the routing configuration when the file
changes. The systemd deployment uses `deploy/geoipupdate.service`; the
standalone `scripts/update-geoip.sh` can still refresh both Country and ASN
databases with `geoipupdate`. Without a database the `geoip` and `asn` rule
conditions do not match and traffic falls through to the trailing `MATCH`
rule.

## Reference

The data-plane design follows
[kubernetes/registry.k8s.io](https://github.com/kubernetes/registry.k8s.io)
(Apache-2.0). Ported files keep their upstream copyright headers.

## License

Apache-2.0