# signpost

An OCI distribution index and redirector: it proxies the write path to an
authoritative registry, serves manifests from it, and redirects
content-addressed blob requests to object-storage mirrors. It never stores
image bytes.

Drycc runs it as `registry.drycc.cc`. You can run it for your own hostname.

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
internal/             Implementation packages
scripts/              GeoIP refresh, restore drill and client matrix helpers
configs/              Example configuration (no secrets)
deploy/               Caddyfile, systemd units, integration compose file
docs/                 Design specification and implementation plans
```

## Usage

```sh
make build                     # ./bin/{signpostd,syncd,signctl}
make build-binary              # static binaries into _dist/
make test                      # style and unit tests

bin/signctl validate configs/routing.example.yaml
bin/signctl explain 203.0.113.1 drycc/controller
bin/signctl sync-status sha256:...        # queue rows for one digest
bin/signctl list-backup --repo-prefix drycc/
bin/signctl restore --to http://127.0.0.1:5000 --repo-prefix drycc/
```

## Deployment

The service runs as a systemd service on a single host behind Caddy. A release
attaches static binaries and `SHA256SUMS`; install them and use the units in
`deploy/`.

No container image is published. To run it in a container, build your own image
from the release binaries:

```sh
make build-binary
docker build -f Dockerfile.example --build-arg TARGETARCH=amd64 -t signpostd:local .
```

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

`registry.drycc.cc` is a community-maintained free service with **no uptime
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

The database files are never committed to this repository. An operator
refreshes them with `scripts/update-geoip.sh`, which reads
`MAXMIND_ACCOUNT_ID` and `MAXMIND_LICENSE_KEY` from the environment. Without a
database the `geoip` and `asn` rule conditions do not match and traffic falls
through to the trailing `MATCH` rule.

## Reference

The data-plane design follows
[kubernetes/registry.k8s.io](https://github.com/kubernetes/registry.k8s.io)
(Apache-2.0). Ported files keep their upstream copyright headers.

## License

Apache-2.0