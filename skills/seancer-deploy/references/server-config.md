# `seancerd` Configuration, Deployment Templates, and Adapter Reference

This document strictly matches the `internal/server/config/`, `internal/server/kinds/`, `internal/server/backend/`, and `deploy/` source implementations.

## 1. Complete `server.toml` Configuration Options and Defaults

`seancerd` enforces strict unknown-field checking when loading TOML: any undefined key causes startup to fail immediately.

### 1.1 `[server]` (Core Listener and Storage Paths)

| Key | Type | Default | Source Validation Constraints & Description |
|---|---|---|---|
| `name` | string | `"seancer"` | Required non-empty; returned in `name` of `GET /v1/info` |
| `listen` | string | None (required) | `host:port` format (e.g., `"127.0.0.1:8080"`), port must be a valid `uint16` |
| `internal_url` | string | `""` | Fixed loopback/intranet URL (`http://` or `https://`) injected into user programs as `SEANCER_URL`. **Required** when `enable_builtin_py_run` is enabled or any external kind sets `grant_task_token = true` |
| `data_root` | string | None (required) | Data root directory on local disk (e.g., `"/var/lib/seancer"`); NFS is strictly prohibited |
| `db_path` | string | `"<data_root>/db/seancer.sqlite3"` | Primary SQLite database file path; must reside on local disk |
| `db_synchronous` | string | `"FULL"` | Fixed validation to `"FULL"` in current release (ensures idempotency records, state, and fs journals survive power loss) |
| `billing_cycle` | string | `"monthly_utc"` | Fixed validation to `"monthly_utc"` in current release (`GET /v1/usage` defaults to UTC calendar month start) |

### 1.2 `[price]` and `[quotes]` (Pricing and Quotes)

| Section.Key | Type | Default | Source Validation Constraints & Description |
|---|---|---|---|
| `price.unit` | string | `"CNY"` | Non-empty currency/unit string (client `cheapest_available` requires candidate nodes to share the same unit) |
| `price.storage_per_gb_min` | float | `0` | Storage unit price per GiB (1024^3 bytes) per minute; finite non-negative number |
| `price.cpu_per_core_min` | float | `0` | Base compute unit price per CPU core per minute; finite non-negative number |
| `price.memory_per_gb_min` | float | `0` | Base compute unit price per GiB (1024 MiB) memory per minute; finite non-negative number |
| `[[price.tiers]]` | table array | disabled | Optional load-based compute multipliers (`min_load > 0` unique, `multiplier > 0`, sorted ascending; `< first min_load` defaults to `1x`) |
| `quotes.ttl_s` | int | `600` | Quote validity TTL in seconds; must be `> 0` |
| `quotes.max_tasks_per_quote` | int | `200` | Maximum task submissions covered by a single explicit quote; must be `> 0` |
| `quotes.implicit_max_tasks` | int | `20` | Reuse limit for equivalent quotes generated when submitting without an explicit quote; must be `> 0` |

Set non-zero base compute rates before enabling `[[price.tiers]]` (e.g., `0.5 -> 2x`, `0.8 -> 4x` as in `deploy/server.example.toml`). Nodes project the incoming request onto host 5-minute CPU load, host memory usage, and scheduler CPU/memory reservations, taking the maximum ratio (explicit quotes scale by issued `max_tasks`; direct submits project one task or the full batch sum). Inspect the current zero-addition baseline via `seancer servers --json` (`price.multiplier`). On an idle 16-core node, a single 8-core request already projects to `50%` (`2x`). Storage pricing is unaffected.

### 1.3 `[limits]` (Quotas and Per-Task Limits Across Three Modes)

All numeric fields must be positive integers (`> 0`), and all resource caps across the three modes (`call`, `batch`, `service`) must be positive:

