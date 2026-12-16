# linguine

A self-hosted, zero-trust control plane for proxying local OpenAI-compatible
LLM endpoints to a secure public address. A single Go binary runs the
**router** (public `/v1` ingress + worker mesh); a second binary runs the
**worker** daemon on each GPU machine, dialling outbound so it works behind
NAT. A third binary, the **facade**, runs on client machines as a local
Ollama/OpenAI endpoint in front of the router. An HTMX **admin dashboard**
watches the fleet.

```
[ Client ] ── POST /v1/chat/completions ─▶ [ Router (public) ]
                                        │ NNG mesh (outbound-only)
                                        ▼
                              [ Worker ] ── proxy ─▶ [ local LLM ]
```

## Requirements

- Go 1.25+ (the toolchain auto-fetches the right version via `go.mod`)
- A local OpenAI-compatible endpoint on each worker machine
  (llama-server, Ollama, LM Studio, vLLM, etc.)
- A public host for the router (VPS / cloud instance / your own infra)
- A reverse proxy for the admin dashboard (Caddy, Nginx, Tailscale, etc.)

## Build

```sh
go build ./cmd/linguine         # router + admin CLI
go build ./cmd/worker           # worker daemon
go build ./cmd/linguine-facade  # local client endpoint (Ollama/OpenAI)
```

All binaries are self-contained (CGO-free SQLite via `modernc.org/sqlite`).

## Deploying from CI (rolling latest)

Every green push to `main` publishes a rolling GitHub release named
`latest` (linux, darwin and windows; amd64/arm64; tarballs + sha256). A
server can pull the newest build anonymously — no token, no API calls:

```sh
curl -fsSL -o linguine.tar.gz \
  https://github.com/samgwise/linguine/releases/latest/download/linguine-linux-amd64.tar.gz
curl -fsSL -o linguine.tar.gz.sha256 \
  https://github.com/samgwise/linguine/releases/latest/download/linguine-linux-amd64.tar.gz.sha256
sha256sum -c linguine.tar.gz.sha256 && tar -xzf linguine.tar.gz
```

