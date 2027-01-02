---
name: seancer-deploy
description: "Deploy, configure, network, and operate Seancer servers (seancerd and seancer-ops) at scale. Use to compile and install the static Linux seancerd binary, author server.toml, configure systemd (Delegate=yes) and unbuffered Nginx reverse proxies, run seancerd admin to manage users/API keys/storage quotas, build multi-node single-entry relay topologies ([[relays]] and downstream [gateway]), configure execution isolation (cgroup_bwrap / basic), integrate custom EDA adapters and the Calibre 2025.2 layout verification suite (layout.calibre-drc / layout.calibre-lvs / layout.calibre-pex and calibre-pdks.json), and use seancer-ops (fleet.toml CLI and embedded Web GUI) for agentless SSH fleet inspection, user/key management, and rolling upgrades across multi-node clusters. Use seancer-client for client configuration, task submission and scheduling, MCP, and UI panels."
---

# Seancer Server Deployment and Operations (`seancer-deploy`)

Deployment, networking, and day-to-day operations guide for `seancerd` on Linux compute nodes and entry gateways. **Scope boundary**: this skill covers server-side (`seancerd`) deployment and operations only; switch to `seancer-client` for client configuration, task submission, MCP integration, and UI usage.

## 1. Standard Deployment and Networking Workflow

### Step 1: Build the Zero-Dependency Static Linux Binary

`seancerd` is Linux-only and compiles statically with a pure-Go SQLite driver so the binary can be deployed across Linux servers regardless of glibc version:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=1.0.0" \
  -o seancerd ./cmd/seancerd
install -m 0755 seancerd /usr/local/bin/seancerd
seancerd --version
```

### Step 2: Prepare Local Storage Directories and `/etc/seancer/server.toml`

Create a dedicated system account and **local-disk** data directory (never place it on NFS):

```bash
useradd --system --home-dir /var/lib/seancer --shell /usr/sbin/nologin seancer
install -d -m 0700 -o seancer -g seancer /var/lib/seancer
install -d -m 0750 -o root -g seancer /etc/seancer /etc/seancer/kinds.d
```

Minimal production configuration example (`/etc/seancer/server.toml`):

```toml
[server]
name = "entry-gateway"
listen = "127.0.0.1:8080"
internal_url = "http://127.0.0.1:8080"
data_root = "/var/lib/seancer"

[price]
unit = "CNY"
storage_per_gb_min = 0.00004
cpu_per_core_min = 0.08
memory_per_gb_min = 0.005

[backend]
type = "local"
isolation = "cgroup_bwrap"
total_cpu = 32
total_memory_mb = 131072
pids_max = 256