| Section.Key | Default | Description |
|---|---|---|
| `budget.cap`, `budget.refill_amount`, `budget.refill_period_s`, `budget.refill_anchor` | `0` / `""` | Enables overdraftable compute wallets when `cap` and `refill_period_s` are positive (`refill_amount > 0`); optional whole-second RFC3339 `refill_anchor` (e.g. `2026-01-01T00:00:00+08:00`) aligns refill boundaries to a fixed wall-clock schedule. Per-node by default unless `server.cluster_wallet = true`. Manage via `seancer-ops user show alice`, `user credit alice add 50`, and `user budget alice --cap default` |
| `limits.max_user_cpu`, `limits.max_user_memory_mb` | `0` | Per-user aggregate concurrent reservation cap across all three modes (`0` = unlimited). Inspect via `seancer-ops user show alice` and override/reset via `user limits alice --cpu 4 --memory-mb default` |
| `limits.max_active_tasks` | `2000` | Maximum concurrent non-terminal (`queued` + `running`) tasks per user |
| `limits.max_batch_submit` | `100` | Maximum subtasks in a single `POST /v1/tasks/batch` request |
| `limits.storage_bytes` | `1099511627776` (1 TiB) | Default per-user storage quota in bytes (overridable per user via `admin quota set`) |
| `limits.max_upload_bytes` | `10737418240` (10 GiB) | Per-file upload size cap in bytes for `PUT /v1/files/{name}` |
| `limits.max_wait_s` | `60` | Maximum single long-poll wait duration in seconds for `?wait=N` |
| `limits.call.{cpu, memory_mb, max_runtime_s}` | `4`, `8192`, `60` | Per-task resource caps for synchronous `call` queries |
| `limits.batch.{cpu, memory_mb, max_runtime_s}` | `64`, `262144`, `604800` | Per-task resource caps for queued `batch` compute jobs |
| `limits.service.{cpu, memory_mb, max_runtime_s, max_per_user}` | `1`, `2048`, `604800`, `8` | Per-task resource caps and per-user concurrency limit for long-running `service` tasks |

### 1.4 `[backend]` (Local Execution Backend and Sandbox Isolation)

| Key | Type | Default | Source Validation Constraints & Description |
|---|---|---|---|
| `type` | string | `"local"` | Execution backend type (`"local"`) |
| `isolation` | string | `"basic"` | `"basic"` (trusted fixed adapters and single-host testing only) or `"cgroup_bwrap"` (required for production and `py.run`) |
| `total_cpu` | int | `64` | Total schedulable CPU cores on this node (`> 0`) |
| `total_memory_mb` | int | `262144` | Total schedulable memory in MiB on this node (`> 0`) |
| `pids_max` | int | `256` | Hard per-task cgroup `pids.max` process/thread cap under `cgroup_bwrap` (`> 0`) |
| `kill_grace_s` | int | `5` | Grace period in seconds between `SIGTERM` and escalation to `SIGKILL` (`> 0`) |
| `cgroup_root` | string | `""` | Optional. When empty, automatically detects the systemd delegated subtree from `/proc/self/cgroup`, moves the daemon into a `daemon` leaf, and enables `+cpu +memory +pids`; may also be set to an explicit pre-delegated absolute path |
| `bwrap_path` | string | `""` | Optional. When empty, uses the built-in Linux User/Mount/PID/IPC Namespace sandbox helper; if set, must be an absolute path starting with `/` (e.g., `"/usr/bin/bwrap"`) |

### 1.5 `[retention]`, `[[resources]]`, and `[kinds]`

| Section.Key | Type | Default | Source Validation Constraints & Description |
|---|---|---|---|
| `retention.call_s` | int | `86400` | Retention period in seconds for terminal `call` tasks and directories; **strictly requires `>= 86400` (24 hours)** |
| `retention.events_s` | int | `604800` | Event log retention period in seconds (7 days, `> 0`) |
| `retention.max_events_per_user` | int | `200000` | Maximum retained event entries per user (`> 0`) |
| `retention.unpacked_cache_max_bytes` | int | `107374182400` (100 GiB) | Total byte cap for the shared `_internal/unpacked` cache (`> 0`) |
| `retention.max_unpack_bytes` | int | `21474836480` (20 GiB) | Max total unpacked bytes for a single archive (`> 0`, zip-bomb protection) |
| `retention.max_unpack_files` | int | `100000` | Max file entry count for a single archive (`> 0`) |
| `[[resources]]` | array | `[]` | Resources declared by this node: `{type = "pdk"\|"tool"\|"runtime", name = "...", version = "..."}` |
| `kinds.enable_builtin_echo` | bool | `true` | Built-in three-mode test kind `echo@1`; **must remain `true`** |
| `kinds.enable_builtin_py_run` | bool | `false` | Built-in Python program kind `py.run@1`; setting `true` requires `isolation = "cgroup_bwrap"` and `server.internal_url != ""` |
| `kinds.manifest_dirs` | string[] | `[]` | Directories scanned recursively for external `manifest.json` / `manifest.toml` files |

### 1.6 `[[relays]]` (Entry Relay Table) and `[gateway]` (Downstream Trust Configuration)