Or use the helper script, which fetches, verifies, and stages the binaries
(restarting the service stays with the server's own stack). The platform is
os-arch; a bare arch keeps meaning linux:

```sh
scripts/pull-latest.sh [linux-amd64|linux-arm64|darwin-amd64|darwin-arm64|windows-amd64|windows-arm64] [target-dir]
```

The darwin builds let a worker run on a Mac (e.g. Apple silicon running
whisper.cpp or llama-server directly). They are unsigned; if macOS refuses to
start a downloaded binary, clear the quarantine attribute once with
`xattr -d com.apple.quarantine ./linguine-worker`. The windows builds suit a
worker sitting next to a Windows-side engine such as LM Studio or Ollama;
managed-resource lifecycle commands are operator-supplied argv, so Windows
tools (PowerShell, `sc.exe`) work there too.

CI-built binaries report their build so you can always tell what is running:
`./linguine version` and `./linguine-worker -version` print the short commit
SHA (or the tag name for `v*` releases); local builds print `dev`.

Note the `latest` release must remain a normal release (not a
prerelease/draft) — GitHub's `releases/latest` redirect skips those. CI
maintains this; the moving `latest` git tag is CI-managed and recreated on
every publish.

### Automatic self-deployment (server-side)

For a server that tracks `main` (a testing/staging box), two small scripts
turn the pull into a hands-off loop. They live outside this repo's build
artifacts — copy them to the server once, e.g. into `~/linguine/bin/`:

- `deploy.sh` — pulls via `pull-latest.sh`, swaps the binaries (keeping
  rollback copies), restarts the service, and rolls back if it fails to
  start. It assumes a `linguine.service` systemd **user** unit; adjust
  `SERVICE=` inside if yours differs.
- `autoupdate.sh` — polls the release's `.sha256` asset (~100 bytes),
  compares it to a stamp file (`~/linguine/.deployed-sha256`), and runs
  `deploy.sh` only when the checksum changed. A failed deploy leaves the old
  stamp so the next cycle retries. Override `LINGUINE_BIN_DIR`,
  `LINGUINE_STAMP`, or `LINGUINE_ARCH` via environment if needed.

Drive `autoupdate.sh` with a systemd user timer (requires lingering so it
runs while logged out — `sudo loginctl enable-linger $USER`):

```ini
# ~/.config/systemd/user/linguine-update.service
[Unit]
Description=Pull and deploy newest linguine build if changed

[Service]
Type=oneshot
ExecStart=%h/linguine/bin/autoupdate.sh
```

```ini
# ~/.config/systemd/user/linguine-update.timer
[Unit]
Description=Check for new linguine builds

[Timer]
OnBootSec=3min
OnUnitActiveSec=10min
RandomizedDelaySec=30

[Install]
WantedBy=timers.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now linguine-update.timer
```

The full loop then becomes: push to `main` → CI green → rolling `latest`
updated → the server self-deploys within one poll interval. To pin a server
instead (production), stop the timer and deploy specific `v*` releases by
tag.

The checksum verifies the download's integrity only — both tarball and
checksum come from the same release, so authenticity would need signed
releases. Fine for a testing box; reconsider before auto-deploying
critical infrastructure.

## Quick start (single machine)

Run the router and one worker on the same machine to prove the path
end-to-end before deploying across machines.

### 1. Configure the router

`router.toml`:

```toml
[http]
listen = "0.0.0.0:8443"   # public /v1 ingress
body_limit = 33554432             # request body cap in bytes (default 32 MiB)
stream_idle_timeout = "2m"        # give up on a silent proxied response (default 2m)
cors_allowed_origins = []         # browser origins that may call /v1 (default: all)
# cors_allowed_origins = ["https://chat.example.com"]  # restrict browser callers to one site

[db]
path = "linguine.db"

[signer]
key_path = "linguine-signer.key"

[nng]
listen = "ws://127.0.0.1:9000/mesh"   # loopback; front /mesh with a TLS reverse proxy
# To terminate mesh TLS in-process instead (no reverse proxy), use wss:// and
# provide cert/key. If both are omitted the router auto-generates a
# self-signed cert on first run and logs its fingerprint for workers to pin:
#   listen = "wss://0.0.0.0:9000/mesh"
#   [nng.tls]
#   cert_file = "/etc/linguine/nng-cert.pem"
#   key_file  = "/etc/linguine/nng-key.pem"

[admin]
listen = "127.0.0.1:8444"            # localhost-only; reverse proxy fronts this
session_secret_path = "linguine-admin.key"
trust_proxy = false                  # true when behind a local reverse proxy

[scheduling]
default_tps = 35.0                   # assumed generation rate (tok/s) for a
                                     # node+model with no measured history;
                                     # measured rates take over as requests
                                     # complete
vram_penalty = "2s"                  # score penalty at full VRAM shortfall
                                     # (scaled by how much the node is short)
session_ttl = "30m"                  # how long a conversation's affinity
                                     # holds after its last request
replay_cost = "1s"                   # cache-affinity credit: the estimated
                                     # cost of re-prefilling a conversation
                                     # on a node that doesn't hold its KV
# [scheduling.replay_costs]          # per-model overrides of replay_cost
# "qwen4-35b-a3b" = "3s"
```

When the dashboard sits behind a reverse proxy, set `admin.trust_proxy = true`
so login throttling and the admin audit log see real client addresses
(X-Forwarded-For from loopback connections) instead of the proxy's own IP.
Without it, all proxied logins share a single rate-limit bucket.

Every field has a `LINGUINE_ROUTER_*` env override, so a config file is
optional — env vars alone are enough for containerised deploys.

### 2. Create credentials

The router creates its signer key and admin session secret automatically on
first run (persisted to the configured paths). Create one client API key
(for `/v1` callers) and one admin API key (for dashboard login):

```sh
LINGUINE_ROUTER_DB_PATH=./linguine.db \
LINGUINE_ROUTER_SIGNER_KEY_PATH=./linguine-signer.key \
LINGUINE_ROUTER_ADMIN_SESSION_SECRET_PATH=./linguine-admin.key \
linguine admin create-key --name "prod-app"          # client key (sk-mesh-…)
linguine admin create-key --name "operator" --role admin  # admin key (sk-mesh-…)
```

Each key is shown **once** — store it securely immediately. To revoke a
compromised or retired key (id is printed at creation):

```sh
linguine admin revoke-key --id <api-key-id>
```

Admin users (dashboard operators) can also be created and revoked from the
Admin users page in the dashboard; the CLI works for both roles.

Revocation takes effect immediately: `/v1` calls fail on their next use and
admin dashboard sessions die on the next request. Key creation and revocation
are also available in the dashboard's API keys page (client keys only).

### 3. Create a worker enrollment token

```sh
linguine admin create-enrollment-token --node node-gpu-sydney
# Enrollment token (v4.public.…) — pass this to the worker machine
```

### 4. Run the router

```sh
linguine --config router.toml serve
# router HTTP on 0.0.0.0:8443, mesh on ws://127.0.0.1:9000/mesh
# admin HTTP on 127.0.0.1:8444
```

### 5. Run the worker

`worker.toml` (on the GPU machine):

```toml
node_id = "node-gpu-sydney"
enrollment_token = "v4.public.…from step 3…"

[router]
nng_addr = "wss://router.example.com/mesh"  # the router's /mesh endpoint
# tls_ca_file = "/etc/linguine/router-ca.pem"    # for a private CA; omit for a public CA
# tls_fingerprint = "sha256/…="                  # pin a self-signed router cert (TOFU)
# http_proxy = "http://corp-proxy:3128"          # egress via a corporate CONNECT proxy
#                                               # (omit to use HTTPS_PROXY/HTTP_PROXY env)

[engine]
url = "http://127.0.0.1:8080/v1/chat/completions"  # local LLM endpoint
# api_key = "sk-engine-…"        # Bearer key for engines that require one
# api_key_file = "/etc/linguine/engine.key"  # …or a file holding it (trimmed)
```

If the local engine requires authentication (llama-server `--api-key`,
LM Studio, etc.) set `api_key` — or `api_key_file`, whose trimmed contents
are used instead — and the worker presents it as `Authorization: Bearer` on
every proxied request **and** on the `/v1/models` catalog polls that feed
its heartbeats, so a keyed engine's models are discovered and advertised
like any other. The client's mesh key is never forwarded to the engine:
the engine only ever sees the worker's own configured credential. An
engine without a key receives no Authorization header.

The worker probes the local engine's `/v1/models` and advertises the catalog
in its heartbeats, so the router knows what each node can serve.

To expose several providers from the one worker, list them under
`[[engines]]` (the single `[engine]` shorthand and the list can be combined;
the shorthand engine comes first and acts as the default):

```toml
[[engines]]
name = "ollama"
url = "http://127.0.0.1:11434/v1/chat/completions"

[[engines]]
name = "whisper"
url = "http://127.0.0.1:8081/v1/chat/completions"
serves = ["whisper-large-v3-turbo"]   # pin model names for backends with unhelpful /v1/models
api_key_file = "/etc/linguine/whisper.key"   # per-engine upstream key
```

Every `[[engines]]` and `[[resources.engines]]` entry takes its own
`api_key`/`api_key_file` (the two are mutually exclusive). The single
`[engine]` shorthand also honours `LINGUINE_WORKER_ENGINE_API_KEY` as an
environment override, matching `LINGUINE_WORKER_ENGINE_URL`.

Each engine gets its own catalog probe, and the worker routes each dispatched
request to the engine whose `serves` list (or probed catalog) claims the
requested model; the first-listed engine is the fallback. The router dispatches
to nodes whose advertised catalog claims the requested model, and answers 503
with `no worker serving model …` when none does.

Clients can discover what the fleet serves with the OpenAI-standard
`GET /v1/models` (same client key): the response is the union of every
online worker's advertised catalog — hot models first, then
demand-activatable capabilities a request would cold-start — deduplicated
by name, with `owned_by` naming the claiming engine or resource.

### Model aliases

Engines like llama-server expose models by their filesystem path, which
makes callers spell out long names and leaks the operator's layout to
clients. An alias is an operator-owned public name for a model:

```sh
linguine admin create-alias \
  --alias qwen-flash \
  --model /Users/mluser/models/Qwen3.8-Flash-Next-4bit
linguine admin list-aliases
linguine admin remove-alias --alias qwen-flash
```

Aliases are also managed on the dashboard's **Aliases** page. When a model
is aliased, clients call it by the short name — the router rewrites the
dispatch so the engine still receives the real name — and `/v1/models`
lists it under the alias only, keeping the raw path internal (the dashboard
shows the mapping, so every public name stays inspectable).

Alias names are **reserved**: requests for an alias only ever route to
nodes serving the model behind it, so a worker cannot shadow the mapping
or intercept alias traffic by advertising the public name itself (such raw
claims are suppressed from the public listing too). What an alias cannot
protect against is a trusted worker lying about its target — enrollment is
the trust gate, and each node's raw claimed catalog is visible on the
dashboard for review.

Multipart audio forms route by the resolved target but are forwarded
byte-identical (transcription endpoints ignore or tolerate the model
field); responses keep the engine's canonical model name.

Audio works the same way: `POST /v1/audio/transcriptions` (OpenAI multipart
form) is routed to a node whose catalog claims the form's `model` — pin the
model names on your whisper.cpp engine with `serves` — and proxied to that
engine's transcription endpoint. Text embeddings ride the shared handler too:
`POST /v1/embeddings` routes by the JSON `model` field exactly like chat, as
does decision-model traffic via Ollama's Jev-style `POST /v1/systemone`
(e.g. a local `tev1` or `nimble`). All of these answer as buffered JSON.

### Managed resources (on-demand services)

Engines listed under `[[engines]]` must be running at all times. To expose a
service the worker should start and stop on demand, define it under
`[[resources]]`: the worker advertises its capabilities even while stopped,
the router dispatches to it when a request needs one of those models, and the
worker activates the service locally, waits for readiness, then proxies the
request. Concurrent requests for the same cold resource share one activation.

```toml
[[resources]]
name = "whisper"
driver = "exec"                                      # or "unmanaged" (always running)
start = ["systemctl", "--user", "start", "whisper-server"]
stop = ["systemctl", "--user", "stop", "whisper-server"]
# status = ["systemctl", "--user", "is-active", "whisper-server"]   # optional out-of-band state check
# ready_url = "http://127.0.0.1:8081/v1/models"      # readiness probe; defaults to the first engine's /v1/models
startup_timeout = "120s"                             # activation budget
ready_timeout = "90s"                                # per-request wait for readiness
shutdown_timeout = "30s"                             # drain-then-stop budget
idle_evict_after = "30m"                             # evict after this idle; 0 (default) = never
min_residency = "5m"                                 # anti-thrash: keep fresh activations resident
backoff_initial = "10s"                              # failure backoff, exponential up to backoff_max
backoff_max = "5m"
conflicts_with = ["big-moe"]                         # must not run at the same time as big-moe
# exclusive = true                                   # conflict with every other resource on this worker
# swap_penalty_override = "45s"                      # operator-fixed cold-start cost for the scheduler;
                                                     # omit to let the worker's measured average decide
vram_mb = 8192                                       # declared hardware (advisory): drives the scheduler's
                                                     # VRAM-headroom preference, never enforced
gpus = [1]

[[resources.engines]]
name = "whisper"
url = "http://127.0.0.1:8081/v1/chat/completions"
serves = ["whisper-large-v3-turbo"]
```

Lifecycle notes:

- **Local authority:** the commands are fixed argv arrays from this config,
  run without a shell. Remote clients can only trigger activation of a
  configured resource by sending ordinary authenticated requests — the mesh
  never carries commands.
- **States:** cold → starting → ready → draining → stopping → cold, with
  failed/blocked after errors (backoff before retry). Every transition is
  logged, and the admin dashboard shows each node's resources with state and
  lifecycle counters.
- **Safety:** deactivation drains in-flight requests first (bounded by
  `shutdown_timeout`), so streams are never cut mid-response; conflicting
  resources are never activated together; a failed activation backs off
  before retrying. On worker restart, already-running services are adopted
  as ready rather than restarted.
- **Endpoint readiness vs model residency:** readiness is endpoint-level.
  Engines that load models lazily (Ollama) may report a model before its
  weights are resident; the first request then pays the model-load time
  inside the engine itself.
- **Unmanaged resources** (`driver = "unmanaged"`) are always assumed ready
  and behave exactly like `[[engines]]` entries, but appear as resources in
  the dashboard and can carry conflict/hardware declarations.

A worker with no `[[resources]]` behaves exactly as before.

#### Worked example: whisper.cpp on demand

This exact setup is exercised live against a real whisper.cpp build. Two
things matter when pointing the driver at a whisper.cpp server: it must
listen on the path the worker proxies (`--inference-path
/v1/audio/transcriptions`), and its `/health` endpoint is the readiness
probe (it answers 503 while the model loads). The start command backgrounds
the server so it returns immediately — daemonising is the script's job:

```toml
[[resources]]
name = "whisper"
driver = "exec"
start = ["sh", "-c", "nohup ~/src/whisper.cpp/build/bin/whisper-server \
  -m ~/src/whisper.cpp/models/ggml-tiny.en.bin \
  --host 127.0.0.1 --port 18081 \
  --inference-path /v1/audio/transcriptions \
  >/tmp/whisper-server.log 2>&1 & echo launched"]
stop = ["sh", "-c", "pkill -f 'whisper-server.*--port 18081' || true"]
ready_url = "http://127.0.0.1:18081/health"
startup_timeout = "60s"
ready_timeout = "120s"
idle_evict_after = "45s"

[[resources.engines]]
name = "whisper"
url = "http://127.0.0.1:18081/v1/chat/completions"
serves = ["whisper-tiny.en"]
```

With this in place, the first `POST /v1/audio/transcriptions` for
`whisper-tiny.en` cold-starts the server (tiny.en becomes ready in about a
second on Apple silicon), subsequent requests reuse it, and after the idle
window the worker evicts it and the process is gone.

> Whisper model weights are not included in the whisper.cpp checkout —
> download one first, e.g.
> `curl -L -o models/ggml-tiny.en.bin \
>  https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-tiny.en.bin`
> (the `models/for-tests-*.bin` files in the repo are empty stubs for CI).

### 6. Call it

```sh
curl https://router.example.com/v1/chat/completions \
  -H "Authorization: Bearer sk-mesh-…" \
  -H "Content-Type: application/json" \
  -d '{"model":"llama-3.1-8b-instruct","messages":[{"role":"user","content":"hi"}],"stream":true}'
```

Streaming (`"stream": true`) returns SSE chunks; non-stream returns JSON.

## Facade: local Ollama/OpenAI endpoint

Tools hard-wired to Ollama's native API (desktop apps, IDE plugins, web
UIs) cannot call the OpenAI-shaped `/v1` ingress directly. The **facade**
runs on the client machine: one local listener speaks both Ollama's
`/api/*` API and the OpenAI `/v1` API, attaches a client key, and forwards
everything to the router. The paths never collide, so one listener serves
both dialects.

