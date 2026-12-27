# chimney — one server

Chimney runs on one server, `chimney-nbg1` (Hetzner cax11, arm64, Nuremberg).
It does everything:

- **Caddy** — TLS for `chimney.beerpub.dev` (automatic HTTPS), HTTP to HTTPS
  redirect, reverse proxy to the live slot through `upstream.conf`.
- **chimney-blue / chimney-green** — the app in two slots, blue on
  `127.0.0.1:8081`, green on `127.0.0.1:8082` (internal, localhost only).
- **Dragonfly** — the shared Redis-compatible cache (`dragonfly:6379`, bridge
  network, not published).

There are no edges and no second origin any more. `wgmesh`, `watchtower` and
the privileged coroot agent are gone from the compose file: the deploy job
does the switching, and one server has no mesh to join.

```
                 ┌───────────────────────────────────────────┐
  Internet ─────►│  chimney-nbg1 (cax11, Nuremberg)           │
  :80 / :443     │  ┌────────┐  upstream.conf  ┌───────────┐  │
                 │  │ Caddy  │─────────────────►│ live slot │  │
                 │  │ :80/443│  (localhost:2019 │ blue:8081 │  │
                 │  │ admin  │   admin API)     │ green:8082│  │
                 │  └────────┘                  └─────┬─────┘  │
                 │                                   │        │
                 │                            ┌──────┴──────┐ │
                 │                            │ Dragonfly   │ │
                 │                            │ :6379       │ │
                 │                            └─────────────┘ │
                 └───────────────────────────────────────────┘
```

## Files

| File | What it is |
|------|-----------|
| `deploy/compose.yml` | The whole stack: `caddy`, `dragonfly`, `chimney-blue`, `chimney-green` |
| `deploy/Caddyfile` | Public front door: automatic HTTPS for `chimney.beerpub.dev`, plain-HTTP `/healthz` (no redirect), HTTP→HTTPS redirect for the rest |
| `deploy/bluegreen.sh` | Starts the inactive slot on the exact `sha-` image, waits for `/healthz`, switches `upstream.conf`, reloads Caddy; puts the old state back if the health check fails |
| `deploy/setup-origin.sh` | First-boot bootstrap (idempotent): Docker, `/opt/chimney`, `.env`, initial `upstream.conf`/`active-slot`, `docker compose up` |
| `deploy/Dockerfile.multiarch` | Multi-arch app image build |
| `deploy/flake.nix` | Equivalent Nix image build |
| `docs/index.html` | Dashboard HTML (served by chimney) |

## How a deploy goes through the deploy job

`.github/workflows/deploy.yml` deploys to `chimney-nbg1` **by name** (no
Hetzner label discovery, no edge step, no watchtower wait):

1. Resolve the exact image tag `sha-<8 hex>` of the build (never `:latest`).
2. SSH to the server with `StrictHostKeyChecking=yes` and a `known_hosts` entry
   read from the repository variable `CHIMNEY_KNOWN_HOSTS` (the job fails with a
   clear message when it is empty).
3. `scp` `bluegreen.sh`, `compose.yml` and `Caddyfile` into `/opt/chimney/`, and write the
   read-only GitHub token (secret `CHIMNEY_GITHUB_TOKEN`) into the server's settings file.