- **Unified Cluster Wallet (Optional)**: set `server.cluster_wallet = true` on both entry and managed workers with an identical `price.unit`. Entry enables `[budget]` and `[[relays]]` with `[gateway]` disabled; workers enable `[gateway]` only and omit all `[budget]` keys (including `refill_anchor`) and enabled relays. Charges aggregate by matching entry `username`, and wallet balances/policies are managed only on the entry node. Internal `POST /v1/_gateway/sync` is polled directly by the entry every 2 seconds; >10s sync staleness pauses new compute dispatch on affected workers (check `stale_relays` via `seancer-ops user show` before adjusting balances).
- **Entry Side `[[relays]]`** (whenever at least one entry has `disabled = false`, `GET /v1/info` automatically advertises `features: ["relays"]`):
  - `name`: relay target alias, length `>= 2`, characters restricted to `[A-Za-z0-9._-]`, unique within an entry node.
  - `url`: downstream base URL (`http://` or `https://`; credentials, `?` query strings, and `#` fragments are forbidden).
  - `disabled`: boolean, defaults to `false`.
  - `gateway_key_env` (recommended) or `gateway_key`: mutually exclusive (setting both fails); when enabled, the key must be non-empty, have no leading/trailing whitespace, and contain no `\r`/`\n`/`\0`.
- **Downstream Side `[gateway]`**:
  - `enabled`: boolean, defaults to `false`.
  - `key_env` (recommended) or `key`: mutually exclusive; required when `enabled = true`, verified in constant time against the incoming `X-Seancer-Gateway-Key` header from the entry.
  - `auto_create_user`: optional boolean, defaults to `true`; automatically initializes the user and directory tree with `limits.storage_bytes` on the first request carrying a new entry-authenticated username (`X-Seancer-Gateway-User`).

---

## 2. `systemd` and Nginx Production Template Highlights

### 2.1 System-Level `systemd` Unit (`/etc/systemd/system/seancerd.service`)

```ini
[Unit]
Description=Seancer task server
After=network.target

[Service]
User=seancer
Group=seancer
StateDirectory=seancer
StateDirectoryMode=0700
UMask=0077
LimitCORE=0
Delegate=yes
# For cgroup_bwrap choose ONE layout before starting jobs.
# systemd >= 254 with empty backend.cgroup_root:
# DelegateSubgroup=daemon
# Older systemd with backend.cgroup_root="/sys/fs/cgroup/seancer.slice/tasks":
# Slice=seancer.slice
# ExecStartPre=+/bin/sh -ec 'cd /sys/fs/cgroup/seancer.slice && mkdir -p tasks && echo "+cpu +memory +pids" > tasks/cgroup.subtree_control && chown seancer cgroup.procs tasks tasks/cgroup.procs tasks/cgroup.subtree_control'
TasksMax=infinity
EnvironmentFile=-/etc/seancer/seancerd.env
ExecStart=/usr/local/bin/seancerd serve --config /etc/seancer/server.toml
ExecReload=/bin/kill -HUP $MAINPID
# Leave detached task shims alive when stopping the daemon.
KillMode=process
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

- Keep `LimitCORE=0` in `[Service]` to suppress ordinary core files from the daemon and its tools. If the kernel pipes dumps to a collector, check its retention settings separately.
- **`Delegate=yes` Is Essential**: during `cgroup_bwrap` startup, `seancerd` runs a real probe (`VerifySandbox`) that verifies writes to read-only mounts return `EROFS`, creates a temporary child cgroup under the delegated subtree, writes `memory.max`, `memory.swap.max`, `cpu.max`, and `pids.max`, and migrates a probe child process. Missing controller delegation causes startup to fail immediately.
- The repository template `deploy/seancerd.service` omits `EnvironmentFile` by default; when using `[[relays]]` or `[gateway]` with environment-variable keys, add `EnvironmentFile=-/etc/seancer/seancerd.env` and store shared keys in `/etc/seancer/seancerd.env` (`chmod 0640`, owner `root:seancer`, e.g., `SEANCER_GW_KEY_WORKER_A=...`) so both the `seancer` daemon and `sudo -u seancer ... admin` can read it.

### 2.2 Nginx TLS 1.3 + SNI + mTLS Reverse Proxy

- Include `deploy/nginx.example.conf` inside Nginx's `http {}` block on a dedicated listener (Nginx >= 1.19.4) and bind `seancerd` to `server.listen = "127.0.0.1:18480"`. Keep loopback `server.internal_url` aligned with the same port (e.g., `http://127.0.0.1:18480`). Replace the example hostname, certificate chain, private key, client CA, and CRL path, tune per-certificate rate limits (`$ssl_client_serial`), then run `nginx -t` and reload.
- Only handshakes presenting the matching SNI enter the protected virtual host (`ssl_reject_handshake on` on the default host); clients must pass both TLS 1.3 client-certificate verification and Seancer API Key auth. Bare-IP clients configure matching `server_name`. Reload Nginx after rotating certificates or updating the CRL.
- Block `/v1/_gateway/` and `/` publicly, forward only public API headers (`Authorization`, `X-Seancer-Relay-Hop`, `Content-Type`, `Range`) so all `X-Seancer-Gateway-*` headers are dropped, keep internal cluster wallet sync on a private network, and keep request/response buffering and `proxy_next_upstream` disabled.
- `/v1/relays/{name}/v1/{path...}` also sits under the `/v1/` prefix, so this block automatically covers all 1-hop relay traffic with no extra `location` block needed.
- If you increase `limits.max_upload_bytes`, `limits.max_wait_s`, or `limits.call.max_runtime_s`, raise `client_max_body_size` and `proxy_read_timeout`/`proxy_send_timeout` accordingly.

