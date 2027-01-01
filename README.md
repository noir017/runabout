# runabout

> A small, self-hosted MCP gateway for giving agents controlled access to a Linux machine.

[English](README.md) · [中文](README.zh.md)

runabout turns a Linux server into a **remote MCP endpoint** that agents such as ChatGPT and Claude Code can use over HTTPS. It combines Streamable HTTP, OAuth 2.1, a small tool surface, command policy, path guards, confirmation tokens, and an audit log in one self-hosted binary.

The goal is deliberately simple: **let an agent operate a server without turning the entire server into an uncontrolled shell.**

```text
ChatGPT / Claude Code / other MCP client
                    │
                    │ HTTPS + OAuth 2.1
                    ▼
          reverse proxy / tunnel
                    │
                    ▼
                 runabout
          ┌─────────┼─────────┐
          │ policy  │  audit  │
          └─────────┼─────────┘
                    │
                    ▼
                Linux host
```

## Why runabout?

Most remote MCP servers expose an application API. runabout exposes the **machine itself**, but keeps the interface intentionally narrow.

Typical uses:

- **Server operations** — inspect services, logs, processes, packages, network state, and system configuration.
- **Development** — inspect a repository, search code, edit files, run tests, and build projects.
- **Deployment** — pull code, build images, restart services, and diagnose failed deployments.
- **Homelab / self-hosting** — operate a Docker host, NAS, VPS, or other Linux machine from an agent.
- **Chat-based administration** — connect ChatGPT to a private server without exposing SSH directly to the Internet.

The important security boundary is the process identity. If runabout runs as `root`, the agent effectively has root access. Prefer a dedicated user, container, filesystem mounts, and narrowly scoped sudo rules.

## Core tools

The default MCP surface is limited to **8 tools**. `servers` is added only when `fleet.hosts` is configured. Older implementations (`write`, `list_dir`, `shell_list`) still exist in the source tree, but they are not exposed by default.

| Tool | Purpose |
|---|---|
| `shell` | Run a Bash command in the configured environment; supports foreground and background jobs. |
| `shell_output` | Read captured stdout/stderr from a background job. |
| `shell_kill` | Send a signal to a background job and terminate it. |
| `servers` | With fleet configured: probe one machine or all machines (load, memory, root disk, containers, failed units). |
| `read` | Read one file, or several files and line ranges in one call, with line numbers and bounded output. |
| `edit` | Replace an exact snippet of a file with new text (str_replace style); an empty `old_string` creates a file. |
| `apply_patch` | Make precise, context-aware file changes across several places or files without replacing an entire file. |
| `search` | Search file contents using regular expressions. |
| `glob` | Find files by glob pattern, with bounded results. |

This split is intentional:

- `shell` handles actions that are inherently command-oriented. Output up to `tools.shell.max_output_bytes` (default 16,000 bytes, stdout and stderr combined) is returned as is. Beyond that, the full output automatically spills to a local temporary file under `/tmp/runabout-output/` (capped at `tools.shell.max_spill_bytes`, default 10 MiB; set `0` to disable) and the head and tail come back with the file path, still `max_output_bytes` in total, so the model can inspect the rest with `read` or `search`. Set `tools.shell.preview_bytes` to return a smaller excerpt. When nothing could be spilled, or nothing is spilled because the credential cannot use the local machine to read the file (for example a pure remote gateway), `preview_bytes` is ignored and the excerpt stays at `max_output_bytes`. `read` with `offset`/`limit` pages through a spilled file of any size, and the file is not cleaned up while its job is running. When a foreground command hits its timeout, `tools.shell.background_on_timeout` (enabled by default) hands it off to a background job instead of killing it (unless the background slot limit is full) and returns an 8-character hex `process_id` (unique prefixes are accepted). Handed-off jobs are no longer bounded by `max_timeout`, just like `run_in_background=true`. When the caller also has a service that runs a command in the background and wakes it when it ends, `tools.shell.long_job_hint` names it in one sentence: the `shell` description's advice on long commands, and the results of a background start or a hand-off, then point there, leaving `run_in_background` for output watched within the turn.
- `shell_output` + `shell_kill` complete the lifecycle for long-running commands. When `only_new=true` is passed to `shell_output` with `wait_ms`, it returns early as soon as new output arrives (after a brief settle window) instead of waiting out the full duration. A single wait can last up to `tools.shell.max_timeout`, the same cap as a foreground command. If the client disconnects or cancels while waiting, the job keeps running and undelivered output stays available for the next `only_new` read. Both only see jobs on hosts the credential may access (`allowed_targets`). On remote hosts, `shell_kill`, timeouts, and client disconnects stop the command on the host itself, not just the SSH connection. When that cannot be confirmed, the result says the command may still be running and gives its remote PID. A command that never got connected before its timeout is reported as not executed and does not become a background job.
- `read` takes either a single `path` (with `offset`/`limit`) or `files`, an array of up to 20 `{path, offset, limit}` ranges; the same file may appear more than once. Every range goes through the same path policy and audit as a single read, and one that fails does not affect the others. The ranges share `tools.fs.max_output_bytes`; whatever does not fit is listed as a ready-to-use `files` value for the next call. Images are only returned through `path`. On a remote host a batch costs two SSH round trips regardless of size, plus one to suggest similar names when a file is missing.
- `read` + `edit` / `apply_patch` provide a safer file-editing workflow than an unrestricted file writer. `edit` is the format most non-OpenAI models are trained on; `apply_patch` covers multi-place, multi-file, rename, and delete changes atomically.
- `search` + `glob` give the agent codebase navigation without adding separate directory/listing tools.