[kinds]
enable_builtin_echo = true
enable_builtin_py_run = true
manifest_dirs = ["/etc/seancer/kinds.d"]
```

### Step 3: Start the Service, Configure systemd, and Verify Health

In production, run `seancerd` under a system-level `systemd` unit (see `deploy/seancerd.service`; `Delegate=yes` is mandatory to delegate cgroup v2 controllers, and add `EnvironmentFile=-/etc/seancer/seancerd.env` under `[Service]` when relays or downstream gateway auth are enabled), behind an Nginx reverse proxy terminating TLS with request/response buffering disabled (see `deploy/nginx.example.conf`):

```bash
systemctl daemon-reload
systemctl enable --now seancerd.service
sudo -u seancer seancerd admin --config /etc/seancer/server.toml status
```

`admin` subcommands access SQLite concurrently with a running `seancerd serve` via WAL mode without contending for `serve.lock`. **Always run `admin` as the daemon's service account (`seancer`)**; otherwise `user create` creates `0700` user directories owned by `root` that `seancerd` cannot access.

For live updates, run `seancerd admin check --config /etc/seancer/server.toml`, then `systemctl reload seancerd` and check the journal. For a full stop or the first upgrade from a legacy daemon use `seancer-ops drain on --node worker-a --reason "planned upgrade"`, wait for zero active tasks and verify the upgraded service before `seancer-ops drain off --node worker-a`. Drain persists across restarts.

### Step 4: Create Users, Issue API Keys, and Set Quotas

```bash
sudo -u seancer seancerd admin --config /etc/seancer/server.toml user create alice --quota 500GiB
sudo -u seancer seancerd admin --config /etc/seancer/server.toml key create alice --desc "workstation"
```

> If `server.toml` enables `[[relays]]` or `[gateway]` using `gateway_key_env` / `key_env`, `admin` validates the entire configuration on startup as well—source `/etc/seancer/seancerd.env` into the process first (e.g., `sudo -u seancer bash -c 'set -a; source /etc/seancer/seancerd.env; set +a; exec seancerd admin --config /etc/seancer/server.toml ...'`).

The plaintext Bearer Key output by `key create` **is printed only once** (only the 8-character prefix and SHA-256 hash are stored in the database); deliver it securely to the user immediately.

### Step 5: Multi-Node Single-Entry Relay Networking (Optional)

When multiple compute nodes sit inside a private network or behind a firewall, expose a single reachable entry node that proxies `/v1/*` one hop to downstream nodes via `[[relays]]`:

1. **Entry node** (`entry.example.org`) declares downstream nodes in `server.toml`, reading shared secrets from environment variables:
   ```toml
   [[relays]]
   name = "worker-a"
   url = "http://10.0.10.21:8080"       # or http://127.0.0.1:18081 forwarded via SSH / controlled tunnel to the entry host
   gateway_key_env = "SEANCER_GW_KEY_WORKER_A"
   ```
2. **Downstream node** (`worker-a`) listens only on a restricted intranet interface or localhost and explicitly enables `[gateway]`:
   ```toml
   [gateway]
   enabled = true
   key_env = "SEANCER_GW_KEY_WORKER_A"
   auto_create_user = true              # default true: auto-provisions entry-authenticated users with default quota on first visit
   ```
3. Once at least one non-disabled `[[relays]]` entry is configured, the entry's `GET /v1/info` automatically advertises `features: ["relays"]` and the `relays` list; clients need only configure the entry node and a single user API key to discover all 1-hop downstream nodes automatically.

### Step 6: Integrate Custom EDA Task Kind Adapters

Place a `manifest.json` (or `manifest.toml`) and wrapper script inside each subdirectory under `kinds.manifest_dirs` (see `adapters/examples/sim.spectre/`):

- The task process's working directory is the task directory; read-only input path mappings are supplied via `SEANCER_INPUTS` (JSON), normalized parameters are written to `args.json` in the working directory, and stdout/stderr are automatically redirected to `<kind>.log`.
- Before exiting, write optional `verdict`, `summary` (<= 64 KiB), and relative-path `outputs` to `result.json`, declare the manifest's `required_resources` in `server.toml`'s `[[resources]]`, and run `seancerd admin check` followed by `systemctl reload seancerd`.
- **Calibre 2025.2 Trio (`adapters/layout.calibre-{drc,lvs,pex}`) Essentials**: declare `{type = "tool", name = "calibre", version = "2025.2"}` in `server.toml` and ensure `backend.total_memory_mb` / `limits.batch.memory_mb` cover default memory quotas (DRC `8192 MiB`, LVS/PEX `16384 MiB`); maintain the read-only site rule catalog `/etc/seancer/calibre-pdks.json` (`0640` `root:seancer`), configure an isolated local-disk `0700` `CALIBRE_WORK_ROOT` (**must never overlap `data_root` or any read-only rule tree**), and set `CALIBRE_ALLOW_CUSTOM_RULE` to `"false"` on locked-down multi-user nodes.

### Step 7: Agentless Multi-Node Fleet Operations with `seancer-ops` (Optional)

Without installing any extra agents on servers or opening management ports, administrators can build `seancer-ops` locally, write a `fleet.toml`, and manage the entry and all private compute nodes over standard OpenSSH (via CLI or an embedded loopback Web GUI):

```bash
CGO_ENABLED=0 go build -trimpath -o seancer-ops ./cmd/seancer-ops
seancer-ops --fleet ./fleet.toml status                             # Concurrently inspect service, tasks, disk, and digests across all nodes
seancer-ops --fleet ./fleet.toml user create alice --quota 500GiB   # Creates user on fleet.entry by default (or pass --node)
seancer-ops --fleet ./fleet.toml deploy bin ./seancerd --all --restart
seancer-ops --fleet ./fleet.toml ui                                 # Launch loopback-only graphical operations console
```

## 2. Critical Pitfall Prevention Rules

1. **Never Place `data_root` or SQLite on NFS**: `data_root` and `db_path` must reside on a local filesystem (ext4 / XFS). SQLite WAL shared memory (`-shm`) and `flock` locking on `data_root/serve.lock` frequently hang or corrupt databases on NFS.
2. **Prerequisites for `py.run@1` and EL9 cgroup v2 Delegation**: enabling `kinds.enable_builtin_py_run = true` (or external kinds with `grant_task_token = true`) requires both `backend.isolation = "cgroup_bwrap"` and a non-empty `server.internal_url` (`basic` mode provides no untrusted-code isolation and startup rejects it outright). On EL9 systems (RHEL 9 / Rocky 9), you must use a **system-level** systemd service with `Delegate=yes` (`systemd-run --user` commonly lacks `cpu` controller delegation, causing `VerifySandbox` startup self-checks to fail).
3. **Disable Reverse Proxy Buffering on Both Sides**: Nginx `location /v1/` (which also covers `/v1/relays/{name}/v1/*`) must set `proxy_request_buffering off;` and `proxy_buffering off;`, with `proxy_read_timeout`/`proxy_send_timeout` greater than `max(limits.max_wait_s, limits.call.max_runtime_s) + 15s`; otherwise large uploads, `logs --follow`, and event long-polling will stall or fail with `504`.
4. **Single-Hop Relay Auth and Private Network Exposure Boundaries**: `/v1/relays/{name}/v1/*` **accepts only long-lived user API keys** (rejecting ephemeral task `SEANCER_TOKEN`s and multi-hop requests already carrying `X-Seancer-Relay-Hop`). Downstream `[gateway]` is disabled by default and must never be exposed directly to the public internet when enabled; if internal firewalls block direct ports, bind downstream to `127.0.0.1:8080` and reach it from the entry via a controlled internal tunnel or SSH port forward. Store shared keys in a systemd `EnvironmentFile` (`root:seancer`, mode `0640`) referenced via `gateway_key_env` / `key_env`.
5. **Protect `data_root` Instance Identity (Prevent Spurious Client TOFU Blocks)**: the `instance_id` generated on initial setup is persisted in both SQLite `server_meta` and `<data_root>/instance_id` (`seancerd` refuses to start if they disagree). When migrating or expanding the same logical node, move `data_root` and the database intact; when wiping and rebuilding a fresh node from scratch, never manually copy the old `instance_id`.

## 3. Reference Manuals (Read On Demand)

- Complete `server.toml` field defaults and validation constraints, systemd/Nginx production templates, custom `manifest.json` adapter contract, and Calibre 2025.2 trio deployment spec: see [references/server-config.md](references/server-config.md)
- Single-node `seancerd admin` commands, `seancer-ops` agentless multi-node SSH fleet operations (CLI / Web GUI), single-entry rollout checklist, graceful upgrades/backups, and troubleshooting manual: see [references/operations.md](references/operations.md)

### Live binary upgrades

Keep `LimitCORE=0` in the service unit to avoid core files from repeated tool crashes.

With `KillMode=process` and `Delegate=yes` installed, use atomic binary replacement and restart one shim-aware daemon at a time. Keep its host, service account, cgroup layout and storage intact. Running shims are adopted and offline receipts are settled at completion time. Retry connections during the short restart window and verify progress before continuing. Host reboots and lost shims without receipts still interrupt tasks. Drain before those maintenance operations.