```sh
linguine admin create-key --name "laptop-facade"   # client key (sk-mesh-…)
linguine-facade --router https://router.example.com --api-key sk-mesh-…
```

The listener defaults to `127.0.0.1:11434` (Ollama's default port, so
Ollama-native tools work unchanged). Point tools at it:

- **Ollama clients:** base URL `http://localhost:11434`. `chat`,
  `generate`, `tags`, `embed`, `embeddings`, `show` and `version` are
  served; `/api/ps` and model management (`pull`, `push`, `copy`,
  `delete`, blobs) answer 501 with a clear error — the fleet is
  operator-managed and the facade is a read-only proxy.
- **OpenAI clients:** base URL `http://localhost:11434/v1`, any API key
  (the facade replaces the caller's Authorization header with its own).
  Everything is forwarded as-is, including SSE streaming.

Ollama streaming (newline-delimited JSON) is translated from the router's
SSE frames, with the engine's token usage folded into the final chunk's
`eval_count`/`prompt_eval_count` stats. Ollama `options` map where OpenAI
fields exist (`temperature`, `top_p`, `top_k`, `seed`, `num_predict` →
`max_tokens`, `stop`), inline message `images` become OpenAI image content
parts, and `format: "json"` becomes `response_format: json_object`.

`facade.toml`:

```toml
listen = "127.0.0.1:11434"   # move this if a real Ollama runs locally
router_url = "https://router.example.com"
api_key = "sk-mesh-…"        # or api_key_file; mutually exclusive

[router]
# tls_ca_file = "/etc/linguine/router-ca.pem"   # private CA for the router cert

[cors]
# allowed_origins = ["http://localhost:3000"]   # browser tools; empty sends no CORS headers
```

Every field has a `LINGUINE_FACADE_*` env override and the common ones
have CLI flags (flags win over env, env over the file). The facade has no
inbound authentication — it forwards a held key — so it binds loopback by
default, warns when bound wider, and sends no CORS headers unless origins
are configured explicitly.

Known limitations: no tool-call translation (`tools` requests are
rejected with 400), no `/api/ps` hot-state view, and Ollama `raw` mode is
forwarded as a plain user message without template emulation.

## Admin dashboard

The dashboard listens on `127.0.0.1:8444` and is meant to sit behind a
reverse proxy that terminates TLS. It is **not** exposed on the public
ingress.

### Caddy

```caddyfile
admin.linguine.example.com {
    reverse_proxy 127.0.0.1:8444
}
```

### Nginx

```nginx
server {
    listen 443 ssl;
    server_name admin.linguine.example.com;
    ssl_certificate     /etc/ssl/linguine.pem;
    ssl_certificate_key /etc/ssl/linguine.key;

    location / {
        proxy_pass http://127.0.0.1:8444;
        proxy_set_header Host $host;
    }
}
```

### Tailscale (no reverse proxy)

Serve the dashboard over the tailnet without a public address:

```sh
linguine --config router.toml serve   # admin on 127.0.0.1:8444
# From your laptop on the tailnet:
#   http://<router-host>:8444/admin
```

Sign in at `/admin/login` with the **admin API key** (the one created with
`--role admin`). The session cookie lasts 12 hours.

Pages: dashboard home (fleet summary), node inventory (auto-refreshes every
5s), node detail, request audit log (request history plus admin auth events),
API keys (create and revoke client keys from the browser), admin users —
create and revoke operator accounts, each an admin-role API key that signs in
to the dashboard (revocation kills that user's session on the next request;
the raw key of a newly created credential is shown once, exactly like the
CLI), and worker keys — mint and revoke worker enrolment tokens.

## Production ingress (one 443)

The recommended deployment fronts `/v1`, `/admin`, and the worker mesh on a
single 443 with one TLS cert. The router keeps all three listeners on loopback
(`http.listen` should be `127.0.0.1:8443` here so API keys never cross the
public network in the clear) and nginx terminates TLS once.

```nginx
server {
    listen 443 ssl;
    server_name router.example.com;
    ssl_certificate     /etc/letsencrypt/live/router.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/router.example.com/privkey.pem;

    # OpenAI-compatible ingress. Disable buffering and allow long streams.
    location /v1/ {
        proxy_pass http://127.0.0.1:8443;
        proxy_set_header Host $host;
        proxy_buffering off;
        proxy_read_timeout 1h;
    }

    # Worker mesh — WebSocket upgrade to the ws:// loopback listener.
    location /mesh {
        proxy_pass http://127.0.0.1:9000/mesh;
        proxy_set_header Host $host;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_read_timeout 1h;
    }

    # Admin dashboard.
    location /admin/ {
        proxy_pass http://127.0.0.1:8444;
        proxy_set_header Host $host;
    }
}
```

With this setup a worker needs only its URL and enrollment token — no TLS
files — because `wss://router.example.com/mesh` verifies against the public
CA via system roots. If you terminate mesh TLS in-process instead (`wss://`
with `nng.tls`), run `linguine serve` once to print the auto-generated
cert's fingerprint and set `router.tls_fingerprint` on each worker.

If you enable built-in `http.tls` instead of proxying `/v1`, note the cert is
loaded once at startup: add a `--deploy-hook` to your certbot renewal to
restart the `linguine` service so renewed certs are picked up.

## Worker proxy egress

If a worker sits behind a corporate HTTP proxy, point it at the mesh via
`router.http_proxy` (or the standard `HTTPS_PROXY` / `NO_PROXY` environment
variables). The worker tunnels the `wss://` dial through the proxy using HTTP
CONNECT. (mangos' built-in WebSocket dialer ignores proxy env vars, so
linguine vendors a patched ws transport that honours them.)

## Operating multiple workers

Repeat steps 3 and 5 for each GPU machine with a unique `node_id` and its
own enrollment token. Selection is cost-aware: the router prices every node
that can serve the requested model as expected queue wait (the worker's
queued-token report over the node's measured generation rate) plus a swap
penalty (the cold-start cost of activating it there — zero where it is
already resident) plus a VRAM-headroom penalty, and dispatches to the
cheapest. A busy hot node therefore loses to an idle cold node once its
queue wait exceeds the cold start, so adding workers scales throughput
without config changes on the router. Rates and swap costs are learned
from real traffic (the router measures each node's tokens/second from the
audit log; the worker reports its average activation time) — set
`swap_penalty_override` on a `[[resources]]` entry to pin a swap cost
manually. Untargeted requests fall back to least-connections.

### Capability profiles (requirements routing)

Routing by model name couples clients to weight files: when the fleet's
catalog evolves, callers must be updated. The ingress therefore accepts a
`requirements` object instead of `model` — the resolver turns it into an
ordered candidate model set, and the cost-aware balancer dispatches to the
cheapest node across the union of nodes claiming any candidate. A request
lands on whichever hot node satisfies the capability rather than waiting on
one named model; the winning candidate is rewritten into the dispatch the
same way an alias is, so the worker's engine sees a real model.

```sh
linguine admin create-profile \
  --profile coding-small \
  --models "deepseek-coder-6.7b,qwen-coder-7b" \
  --capabilities '{"coding": true, "vision": false}'
linguine admin list-profiles
linguine admin remove-profile --profile coding-small
```

Requirements are either a named profile (`"requirements": {"profile":
"coding-small"}`) or capability flags (`{"requirements": {"coding": true,
"vision": false, "reasoning": "high"}}`) matched against the registry: the
first profile — in creation order — whose capabilities agree with every
requested key wins. `model` stays first-class; exact-model requests bypass
the registry entirely. Profiles persist in SQLite and survive restarts;
authoring is CLI-first (a dashboard page can come later).

### Session affinity

A chat conversation's turns carry no session id, but they are recognisable:
the router hashes the authenticated key, the model and the conversation's
first message into a session id — no client cooperation needed. A turn
already seen for that session pins to the node that served it (that node's
engine prompt cache likely still holds the conversation's KV; serving it
elsewhere pays a re-prefill, priced as `replay_cost` with per-model
overrides under `scheduling.replay_costs`). Affinity is not sticky at any
price: when the pinned node's queue wait outgrows the replay cost — or the
device died or went stale — the scorer picks the cheapest node and the
session moves. Affinity survives router restarts (it lives in the same
SQLite database as the audit log) and expires after `session_ttl` idle.
Non-chat traffic (audio, embeddings, model-less requests) carries no
session and routes purely on cost.

To retire a worker, stop the daemon and revoke its enrollment token:

```sh
linguine admin revoke-enrollment-token --id <token-id>
```

A connected worker is dropped on its next heartbeat; revocation is also
available on the dashboard's worker-keys page.

### Failing workers: node_lost and clean streams

A worker that shuts down gracefully (SIGTERM) says goodbye before closing:
the router drops it from the fleet immediately — its queued work routes to
surviving nodes — and fails its in-flight streams with
`data: {"error":{"code":"node_lost","message":"…"}}` followed by
`data: [DONE]`. The same termination shape covers a worker that goes silent
mid-stream: the router's inactivity watchdog (`http.stream_idle_timeout`)
emits the node_lost event rather than hanging the client. A crashed worker
(that cannot say goodbye) simply goes stale after the heartbeat window.

### Prometheus metrics

The admin listener answers `GET /metrics` (no session needed — the listener
is localhost-only by design; front it with your reverse proxy's authz if you
expose it) in Prometheus text format:

```
linguine_requests_total{model=...}       # completed /v1 requests
linguine_failed_generations_total{model=...}
linguine_tokens_generated_total{model=...}
linguine_model_swaps_total{model=...}    # dispatches that activated a cold model
linguine_ttft_seconds                    # time-to-first-token histogram (queue-wait proxy)
linguine_node_active_requests{node=...}  # balancer internals, per node:
linguine_node_queued_tokens{node=...}    #   active work, queued work and
linguine_node_measured_tps{node=...}     #   measured generation rate
```

These are the tuning evidence for the scheduler's constants: watch swap
counts against ttft distributions, and per-node throughput against queue
depths, before adjusting the defaults.

## Security notes

- `/v1` requires a client API key (`Authorization: Bearer sk-mesh-…`).
  Front `/v1` with TLS (a reverse proxy or `http.tls`) so keys are never sent
  in cleartext; the router warns at startup if `/v1` is non-loopback with TLS
  off.
- Workers enrol via a PASETO v4 token and dial **outbound** — no inbound
  ports needed on worker machines, so they sit safely behind NAT.
- The worker mesh runs over `wss://` (TLS) — either terminated by your
  reverse proxy on 443 or in-process with `nng.tls`. A plaintext `ws://`
  listener must stay loopback; the router warns if it is exposed.
- The admin dashboard is localhost-only by design; expose it only through
  your own TLS-terminating reverse proxy or a private network. Set
  `admin.trust_proxy = true` behind one so per-IP login throttling and audit
  IP addresses reflect real clients.
- Proxied /v1 responses have an inactivity watchdog (`http.stream_idle_timeout`,
  default 2m): a worker that dies or stalls mid-response fails the request
  cleanly instead of hanging the client, and the worker is told to stop
  generating (aborted dispatches) when a client disconnects.
- The router persists an Ed25519 signer key and an admin session secret;
  rotate both to invalidate outstanding enrollment tokens and dashboard
  sessions respectively. Revoking an admin key also kills its dashboard
  sessions immediately.

## What's next

- **Done — managed inference resources** (see the section above): on-demand
  services with worker-side lifecycles, cold routing and eviction.
- **Done — cost-aware scheduling**: the router picks the node with the
  minimum estimated cost (queue wait from measured per-model request
  durations + the cold-start swap penalty), so a busy hot node hands off to
  an idle cold node once its queue is priced past the swap. Queue-depth
  telemetry, VRAM penalty and decision observability land next.
- **Phase 2**: capability-based routing, session affinity/KV-cache,
  failure frames, Prometheus/OpenTelemetry observability.
- **Phase 3**: multi-tenant quotas, multi-GPU topology, self-tuning
  residency.