The result is a small tool vocabulary that is easier for models to choose from and easier for operators to audit.

### Image handling & optional `query` tool

These capabilities apply in both single-machine and fleet modes:

- **Image reading (`read`)**: Images are downscaled and re-encoded as JPEG when their long edge exceeds `image_max_edge` (1568px by default) or their processed size exceeds `max_image_bytes` (1.5 MiB by default); both original and processed dimensions are reported. Image detection uses file magic, not the extension. The original file limit for images is `max_image_source_bytes` (32 MB by default), separate from `max_read_bytes`; `max_image_pixels` and `max_image_concurrency` bound decoding memory and parallelism.
- **Vision descriptions (`tools.fs.vision`, off by default)**: Appends a text description of each image for clients that do not pass MCP image blocks to the model. It calls an OpenAI-compatible `/chat/completions` endpoint; the API key is read from the environment variable named by `api_key_env`.
- **On-demand image links (`tools.fs.image_url`, off by default)**: Adds an `image_url` parameter to `read` (default `false`). Without it, `read` still returns the MCP image block plus a one-line hint at the end. With `image_url=true`, `read` returns no image block; it keeps the processed image in memory and returns a `<server.base_url>/media/<token>` download link (valid for 5 minutes by default) so clients that cannot show MCP image blocks can download and view the image locally. `/media/` is not behind OAuth: it relies on a 256-bit random token and a short TTL, and the token is redacted from request logs. `server.base_url` must be reachable by the client, e.g. `https://mcp.example.com`.
- **Read-only `query` tool (`tools.query.enabled`, off by default)**: Runs a whitelist of read-only commands (`ls`, `cat`, `grep`, `journalctl`, `systemctl status`, `docker ps`, …) without triggering confirmations. Options, subcommands, and `find` predicates are checked against explicit allowlists; anything that cannot be proven read-only is rejected with a hint to use `shell`.

## Fleet mode

By default runabout operates the machine it runs on. A `fleet` section lets one endpoint reach several machines over SSH:

```yaml
fleet:
  # Optional pure remote gateway mode (do not expose the local machine):
  # expose_local: false
  # default_target: "web1"
  # Optional rename for the local machine in `target` (keeps `local` as alias):
  # local_name: "box"
  # local_desc: "dev machine"
  ssh_command: ["ssh", "-o", "BatchMode=yes"]
  probe_timeout: 10s
  approval_check: ""        # optional: exit 0 means this host is already approved
  hosts:
    - name: web1
      desc: public web host
      workdir: /srv/app     # optional; defaults to the remote user's home
    - name: nas
      desc: home NAS
      approval: true
```

Each host can set `workdir`; relative paths on that host resolve there, and without it they resolve to the remote user's home. With `hosts` non-empty, `servers` is added and `shell`, `read`, `search`, `glob`, `edit`, `apply_patch`, and `query` (when enabled) gain a `target` parameter whose enum lists the configured machines plus the local host (when exposed). Without `hosts`, no `target` appears and behavior matches the single-machine version, with two intentional differences: `shell` no longer duplicates stdout/stderr in `structuredContent`, and `read`, `search`, `glob` carry complete read-only annotations.

`servers` probes all hosts in parallel (bounded to 4 concurrent probes, deduplicated per host, with a 30-second cache for online results and a 5-second cache for failed probes) or returns one host's detailed snapshot when `target` is given.