4. Run `IMAGE=… bash /opt/chimney/bluegreen.sh`:
   - read `active-slot` (blue or green) and pick the other slot as the target;
   - **save the old state** to `/opt/chimney/rollback/` (`active-slot`, the old
     `upstream.conf`, the old override, the old active slot's image);
   - `docker pull` the new image, write a compose override pinning the inactive
     slot to it, `docker compose up -d --no-deps --force-recreate` that slot;
   - poll `http://localhost:<slot port>/healthz` for up to 60 s;
   - if healthy, write `reverse_proxy localhost:<port>` into `upstream.conf` and
     `POST localhost:2019/load` with the Caddyfile (admin API stays on
     localhost), give Caddy 5 s to drain, stop the old slot, record the new
     `active-slot`;
   - **if the health check fails** the old state is put back: the new slot is
     removed (`docker compose rm -sf`), the override is deleted, `upstream.conf`
     is restored from the backup and Caddy is reloaded (if the reload itself
     fails, the Caddy container is restarted). The old active slot was never
     stopped, so it keeps serving the whole time. The script exits non-zero and
     the deploy fails.
5. Smoke tests against `https://chimney.beerpub.dev`, including one that a
   proxied GitHub request (`/api/github/pulls?per_page=1&state=all`) is answered
   by GitHub with HTTP 200 and a PR object — a refused token (401) fails the
   deploy.

### Moving an existing server to this without losing the live slot

The old server already runs the project `chimney` with services `chimney-blue`
and `chimney-green` (ports 127.0.0.1:8081 and :8082), Dragonfly, and a Caddy
with `upstream.conf` and `active-slot` in `/opt/chimney`. The deploy job reuses
all of it. The order it follows:

1. `scp` brings the new `compose.yml`, `Caddyfile` and `bluegreen.sh` to
   `/opt/chimney/` and nothing else changes: the running containers,
   `upstream.conf`, `active-slot` and `.env` are left as they are.
2. `bluegreen.sh` reads `/opt/chimney/active-slot` first and chooses the other
   slot as the target. It saves the rollback backup from the current state
   (old `active-slot`, old `upstream.conf`, old active slot's image).
3. It pulls the new image and runs `docker compose -f compose.yml -f
   docker-compose.override.yml up -d --no-deps --force-recreate
   chimney-<inactive>`. Compose sees the existing `chimney` project and the
   running containers (same project name, same service and container names) and
   recreates only the inactive slot — the live slot and Dragonfly are not
   touched. The new `compose.yml` has no `watchtower`, `wgmesh` or
   `coroot-node-agent` service: `bluegreen.sh` removes those leftovers and replaces the old Caddy
   container just before this step (`up -d --no-deps --remove-orphans caddy dragonfly`), because the
   old one reads another Caddyfile and would lose HTTPS at its next restart. That is a few seconds
   without the front door, once.
4. The slot ports, the Dragonfly address (`dragonfly:6379`) and the Caddy
   admin API (`localhost:2019`) are the same as before, so `/healthz` on the
   inactive slot answers exactly as it did on the old stack. That is the health
   check before the switch.
5. Only after the new slot passes `/healthz` does `upstream.conf` change
   (`reverse_proxy localhost:<new port>`) and Caddy reload via `localhost:2019
   /load` with the new `Caddyfile`. Caddy now serves TLS for
   `chimney.beerpub.dev` on this server itself, so the DNS address must already
   point here (or be moved in the same change) — see "Before DNS moves".
6. The old slot is stopped, `active-slot` is updated, the override is removed.

If the health check fails, the old state is put back: the inactive slot is
removed, the override deleted, `upstream.conf` and `active-slot` restored from
the backup, Caddy reloaded (or restarted if the reload fails). The old live
slot was never stopped, so the live traffic never left it.

## Before DNS moves: proving the new front door

Caddy gets its certificate for `chimney.beerpub.dev` through the usual ACME
challenge, which needs the name to resolve to this server. Before the DNS
address is moved, Caddy **cannot** get a certificate for the name. Prove the
new front door first over plain HTTP on `/healthz`, which Caddy answers
**without a redirect** (everything else on :80 redirects to HTTPS):

```bash
# From a machine that is not the server; --resolve points the name at the new IP
# without changing DNS.
curl --resolve chimney.beerpub.dev:80:<NEW_IP> http://chimney.beerpub.dev/healthz
# -> HTTP/1.1 200 OK  {"status":"ok","repo":"...","github":"ok",...}
```

Then move the `chimney.beerpub.dev` DNS address to `chimney-nbg1`'s IPv4 (and
IPv6 if set) and run `docker restart chimney-caddy-1` on the server: Caddy waits longer after each
failed try, and the restart makes it ask again at once. Caddy obtains the certificate within minutes of the DNS change
(ACME HTTP-01/TLS-ALPN-01 as soon as the name resolves here). Verify:

```bash
curl -s https://chimney.beerpub.dev/healthz
curl -sI http://chimney.beerpub.dev/            # 308/301 Location: https://...
```

`/healthz` reports the GitHub token state in `"github"`: `"ok"` or
`"unauthorized"` (GitHub answered 401 to the token). It stays HTTP 200 either
way; when the token is refused, requests go out without a token so public
repositories keep working at GitHub's unauthenticated limit (60 req/hr).

## Traces and logs to table.beerpub.dev

The app's OTEL setup (`otelSetup` in `main.go`) creates OTLP exporters for
traces, metrics and logs from the standard `OTEL_*` environment variables.
With `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`
empty (the compose default), exporters use their defaults
(`http://localhost:4318`) and export in the background — failures are dropped
and never block or crash the app, so it runs normally when table.beerpub.dev
is gone. Set the two variables in `/opt/chimney/.env` to send traces and logs
to table.beerpub.dev; leave them empty to send nothing there.

## Images

Third-party images are pinned by digest (the version in a comment), read from
the registries on 2026-12-27:

| Image | Version | Digest |
|-------|---------|--------|
| `caddy:2-alpine` | Caddy 2.11.9 | `sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0` |
| `docker.dragonflydb.io/dragonflydb/dragonfly` | v2.2.1 | `sha256:5fb33b152ccf54d304e1914cb6b94e0a18f06a70140762f50ed51a63de49c858` |
| `alpine:3.19` (Dockerfile.multiarch, certs stage) | 3.19 | `sha256:6baf43584bcb78f2e5847d1de515f23499913ac9f12bdf834811a3145eb11ca1` |
| `busybox:musl` (Dockerfile.multiarch, runtime) | musl | `sha256:d08c8fa1bd2ff48a2e28bab531d5076edf66eed42730a526557206210ebe529c` |

The app image is deployed by the exact `sha-<commit>` tag of the build, never
`:latest`. `compose.yml` names `sha-ca530490` (the current build) as the base
image of the two slots; `bluegreen.sh` overrides the slot it starts with the
image it is given.

## Deploy constraints that still hold

1. **Caddy runs with `network_mode: host`.** It binds :80/:443 directly and
   the admin API stays on `localhost:2019` only.
2. **The Caddyfile global block comes before the site blocks.** Caddy refuses a
   global options block after a site block. `build.yml` runs
   `caddy validate` on the Caddyfile in CI.
3. **`upstream.conf` contains a single `reverse_proxy localhost:<port>` line**,
   and is bind-mounted at `/etc/caddy/upstream.conf`. On a fresh server
   `setup-origin.sh` writes it pointing to blue (8081); `bluegreen.sh` rewrites
   it on every switch.

## Cache

- **Tier 1: Dragonfly** — Redis-compatible in-memory store, shared by both
  slots on the internal network (`dragonfly:6379`), data in the
  `dragonfly_data` volume, 512 MB maxmemory, 2 proactor threads.
- **Tier 2: in-memory** — Go map, 500 entries, oldest-eviction fallback when
  Dragonfly is unavailable.
- ETag-aware conditional requests, tiered TTLs, stale-on-error.

## Graceful shutdown

`compose.yml` has no `stop_grace_period`: the image's default is 10 s, while the
app drains with a 5 s OTEL timeout plus a 5 s HTTP shutdown. `bluegreen.sh`
runs `docker compose stop --timeout 30` on the old slot, which gives it the 30 s
drain the script always intended.
