# Rollback runbook

The service is community maintained with no SLA. When it must step out of the
way, the fastest safe action is to send clients straight to the origin.

## 1. Decide the scope

| Symptom | Action |
|---|---|
| `signpostd` down or failing health checks | Repoint DNS to the previous registry |
| Origin down, mirrored blobs still served | Keep DNS; pulls that hit a mirror keep working, manifests fail |
| One mirror failing | Do nothing; its breaker opens and traffic falls back |
| `syncd` down | Restart it; the queue resumes. Pulls fall back to the origin meanwhile |
| Bad routing or configuration release | `systemctl reload signpostd` with the previous file, or restart |

## 2. Repoint DNS

The hostname (`registry.drycc.dev`) has a short TTL so this is a minutes-scale
action.

1. Set the hostname's A/AAAA record to the origin registry
   (`ghcr.io`, which serves the same repositories under the same paths).
2. Wait for the TTL to expire and confirm with a client outside the affected
   network:
   ```sh
   dig +short registry.drycc.dev
   crane digest registry.drycc.dev/drycc/controller:latest
   ```
3. Clients that pin the old address fail until their resolver refreshes; there
   is no way to accelerate that, so the TTL is the control.

## 3. Recover the service

1. Restore the last known good configuration and restart:
   ```sh
   systemctl restart signpostd
   journalctl -u signpostd -n 50 --no-pager
   curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/healthz
   ```
2. Confirm the token endpoint answers:
   ```sh
   curl -sS -o /dev/null -w '%{http_code}\n' \
     'http://127.0.0.1:8080/token?scope=repository:drycc/controller:pull'
   ```
3. Point DNS back and verify one pull and one push per client from the matrix in
   `docs/plans/verification-plan.md`.

## 4. If the origin is unrecoverable

The manifest and tag backup exists under `<prefix>manifests/` and
`<prefix>tags/` on every mirror. Rebuild a registry from it:

```sh
signctl restore --config /etc/signpost/sync.yaml \
  --to https://new-registry.example --repo-prefix drycc/
```

Then verify every digest with an independent tool before repointing the
hostname. `docs/plans/verification-plan.md` has the drill that proves this path
works; an untested backup is not a backup.

## 5. After the incident

- Record the timeline, the DNS change time, and the client errors observed.
- If a mirror caused the outage, keep it out of the routing file until a health
  check passes; do not lower the breaker threshold to hide it.
- If a configuration release caused it, add the failing document to the
  validation tests before releasing the next one.