---

## 3. Custom External Task Kind Adapter Specification

`seancerd` recursively scans `kinds.manifest_dirs` for `manifest.json` or `manifest.toml`. All top-level keys must be lowercase, `null` values and unknown fields are rejected, and `kind` cannot shadow built-in `echo` or `py.run`.

### 3.1 Manifest Fields and Example (`/etc/seancer/kinds.d/sim.spectre/manifest.json`)

```json
{
  "kind": "sim.spectre",
  "version": "1",
  "title": "Run a Spectre netlist",
  "description": "Supply a self-contained netlist as the netlist input. Standard output and diagnostics are saved in sim.spectre.log.",
  "modes": ["call", "batch"],
  "requires_sandbox": false,
  "grant_task_token": false,
  "licenses": ["spectre"],
  "required_resources": [{"type": "tool", "name": "spectre", "version": "1"}],
  "default_resources": {"cpu": 1, "memory_mb": 1024, "max_runtime_s": 60},
  "required_inputs": ["netlist"],
  "inputs": {"netlist": "Spectre input file"},
  "outputs": {"log": "Captured simulator output"},
  "params": {"type": "object", "additionalProperties": false, "properties": {}},
  "env": {"SPECTRE_BIN": "/usr/bin/spectre"},
  "exec": ["python3", "./run.py"]
}
```

- **Path Resolution & Sandbox Visibility**: arguments in `exec` starting with `./` resolve relative to the directory containing `manifest.json`. Under global `backend.isolation = "cgroup_bwrap"` (declaring `requires_sandbox = false` in a manifest does not bypass global isolation), the sandbox mounts only base system paths (`/usr/bin`, `/usr/lib`, `/usr/lib64`, `/bin`, `/lib`, `/lib64`, `/etc/ld.so.cache`, `/etc/hosts`, `/etc/resolv.conf`, `/etc/ssl/certs`, `/dev/{null,urandom,random}`), the adapter directory (`/run/seancer/adapter`, read-only), and pinned inputs (`/run/seancer/inputs/<key>`, read-only). External tool binaries and their shared libraries/dependencies must therefore be visible inside the sandbox (e.g., installed under standard paths such as `/usr/bin`, or run dedicated trusted-EDA worker nodes with `isolation = "basic"`).
- **Environment Variable Constraints**: keys in `env` must not begin with `SEANCER_`; when a task runs in `service` mode, any kind declaring non-empty `licenses` is rejected outright, and any environment variable ending in `_LICENSE_FILE` is stripped automatically.
- **Resource Matching**: every entry (`type`, `name`, `version`) in `required_resources` must match an entry declared in `server.toml`'s `[[resources]]`, or quoting and submission fail with `422 unsupported`.

### 3.2 Wrapper Script Runtime Contract (`./run.py`)

When the process starts, its current working directory is the writable task directory (`<kind>/<task_id>/`):