**Pure remote gateway mode**: set `fleet.expose_local: false` (requires at least one entry in `fleet.hosts`). The local machine is omitted from `target` enums and `servers`, and runabout does not depend on local Bash. Set `fleet.default_target` to pick a default remote host, or leave it empty to require `target` on every call.

**Renaming the local target**: the local host is called `local` in `target` by default. When runabout is installed directly on a machine that clients used to reach over SSH, set `local_name` to that machine's name (and `local_desc` for its `servers` description) so clients keep using the same `target`; `local` stays accepted as an alias, including where the config says `local` (`default_target`, `allowed_targets`, `target_deny_paths`, extension `target`).

Each step of a remote file operation is limited by `tools.shell.default_timeout`, so a stalled host returns an error instead of hanging. While `ssh_command` keeps its default value, dead-connection detection (`ServerAliveInterval=30`, `ServerAliveCountMax=4`) is added automatically; a customized command is used as is. `ConnectTimeout` is deliberately not added: it also covers `ProxyCommand`, so a host whose approval blocks there would be dropped before it is approved.

Hosts marked `approval: true` are probed only when `approval_check` exits 0; otherwise they are skipped and shown as not probed. runabout does not implement approval — the SSH layer blocks until the user approves.

File writes are all-or-nothing, locally and remotely: the new content goes to a temporary file in the same directory, is checked, and then renamed into place, so a dropped connection or a full disk leaves the original untouched. The inode changes; files that cannot be replaced this way (mounted on their own into a container, hard-linked, owner or mode cannot be kept, directory not writable) are refused with the reason. A write is also refused when the file changed after it was read. Multi-file patches cannot be rolled back if the connection drops halfway; the result lists which files were written and which were not. Remote path deny rules are checked again against the real location after symlinks are resolved; on machines without `readlink`, `read` can only match the path as written.

## Upstream MCP passthrough

An optional `upstreams` list lets one runabout endpoint front other MCP servers. It is **off by default** (empty list). Each entry exposes a whitelist of the upstream's tools as `<prefix>_<tool>`; runabout does not interpret the upstream's business logic.

```yaml
upstreams:
  - name: example                      # unique; used in logs and error messages
    url: "http://127.0.0.1:8790/mcp"   # MCP Streamable HTTP endpoint
    token_env: "EXAMPLE_MCP_TOKEN"     # Bearer token env var; omit for no auth
    prefix: "ex"                       # exposed as ex_<tool>
    tools: ["list_items", "read_item"] # required whitelist
    tool_annotations:                  # optional per-tool MCP annotation overrides
      list_items:
        title: "List items"
        read_only: true
        destructive: false
        idempotent: true               # auto-retries once on connection reset / EOF / SSE timeout
        open_world: false
    refresh_interval: 10m              # default 10m
    timeout: 60s                       # default 60s
    max_output_bytes: 100000           # cap on one result, default 100000 (see below)
    instructions: false                # append the upstream's initialize instructions

  - name: local                        # stdio upstream
    command: ["node", "/opt/example/server.mjs"]
    env: {EXAMPLE_MODE: "readonly"}    # literal values; see below for inherited vars
    workdir: "/opt/example"
    prefix: "lo"
    tools: ["search"]
```