1. **Reading Parameters & Inputs**: read `args.json` (normalized `params` object) from the current directory and parse the `{input_name: read_only_file_path}` JSON map from `SEANCER_INPUTS`. The server also injects `SEANCER_TASK_ID`, `SEANCER_HOME` (root of the owner's file space: mounted read-only by the kernel under `cgroup_bwrap`, or pointing directly at the host path without kernel read-only protection under `basic`), plus `SEANCER_TOKEN` and `SEANCER_URL` when `grant_task_token = true`.
2. **Log Output**: stdout and stderr are already redirected to `<kind>.log` (e.g., `sim.spectre.log`); write output normally so clients can stream it via `seancer logs`.
3. **Writing Results**: before exiting cleanly (exit code `0`), optionally write a regular file `result.json` in the current directory (size <= 1 MiB, JSON-serialized `summary` <= 64 KiB, must not contain an `error` field; if `result.json` is omitted, the server defaults to `verdict: "none"`):
   ```json
   {
     "verdict": "none",
     "summary": {"exit_code": 0},
     "outputs": {"log": "sim.spectre.log"}
   }
   ```
   Paths inside `outputs` must be relative paths within the task directory (regular files or directories; symlinks escaping the task directory are strictly prohibited).

### 3.3 Calibre 2025.2 Trio (`layout.calibre-{drc,lvs,pex}`) Deployment Specification

The repository's `adapters/layout.calibre-drc`, `adapters/layout.calibre-lvs`, and `adapters/layout.calibre-pex` provide production layout verification adapters. Deploying them requires satisfying all configuration and security boundaries below:

1. **Resource Declarations & Default Memory Quotas**:
   - Declare the tool resource in `server.toml`:
     ```toml
     [[resources]]
     type = "tool"
     name = "calibre"
     version = "2025.2"
     ```
   - The three adapters declare `licenses = ["calibre-drc"]` / `["calibre-lvs"]` / `["calibre-pex"]` respectively (`service` mode disallowed), with default resources DRC `cpu = 2, memory_mb = 8192, max_runtime_s = 600`, LVS `cpu = 2, memory_mb = 16384, max_runtime_s = 600`, and PEX `cpu = 2, memory_mb = 16384, max_runtime_s = 1800` (under `basic` isolation, `LocalBackend` applies relaxed virtual-address `RLIMIT_AS` guards corresponding to `32 GiB` and `64 GiB` respectively). Ensure node `backend.total_memory_mb` and `limits.batch.memory_mb` cover these defaults.
2. **Manifest Environment Variables (`manifest.json` `env`) & Isolated `CALIBRE_WORK_ROOT`**:
   - `CALIBRE_BIN`: defaults to `"calibre"`; can be set to the absolute path of the installed Calibre executable (e.g., `"/opt/eda/calibre/bin/calibre"`). The adapters invoke standard Calibre flags (`-drc` / `-lvs` / `-xrc`) directly.
   - `CALIBRE_WORK_ROOT`: **strongly recommended to point explicitly to a dedicated local-disk `0700` directory** (e.g., `"/var/tmp/seancer-calibre"`, owned by `seancer:seancer`; falls back to the system temp dir if unset). **Hard Path Boundary**: `CALIBRE_WORK_ROOT` **must never equal, contain, or reside inside** the task working directory (`data_root`) or any PDK rule directory (adapters refuse to run on overlap). Each job creates a private `0700` `seancer-calibre-*` directory inside it for localized `seancer_{drc,lvs,pex}.rule` decks and intermediate databases, atomically publishes only final outputs into the task directory, and recursively cleans up on normal exit, error, or `SIGTERM` (`SIGKILL` cannot invoke cleanup hooks—pair with system `tmpfiles.d` to reap stale directories periodically).
   - `CALIBRE_PDKS_FILE`: defaults to `"/etc/seancer/calibre-pdks.json"`; set ownership to `root:seancer` and mode `0640` (admin-writable only, read-only to the service account).
   - `CALIBRE_ALLOW_CUSTOM_RULE`: defaults to `"true"` in manifests (allowing `--in rule_file=...` when `pdk` is omitted); because custom TVF decks can execute Tcl code, **set this to `"false"` on multi-user or locked-down production nodes** to enforce site-vetted static rules only.
   - `CALIBRE_ALLOW_SVRF_OVERRIDES`: defaults to `"true"`, independently controlling safe allowlisted `defines`, `variables`, and `svrf_overrides` (advertised in `--catalog` as `svrf_overrides_allowed`). Individual rules in `calibre-pdks.json` may optionally set `"allow_svrf_overrides": false` (or `true` when globally disabled) to override the node default.
3. **Unified `calibre-pdks.json` Schema and Redaction Config**:
   - All three adapters share one JSON catalog file organized by PDK name with `drc`, `lvs`, and `pex` subsections:
     ```json
     {
       "example28": {
         "root": "/srv/seancer-pdks/example28/calibre",
         "redact_prefixes": ["/home/"],
         "drc": {
           "default_rule": "cell",
           "rules": {
             "cell": {"file": "drc/drc_rule_cell"},
             "chip": {"file": "drc/drc_rule_chip"}
           }
         },
         "lvs": {
           "default_rule": "1p9m",
           "rules": {
             "1p9m": {"file": "lvs/calibre.lvs", "source_added": "lvs/source.added"}
           }
         },
         "pex": {
           "default_rule": "typical",
           "rules": {
             "typical": {
               "file": "rcx/calibre.rcx",
               "source_added": "rcx/source.added",
               "xcell": "rcx/xcell"
             }
           }
         }
       }
     }
     ```
   - Field constraints: `root` must be an existing read-only directory given as an absolute path; resolved paths for `file`, `source_added` (auto-fills missing `.subckt` blocks by subcircuit name before `.END` in LVS/PEX), and `xcell` (PEX `-pdb -xcell` cell table) must not escape `root`; `redact_prefixes` (list of prefixes starting with `/` without control characters), along with the temporary run dir, PDK dir, and absolute paths of `CALIBRE_BIN` and `CALIBRE_PDKS_FILE`, are all replaced with `[site]` in live and persisted logs (native reports retain raw tool output).
4. **Static Rule Localization and Override Boundaries**:
   - Multi-metal stacks, check categories, and RC parasitic corners remain pre-frozen as separate static `rule` files; when `CALIBRE_ALLOW_SVRF_OVERRIDES` is enabled, adapters accept only strictly allowlisted SVRF-stage `defines`, `variables`, and single-line `svrf_overrides` (blocking file/path/I/O, `INCLUDE`, `DRC/ERC CHECK TEXT`, `PEX NETLIST`, and TVF/Tcl escapes; Stage-1 Tcl variables outside `tvf::VERBATIM` still require static rules).
   - The localizing rewriter edits top-level standalone SVRF I/O statements (and PEX `GROUND` / `GLOBAL NETS` / three-zone SVRF overrides) in the primary rule file or direct `tvf::VERBATIM { ... }` blocks, and preserves `#ENCRYPT ... #ENDCRYPT` encrypted blocks byte-for-byte. Any I/O declarations managed by Seancer must reside at the unencrypted top level, and internal `INCLUDE` references must resolve properly when executed from the isolated temporary run directory.

### Reload boundaries

`seancer-ops service reload --node worker-a` checks configuration and manifests before sending SIGHUP through systemd. Check the journal for the outcome. SIGHUP can rotate inline gateway keys or switch to another variable already in the daemon environment. Restart the service to pick up changed values in a systemd `EnvironmentFile`. Reload supports manifests, resources, limits, retention, pricing, quotes, budget amounts and period, relay destinations, gateway credentials, backend capacity, PID limit and kill grace. Changing identity, listen address, storage paths, internal URL, cluster or gateway role, currency, wallet activation or anchor, isolation or built-in Python support requires restart. A rejected reload keeps the old settings. Correct the files before running admin commands.

`KillMode=process` lets task shims survive a daemon restart. Keep `Delegate=yes` and the same cgroup root, storage and service account. Run `systemctl daemon-reload` after installing the unit. Check the original task handles after restarting. Allow short HTTP and relay retries. Drain first for a legacy daemon, a host reboot or a complete shutdown.

For live restarts with `cgroup_bwrap`, choose one layout in the service template.

- On systemd 254 or newer, set `DelegateSubgroup=daemon` with `Delegate=yes` and leave `backend.cgroup_root` empty. The daemon starts in the leaf and uses its delegated parent for task groups.
- On older systems (including systemd 249 and 252), enable the template's `Slice=seancer.slice` and privileged `ExecStartPre=+` lines and set `backend.cgroup_root = "/sys/fs/cgroup/seancer.slice/tasks"`. Use a dedicated slice for this service only. The pre-start command enables controllers in the sibling task subtree and grants the service account migration rights via the common ancestor's `cgroup.procs`. Keep the service cgroup itself a leaf. Reserve `seancer-*` under the task root for this daemon. Recovery removes abandoned task groups there.

With an empty root and no `DelegateSubgroup`, drain fully before restarting. Live task groups can prevent systemd from starting the new daemon in the service root (status `219/CGROUP`). Drain before changing layouts and run `systemctl daemon-reload` after updating the unit.