- Each entry sets exactly one of `url` and `command`. Setting both, or neither, is rejected at startup.
- HTTP upstreams use Streamable HTTP; `token_env` names the environment variable holding the Bearer token. Tokens are read at request time; do not put credentials in the config file.
- stdio upstreams are spawned at startup and speak newline-delimited JSON-RPC on one stdin/stdout. Requests are multiplexed concurrently and matched by id. The child environment contains only `PATH`, `HOME`, `LANG` plus the literal values in `env`; nothing else is inherited. `workdir` must be an absolute path. stderr is logged line by line, with long lines truncated.
- If a stdio child exits, in-flight calls fail immediately. The child is restarted with the usual retry backoff and re-initialized before serving calls again. On shutdown runabout closes stdin, waits a few seconds for in-flight calls, then kills the process group.
- `tool_annotations` overrides MCP `ToolAnnotations` per whitelisted tool (only specified fields are overridden). Tools marked `idempotent: true` are automatically retried once if a call fails due to a connection reset, EOF, or SSE timeout.
- `instructions: true` stores the `instructions` from the upstream's `initialize` result and appends it to runabout's own instructions, under a header naming the upstream and its tool prefix (`<prefix>_<tool>`). Upstreams that have not connected yet are skipped. Each section is capped at 40 KiB. Longer instructions end with a truncation notice and produce a log warning.
- The tool list is fetched in the background at startup and refreshed every `refresh_interval`. Descriptions, titles, and `inputSchema` come from the upstream.
- Only whitelisted tools are exposed. The exposed name set is fixed by config, so `tools/list` stays stable even while the upstream is down.
- Tool definitions are size-bounded. A single `tools/list` page is capped at 4 MiB and all pages together at 32 MiB; each tool's name, title, description, and `inputSchema` are checked as soon as the page is decoded (128 B / 1 KiB / 64 KiB / 256 KiB). A whitelisted tool that exceeds a limit is skipped for that refresh only: it keeps its previous definition (or a placeholder if there is none), other tools still update, and runabout logs one warning per tool instead of failing the whole refresh.
- `tools/call` is forwarded verbatim, and the upstream result is returned unchanged, including content blocks and fields runabout does not model.
- A result larger than `max_output_bytes` (default 100000 bytes, not counting images and audio) is written to disk under the same rules as `shell` output; the client gets the head and tail (`tools.shell.preview_bytes` in total, by default the same as `tools.shell.max_output_bytes`) plus the file path. Fields that no longer fit, such as `structuredContent`, are removed, saved to their own file, and mentioned in the text. If the caller cannot read local files, or spilling is off, the head and tail fill the whole limit instead.
- `max_output_bytes` is a new field, and older versions refuse to start when they see it: upgrade first, then add it, and remove it before rolling back. Leave it out to use the default.
- An unreachable upstream only makes its own tools return an error; runabout's built-in tools are unaffected. When a call ends without a result, the error says whether the request was sent: unsent ones are safe to retry, sent ones may have run, so check first.
- Passthrough calls are audited like any other tool call, under the prefixed tool name.

## Project MCP proxy

`project_mcp` (`project_mcp.enabled`, off by default) lets a client call the MCP servers a project declares in its own `.mcp.json`, chosen by working directory. It suits projects that each carry their own servers and tokens and should not all be mounted through `upstreams`. It adds a single tool, dispatched by `action`: `servers` lists servers, `list` lists tools (a `query` filters the list and omits the server instructions, which otherwise appear first and are capped at 40 KiB), `schema` shows one tool's parameters, `call` calls it.

```yaml
project_mcp:
  enabled: true
  allowed_roots: ["/srv/projects"]   # only .mcp.json files under these trees; required when enabled
  allow_stdio: false                 # allow starting stdio servers from .mcp.json
  idle_ttl: 15m                      # idle connections are closed after this
  timeout: 60s                       # per-request timeout
  max_output_bytes: 100000           # cap on one result, same rules as upstreams; also upgrade first, then add
```

- `.mcp.json` is looked up from `workdir` upwards, stopping at the git root or the allowed root; symlinks must still resolve inside an allowed root. Only files on runabout's own machine are read, so the tool refuses callers that may not use the local target (`expose_local: false` or a target allowlist without it).
- Streamable HTTP (with `headers`) and stdio (`command`/`args`/`env`/`cwd`) are supported. `${VAR}` and `${VAR:-default}` are expanded from runabout's environment, except variables matching `tools.shell.env_strip_prefixes`.
- Connections are cached per server; changing its entry in `.mcp.json` rebuilds it on the next call, so rotating a token needs no restart. Calls already running are not interrupted.
- Before a stdio server starts, its command line goes through the same shell policy: deny-level rules refuse it, confirm-level rules return a one-time `confirm_token` that must be sent back with the identical request once the user has agreed. `env` is neither inspected nor audited, but changing it invalidates the token.
- Tokens stay in runabout's memory; `servers` shows only names, transports, and redacted URLs.

## Security model

runabout is not a sandbox. It is a **policy and access-control layer around a real Linux process**, designed to run behind a reverse proxy or tunnel rather than exposing plain HTTP directly to the Internet.

Security comes from seven layers:

1. **Edge HTTPS** — TLS is terminated by Cloudflare Tunnel, Nginx, Caddy, or another ingress layer.
2. **OAuth 2.1 + PKCE & Bearer authentication** — remote clients authenticate against the built-in authorization server (RFC 7591 dynamic registration, authorization code + PKCE, local token issuance and rotation), or via static Bearer tokens for automation. Failed logins are throttled per username and source address (after five misses the wait doubles from 1 second up to 5 minutes). The source is read from `CF-Connecting-IP` / `X-Forwarded-For` while `server.trust_proxy` is on, which is the default; turn it off if clients reach runabout directly, because they can forge those headers.
3. **Process identity & OS/container permissions** — commands run as the Unix user running runabout; OS and container boundaries remain the final enforcement layer.
4. **Shell policy** — denies dangerous command patterns or requires explicit confirmation before execution.
5. **Path guards** — denies reads/writes to sensitive paths for file tools (symlinks are resolved first, on remote machines too). `server.data_dir`, the config file with its backups (`<config>.*`, `<config>~`) `.env*` next to it, and `/proc/*/environ` are always included.
6. **Confirmation tokens** — allows an agent to pause and obtain approval via a one-time token before a risky action. The token is bound to that exact call: command, working directory, target, `env`, and `stdin`. The agent is told to explain the consequences and get the user's consent before resending with the token; when there is nobody to ask, it should use a narrower command or skip the action and say so, not confirm on its own.
7. **Audit logging** — records tool calls and policy decisions as JSONL for later inspection. Every tool call gets exactly one `tool_call` record, including calls cut short by a client disconnect (`client_gone`), a cancel request (`canceled`), a shutdown (`shutdown`) or a crash (`interrupted`, written on the next start). It names the machine or upstream the call actually went to; background jobs add a `process_end` record when they finish. Arguments longer than `audit.max_args` keep their head, tail, and a SHA-256 of the whole; with `audit.log_args: false` no command text is written, only its length, its SHA-256 in policy records, and the first line of errors.

Upstream passthrough adds three boundaries to be aware of:

- All passthrough tools share the single upstream token named by `token_env`. runabout does not scope that token per caller or per tool, and upstream tools are **not** constrained by `auth.static_tokens[].allowed_targets` or `auth.client_policies`.
- Upstream `annotations` are forwarded as-is and can be overridden per tool via `tool_annotations` (for example, adding `read_only: true` for read-only upstream tools that omit annotations). runabout does not verify `readOnlyHint`, and its shell and path policy does not apply to upstream calls; the upstream's own permissions are the boundary.
- stdio upstreams run as child processes with runabout's OS privileges. runabout narrows their environment to `PATH`, `HOME`, `LANG` plus `env`, but it is not a sandbox.

Do not treat runabout's policy as a replacement for Linux permissions. **Never run runabout as `root` unless you explicitly intend to give the agent root access.**

## Requirements

- Linux
- Go **1.26+** when building from source
- A public **HTTPS** origin when connecting from ChatGPT or another remote MCP client
- A reverse proxy or tunnel is recommended; runabout itself normally listens on loopback over plain HTTP

## Quick start

### Build

```bash
make build          # build bin/runabout
make test           # unit + E2E tests
make docker         # build full Debian-slim image
make docker-gateway # build minimal Alpine gateway image
```

The binary is written to `bin/runabout`.

### Configure authentication

```bash
cp configs/config.example.yaml configs/config.yaml
./bin/runabout hash-password
```

Put the generated bcrypt hash in `auth.users[0].password_hash` and set:

```yaml
server:
  base_url: "https://runabout.example.com"
```

Do not include a trailing `/`. `server.base_url` must exactly match the public origin used by the MCP client; OAuth metadata and redirect validation depend on it.

### Start

```bash
./bin/runabout serve -c configs/config.yaml
```

The default listener is `127.0.0.1:8484`. The root path (`https://your.domain/`) serves a brief landing page with connection details, and the MCP endpoint is `https://your.domain/mcp`.

## Expose it over HTTPS

Keep runabout private and put TLS at a tunnel or reverse proxy.

### Cloudflare Tunnel

```bash
cloudflared tunnel --url http://127.0.0.1:8484
```

Configure the public hostname to forward to `http://127.0.0.1:8484` and use that HTTPS origin as `server.base_url`.

### Nginx

```nginx
location / {
    proxy_pass http://127.0.0.1:8484;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_buffering off;
    proxy_read_timeout 3600s;
}
```

`proxy_buffering off` and a long read timeout are important for Streamable HTTP, SSE keepalive, and long-running commands.

## Docker

The repository includes a Docker Compose deployment (`deploy/docker-compose.yml`, Debian-slim full image with common dev/admin tools, supporting amd64 and arm64):

```bash
cd deploy
cp .env.example .env
cp ../configs/config.example.yaml config.yaml
docker compose up -d --build
```

Set at least `RB_BASE_URL` in `.env`. The container runs as the non-root `agent` user by default. When bind-mounting a workspace, set `AGENT_UID` / `AGENT_GID` to match the owner of the files on the host.

By default the full image grants passwordless sudo inside the container so the agent can install missing packages. Remember that this is effectively root **inside the container**. To disable it:

```env
SUDO_NOPASSWD=false
```

Share the ingress network with your tunnel or reverse proxy. For Cloudflare Tunnel in Docker:

```bash
docker network create cloudflared
docker network connect cloudflared <cloudflared-container>
```

Point the tunnel's public hostname to `http://runabout:8484` (do not use `127.0.0.1:8484` from another container, as that points to the tunnel container itself).

OAuth state and audit data live in the `mcp-data` volume (`/var/lib/runabout`). Do not expose that directory to the agent's workspace.

### Minimal gateway container

For pure remote fleet mode (`fleet.expose_local: false`), `deploy/Dockerfile` provides a `gateway` target (~30 MB Alpine 3.24 image with only `runabout`, `openssh-client`, CA certs, and `tini` — no Bash, sudo, or dev toolchain) alongside `deploy/docker-compose.gateway.yml`:

```bash
cd deploy
cp .env.example .env
cp ../configs/config.example.yaml config.yaml
docker compose -f docker-compose.gateway.yml up -d --build
```

You can also build the image directly with `make docker-gateway`.

## Bare-metal systemd

`deploy/runabout.service` provides a systemd unit. Prebuilt Linux amd64 / arm64 binaries with `SHA256SUMS` are on [Releases](https://github.com/noir017/runabout/releases). A typical installation is:

```text
/usr/local/bin/runabout
/etc/runabout/config.yaml
```

Create a dedicated `agent` user, then start the service:

```bash
systemctl daemon-reload
systemctl enable --now runabout
```

Grant additional privileges through sudoers rather than running runabout itself as root. In pure remote gateway mode (`fleet.expose_local: false`), you can uncomment `ProtectSystem=strict` and `ReadWritePaths=/var/lib/runabout /tmp` in `deploy/runabout.service` to tighten local filesystem access further.

## Connect an MCP client

The MCP endpoint is:

```text
https://your.domain/mcp
```

Supported/verified client shapes include:

- **ChatGPT** custom connectors / developer mode
- **Claude Code** with remote HTTP MCP
- Other clients implementing remote MCP + OAuth

Claude Code example:

```bash
claude mcp add --transport http runabout https://your.domain/mcp
```

Dynamic client registration is enabled by default (`auth.allow_dynamic_registration: true`) because clients such as ChatGPT rely on it. To protect `/oauth/register`, set `auth.registration_token`. Registration is bounded either way: at most 10 redirect URIs of 2 KB each and a 200-character name, and clients that nobody authorizes are dropped after 24 hours (or earlier once there are more than 100 of them, oldest first).

Some clients send a bare `initialize` while validating that the URL is an MCP server, and treat the resulting 401 as "not a valid MCP server" without ever following the OAuth entry point advertised in `WWW-Authenticate`. Gemini custom connectors behave this way (`User-Agent: Google`, server-side, no `Origin` and no `Authorization`). Such clients need the handshake itself to be let through:

```yaml
auth:
  allow_unauthenticated_initialize: true
```

Only `initialize` and `notifications/initialized` pass anonymously; `tools/list` and `tools/call` still require a Bearer token, because the auth middleware checks every request and the anonymous session is rejected on the next hop. The cost is that `serverInfo` (name, version) and the `instructions` text become readable without authentication; the tool list is unaffected. Disabled by default.

Separately, `DELETE /mcp` requests that carry an existing `Mcp-Session-Id` are allowed without a Bearer token so clients that omit credentials on session teardown can close sessions cleanly without generating 401 noise (non-existent session IDs still receive 401).

For automation or a client that does not use OAuth, generate a static token:

```bash
./bin/runabout gen-token
```

Add it under `auth.static_tokens`:

```yaml
auth:
  static_tokens:
    - name: "automation"
      token: "<token>"
      # allowed_targets: ["web1"]  # optional target whitelist
```

And send:

```http
Authorization: Bearer <token>
```

## Health check and smoke test

Basic checks:

```bash
curl -s https://your.domain/healthz | jq
curl -s https://your.domain/.well-known/oauth-protected-resource | jq
```

The repository also ships an end-to-end smoke test:

```bash
./skills/runabout-deploy/smoke.sh https://your.domain [static-token]
```

It checks liveness, OAuth metadata, 401 authentication challenges, CORS preflight, the MCP handshake, and `tools/list`.

## Configuration

Environment variables override the YAML configuration:

```text
RB_LISTEN
RB_BASE_URL
RB_DATA_DIR
RB_USER
RB_PASSWORD_HASH
RB_STATIC_TOKEN
RB_AUTH_DISABLED
RB_ALLOW_ANON_INITIALIZE
RB_LOG_LEVEL
RB_LOG_FORMAT
```

`RB_CONFIG` selects the configuration file when `-c` is not supplied. If `RB_USER` names a user already in `auth.users`, `RB_PASSWORD_HASH` replaces that user's hash; otherwise it adds a user.

Commonly changed settings:

| Area | Configuration |
|---|---|
| Server & sessions | `server.listen`, `server.base_url`, `server.trust_proxy`, `server.allowed_origins`, `server.session_ttl`, `server.strict_sessions`, `server.data_dir`, `server.read_timeout`, `server.write_timeout` |
| Login accounts | `auth.users`, `auth.session_cookie_ttl` |
| Token lifetime | `auth.access_token_ttl`, `auth.access_token_sliding` (on by default: tokens in use keep extending, so the TTL acts as an idle limit), `auth.refresh_token_ttl` |
| Client registration | `auth.allow_dynamic_registration`, `auth.registration_token`, `auth.allow_unauthenticated_initialize` |
| Target scoping | `auth.static_tokens[].allowed_targets`, `auth.client_policies` (several matches intersect; an empty intersection allows no target; `client_name: "*"` applies to clients no other policy matches, which are otherwise unrestricted) |
| MCP tools | `tools.disabled`, `tools.query.enabled` |
| Shell execution | `tools.shell.default_workdir`, timeouts, `max_output_bytes`, `preview_bytes`, `max_spill_bytes`, `max_background`, `background_on_timeout`, `long_job_hint`, `env`, `env_strip_prefixes` |
| File & image tools | `tools.fs.max_read_bytes`, `tools.fs.max_output_bytes`, `tools.fs.max_image_*`, `tools.fs.image_max_edge`, `tools.fs.vision.*`, `tools.fs.image_url.*` |
| Search & glob | `tools.search.use_ripgrep`, `tools.search.max_results`, `tools.search.max_glob_results`, `tools.search.ignore_dirs` |
| Fleet | `fleet.expose_local`, `fleet.default_target`, `fleet.local_name`, `fleet.local_desc`, `fleet.hosts` (`ssh`, `workdir`, `approval`, `deny_paths`), `fleet.ssh_command`, `fleet.probe_timeout`, `fleet.approval_check` |
| File access policy | `policy.write_deny_paths`, `policy.read_deny_paths`, `policy.deny_paths`, `policy.target_deny_paths` (an entry naming a directory also covers its contents; malformed globs and unknown target names refuse to start) |
| Shell policy | `policy.disabled_shell_rules`, `policy.downgrade_to_confirm`, `policy.extra_shell_rules` |
| Extensions | `extensions.skill`, `extensions.fleetherd_task` (disabled by default) |
| Upstream passthrough | `upstreams` (disabled by default) |
| Project MCP proxy | `project_mcp` (disabled by default) |
| Audit | `audit.enabled`, `audit.log_args`, `audit.max_args`, `audit.file` |
| Source disclosure | `server.source_url` |

### Example shell rule

```yaml
policy:
  extra_shell_rules:
    - id: "no-terraform-destroy"
      action: "confirm"
      reason: "destroys cloud resources"
      hint: "run terraform plan -destroy first"
      command: "terraform"
      arg_regex: '\bdestroy\b'
```

Use `deny` for commands that should never be allowed and `confirm` for commands that require an explicit approval step. After changing policy rules, run:

```bash
make test-policy
```

### Optional extensions (`skill` & `fleetherd_task`)

Optional integration tools live under `extensions` and are **disabled by default** so the core tool surface stays minimal. When enabled, they reuse the fleet execution channel, output truncation, timeouts, `allowed_targets` checks, and audit logging:

- `extensions.skill`: exposes `skill` (`list | search | read`), bridging `fleetherd skills` (BM25 search and read) on the configured `target`.
- `extensions.fleetherd_task`: exposes `fleetherd_task` (`agents | new | send | read | list | status | stop`) with strict action whitelisting, argv-safe execution, internal `web-bridge` mapping resolution for `session_ref` (never logging or returning `FLEETHERD_TURN_TOKEN`), optional `web_ui_base_url` for appending direct Web UI topic links to outputs, and optional `empty_topic_command` for blank coordination topics when `session_ref` is absent. `stop` requires `topic` and forwards to `task-stop`.

## CLI

```text
runabout serve [-c config]                 start the server (default subcommand)
runabout hash-password [password]          bcrypt hash for auth.users
runabout gen-token                         generate a random static token
runabout check-policy [-c config] 'cmd'    inspect shell policy decisions
runabout clients [-c config]               list OAuth clients: label, source, last call, token expiry
runabout clients revoke <id>               revoke one client; a unique id prefix is enough
runabout version                           print the version and license info
```

- `serve` is the default subcommand. When neither `-c` nor `RB_CONFIG` is set, runabout automatically loads `/etc/runabout/config.yaml` if it exists; otherwise it uses defaults plus environment variables.
- `check-policy` accepts `-c` to include custom rules from a config file and returns exit status `0` for allow, `2` for deny, and `3` for confirm.
- `clients` only reads when listing and is safe to run while the server is up. Clients from one platform often share a name (every account shows up as the same client name), so the authorization page has an optional label field; with a live browser session, a client without a label gets a one-step confirm page to set one. The page also shows which host the authorization goes to, and a source that has never been authorized always requires the password, even with a live session. The label is also written to audit records as `client_label`. `source` fingerprints the redirect URIs: on platforms whose callback embeds an account ID, the same source means the same account.
- `clients revoke` drops the client's registration and all its tokens. The running server applies it within about a second and the command waits for that; if the server is down, it takes effect on the next start. To use the connector again, remove it on the client side and add it back.
- Access tokens, refresh tokens, and browser logins are tied to the user's `password_hash`: change it (regenerating the hash counts) or remove the user, restart, and everything issued to that user before stops working. Other users and ordinary restarts are unaffected. When upgrading from a version without this, start the new version once before changing the password, because grants issued earlier are bound to the password in effect at that first start.

## Skills

The `skills/` directory contains reusable agent instructions for operating runabout (symlinkable into `.claude/skills/`):

- `runabout-deploy` — deployment and smoke testing
- `runabout-connect` — MCP connector setup
- `runabout-troubleshoot` — diagnosing connectivity and 502 failures
- `runabout-harden` — security hardening

See [skills/README.md](skills/README.md).

## Development

```bash
make build
make build-amd64
make build-arm64
make fmt
make vet
make test
make check
make test-policy
make docker
make docker-gateway
make clean
```

The main packages are:

```text
cmd/runabout          CLI
internal/app          HTTP application assembly
internal/auth         OAuth 2.1 and bearer authentication
internal/mcp          JSON-RPC, MCP registry, Streamable HTTP
internal/tools        shell and agent tools
internal/fleet        local/SSH runners and remote file access
internal/upstream     upstream MCP passthrough and project_mcp pool
internal/imaging      image downscaling/re-encoding and vision descriptions
internal/media        in-memory temporary image link store (/media/<token>)
internal/policy       shell rules, path guards, confirmations
internal/globmatch    glob matching with ** support
internal/audit        JSONL audit logging
internal/config       YAML configuration and validation
internal/idgen        random ID and secret generation
```

- **Adding a tool**: implement `mcp.Handler` (`Definition()` + `Call()`) and register it in `tools.All()`. Keep the default tool surface small; a new tool should provide a capability that cannot be expressed cleanly by the existing tools.
- **Shell rules**: built-in rules live in `builtinCmdRules()`. Prefer `policy.extra_shell_rules` (`command` + `arg_regex`) over modifying source code whenever a rule can be expressed via config.
- **Config compatibility**: `configs/config.example.yaml` is parsed in strict mode (`KnownFields`) by tests, so keep it synchronized with the configuration structs.

## Compatibility

- MCP protocol: `2025-06-18`, `2025-03-26`, `2024-11-05`
- Transport: Streamable HTTP
- MCP endpoint: `POST /mcp`, `GET /mcp` (SSE), `DELETE /mcp` (also mounted at `/mcp/` for trailing-slash compatibility)
- Long-running `POST /mcp` calls: when execution exceeds 15s and the client's `Accept` header includes `text/event-stream`, runabout automatically switches to an SSE stream with periodic heartbeat comments to prevent reverse-proxy/CDN first-byte timeouts
- OAuth: OAuth 2.1-style authorization code + PKCE, local token issuance, and RFC 7591 dynamic registration
- Architectures: amd64 and arm64

## Source availability & License

runabout is licensed under [GNU AGPL v3 or later](LICENSE). Copyright (C) 2026 noir017.

If you modify runabout and make the modified version available over a network, AGPL §13 may require providing users with the corresponding modified source code. Set `server.source_url` to point to your repository so it is exposed on the landing page and `/healthz`:

```yaml
server:
  source_url: "https://github.com/yourname/your-runabout"
```
