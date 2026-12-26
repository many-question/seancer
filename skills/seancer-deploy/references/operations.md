# `seancerd` Operations, Multi-Node Rollout, and Troubleshooting Manual

This document strictly matches the `cmd/seancerd/main_linux.go`, `cmd/seancerd/admin_linux.go`, `internal/server/`, `internal/ops/`, `deploy/fleet.example.toml`, and `docs/ops.md` source implementations.

## 1. Full `seancerd admin` Command Quick Reference

All administrative commands use the uniform syntax `seancerd admin --config <path> <subcommand>` (`--config=<path>` is also accepted), open no network sockets, and operate safely alongside a running daemon via local SQLite WAL. **Always run them as the same service account as `seancerd` (`sudo -u seancer`)** (otherwise `user create` creates `0700` directory trees owned by `root` that the daemon cannot access). When `server.toml` enables `[[relays]]` or `[gateway]` backed by environment-variable keys, source the corresponding `seancerd.env` into the process before invoking `admin` (because `admin` runs full `server.toml` validation on startup):

| Command Syntax | Purpose & Output |
|---|---|
| `seancerd admin --config /etc/seancer/server.toml status` | Single-line summary of instance and runtime state: `instance_id`, `users`, `journal_mode`, `pending_fs_ops`, `isolation`, `sandbox_verified`, `free_bytes`, `queued`, `running`, `active_tasks`, `trash` |
| `seancerd admin --config /etc/seancer/server.toml user create <NAME> [--quota <SIZE>]` | Create a user, initialize `users/<user_id>/home/data/` and `_internal/` directories, and print the internal `user_id`. `<SIZE>` accepts binary units (e.g., `500GiB`, `2TiB`), raw byte integers, or `default` |
| `seancerd admin --config /etc/seancer/server.toml user disable <NAME>` | Immediately disable a user (all long-lived API keys, active `SEANCER_TOKEN`s, and relayed gateway requests immediately return `401 unauthorized`) |
| `seancerd admin --config /etc/seancer/server.toml user enable <NAME>` | Re-enable a disabled user |
| `seancerd admin --config /etc/seancer/server.toml key create <NAME> [--desc <TEXT>]` | Issue a long-lived API key for the user; **prints the plaintext token to stdout only once**, storing only the prefix and SHA-256 digest in SQLite |
| `seancerd admin --config /etc/seancer/server.toml key list <NAME>` | List the user's keys ordered by creation time: `<key_id> <key_prefix> "<desc>" <created_at> <active\|revoked_at>` |
| `seancerd admin --config /etc/seancer/server.toml key revoke <ID_OR_PREFIX>` | Revoke a key by full `key_id` or `key_prefix` |
| `seancerd admin --config /etc/seancer/server.toml quota set <NAME> <SIZE_OR_DEFAULT>` | Close and settle the prior storage billing interval before updating the user's storage quota; pass `default` to revert to global `limits.storage_bytes` |

> Note: `admin status` runs as a standalone offline inspection process and does not execute the daemon's startup sandbox probe, so `sandbox_verified=false` in its output is an expected static value; sandbox verification is enforced on `seancerd serve` startup (failing startup outright if verification fails).

---

## 2. Single-Entry Multi-Node Rollout Checklist

For a topology of "1 public entry gateway (`entry.example.org`) + N private compute nodes (`worker-a`, `worker-b`)", verify each step in order:

1. **Generate High-Entropy Shared Gateway Keys** (use a distinct key per downstream node to limit blast radius):
   ```bash
   openssl rand -hex 32
   ```
   Write each key to `/etc/seancer/seancerd.env` (owner `root:seancer`, mode `0640`) on both the entry and matching downstream node, add `EnvironmentFile=-/etc/seancer/seancerd.env` to each `seancerd.service`, and reference them via `gateway_key_env` and `key_env`.
2. **Establish Private Network Connectivity & Firewall Rules**:
   - **Direct Private Network Mode**: bind downstream nodes to a controlled private address (e.g., `10.0.10.21:8080`) and allow inbound TCP only from the entry node's private IP.
   - **Firewall-Restricted / SSH Tunnel Mode**: if downstream firewalls forbid direct inbound service traffic, bind downstream `seancerd` to `127.0.0.1:8080` only, forward entry localhost `127.0.0.1:18081` to downstream `127.0.0.1:8080` over a managed systemd `autossh`/SSH tunnel or internal tunnel, and set the entry `[[relays]]` `url` to `"http://127.0.0.1:18081"`.
3. **Create Users and API Keys on the Entry Node Only**:
   - Keep `[gateway] enabled = true` and `auto_create_user = true` on downstream nodes.
   - Administrators only need to source `seancerd.env` as the service account on the entry node and run `user create alice` and `key create alice`—no need to replicate user/key provisioning on every worker. To ban a user globally, running `user disable alice` on the entry immediately blocks all relayed traffic (if downstream nodes also issue direct private keys, disable the user there too).
4. **End-to-End Smoke Tests**:
   ```bash
   # 1. Verify the entry advertises features=["relays"] and its downstream list
   curl -sS -H "Authorization: Bearer $SEANCER_KEY" https://entry.example.org/v1/info

   # 2. Verify single-hop access to downstream /v1/info (returns downstream's own instance_id and triggers downstream user auto-creation)
   curl -sS -H "Authorization: Bearer $SEANCER_KEY" https://entry.example.org/v1/relays/worker-a/v1/info
   ```

---

## 3. `seancer-ops` Agentless Multi-Node Fleet Operations (CLI and Embedded Web GUI)

`seancer-ops` (`CGO_ENABLED=0 go build -trimpath -o seancer-ops ./cmd/seancer-ops`) runs on the administrator's workstation and invokes system OpenSSH `ssh`/`scp` directly (BatchMode, 10s connect timeout, reusing SSH Agent, `~/.ssh/config`, and `ProxyJump`; automatically switches to Bash via stdin piping when a remote account's default shell is `csh`, and feeds read-only probes over stdin to remote `python3` querying SQLite with `?mode=ro` + `PRAGMA query_only=ON`). **No extra server-side agent installation or open management port is required.**

### 3.1 `fleet.toml` Inventory Configuration and Field Constraints

Resolved in order: `--fleet <PATH>` -> environment variable `SEANCER_OPS_FLEET` -> `<user-config-dir>/seancer/fleet.toml` (unknown fields are strictly rejected; **never store passwords or gateway keys in the inventory**, and all remote paths must be clean absolute paths matching `^/[a-zA-Z0-9_./+@-]+$`):

```toml
[fleet]
name = "prod"
entry = "entry"
# Optional: must list every node exactly once; if omitted, follows [[nodes]] order with entry placed last during rolling ops
rolling_order = ["worker-a", "worker-b", "entry"]

[[nodes]]
name = "entry"
role = "entry"                                   # "entry" | "worker"
ssh = "seancer-entry"                            # SSH alias for the service account running seancerd
sudo_ssh = "admin-entry"                         # Optional: passwordless sudo -n alias for system-level systemctl/journalctl and chcon
systemd_scope = "system"                         # "system" | "user"
service_name = "seancerd.service"                # Default "seancerd.service"
seancerd_bin = "/usr/local/bin/seancerd"
config_path = "/etc/seancer/server.toml"
data_root = "/var/lib/seancer"
env_file = "/etc/seancer/seancerd.env"           # Optional: auto-sourced before admin / status commands to load secret env vars

[[nodes]]
name = "worker-a"
role = "worker"
ssh = "seancer-worker-a"
systemd_scope = "user"
service_name = "seancerd.service"
seancerd_bin = "/opt/seancer/bin/seancerd"
config_path = "/opt/seancer/etc/server.toml"
data_root = "/srv/seancer/data"
env_file = "/opt/seancer/etc/seancerd.env"
adapter_dir = "/opt/seancer/adapters/sim.spectre" # Optional: deploy adapter target dir and collect run.py SHA-256
pdks_file = "/opt/seancer/etc/pdks.json"          # Optional: checked by pdk list for read-only PDK dirs and corners
pdks_root = "/srv/seancer-pdks"                   # Optional: enforces that all PDK roots in pdks_file stay under this directory
selinux_bin_type = "bin_t"                        # Optional: runs sudo -n chcon -t <type> before atomic binary swap in deploy bin
spectre_bin = "/opt/eda/bin/spectre"              # Optional: executable bit checked by status
log_file = "/srv/seancer/logs/seancerd.log"       # Optional: falls back to tail -n when journalctl --user is restricted
```

### 3.2 Full `seancer-ops` Command Quick Reference

All commands accept leading global flags `[--fleet <PATH>]` and `[--json]` (plus `seancer-ops --version`). Exit codes are fixed: `0` (all target nodes succeeded), `1` (at least one node failed), `2` (usage, inventory, or local artifact validation error).

| Command Syntax | Target Selection & Key Semantics |
|---|---|
| `seancer-ops status [--node <NODE>]` | **Concurrent inspection** of all (or one) node: SSH reachability, `systemd` state, `seancerd` version & SHA-256, `admin status` (`instance_id`/`running`/`queued`/`pending_fs_ops`/`trash`), local disk usage & filesystem type, adapter `run.py` digest, PDK count, and `spectre_bin` executable check |
| `seancer-ops pdk list [--node <NODE>]` | **Concurrently verifies** variants, corners, directory existence, non-symlink file counts, and **service-account read-only status (`read_only`)** for PDKs listed in `pdks_file` (automatically skips symlinks and never exposes underlying private paths or model file contents) |
| `seancer-ops service status [--node <NODE> \| --all]` | Concurrently queries service state and `admin status` for a single node or the entire fleet |
| `seancer-ops service start\|stop\|restart (--node <NODE> \| --all) [--force]` | Requires explicit `--node` or `--all`. `--all` rolls serially in `rolling_order`; `stop`/`restart` enforces `running == 0` beforehand (refuses if non-zero or unreadable unless `--force` is passed); `start`/`restart` automatically re-verifies `systemctl is-active` and `admin status` afterwards |
| `seancer-ops logs <NODE> [--lines <1..10000>]` | Fetches recent logs from a node (default `100` lines; uses `tail -n` when `log_file` is configured, otherwise `journalctl -u`) |
| `seancer-ops user list [--node <NODE>]` | Read-only listing of all users, enabled/disabled status, quotas, and active key counts on the target node (**defaults to `fleet.entry`** when `--node` is omitted) |
| `seancer-ops user create <USER> [--quota <SIZE>] [--node <NODE>]` | Creates a user and initializes directories on the target node (default `fleet.entry`) |
| `seancer-ops user enable\|disable <USER> [--node <NODE>]` | Enables or immediately disables a user on the target node (default `fleet.entry`) |
| `seancer-ops key list <USER> [--node <NODE>]` | Lists all key records for the user on the target node (default `fleet.entry`) |
| `seancer-ops key create <USER> [--desc <TEXT>] [--node <NODE>]` | Issues a long-lived API key on the target node (default `fleet.entry`), **printing the 64-hex-character plaintext token once** |
| `seancer-ops key revoke <ID_OR_8CHAR_PREFIX> [--node <NODE>]` | Revokes a key by full `key_id` (`key_...`) or 8-character prefix on the target node (default `fleet.entry`) |
| `seancer-ops quota set <USER> <SIZE_OR_DEFAULT> [--node <NODE> \| --all]` | Updates a user's storage quota on a single node (default `fleet.entry`) or across `--all` nodes (supports e.g. `500GiB` or `default`) |
| `seancer-ops deploy bin <LOCAL_ELF> (--node <NODE> \| --all) [--restart] [--force]` | Validates the local Linux `\x7fELF` header and SHA-256 first, uploads to a sibling `.tmp-*` file on the remote host, runs `sha256sum -c`, `chmod 0755`, and optional `chcon -t <selinux_bin_type>`, and swaps atomically via `mv -fT` only after all checks pass (auto-cleans temp files on failure); with `--restart`, checks `running == 0` first and verifies health after rolling restart |
| `seancer-ops deploy adapter <LOCAL_DIR> [--with-manifest] (--node <NODE> \| --all) [--restart] [--force]` | **Atomically updates only `<adapter_dir>/run.py` (`0755`) by default** to avoid clobbering node-specific paths in `manifest.json`; uploads and overwrites `manifest.json` (`0600`) only when `--with-manifest` is explicitly passed. Any node failure immediately trips the circuit breaker and halts subsequent rolling nodes |
| `seancer-ops ui [--listen 127.0.0.1:0] [--panel] [--exit-on-stdin-eof]` | Launches the loopback-only embedded Web operations console (random access token + same-port Origin protection) featuring 5 views: Fleet Overview, Node Details & Logs, Users/Keys/Quotas, Rolling Service & Deploy Controls, and Read-Only PDK Catalog |

---

## 4. Graceful Stop, Upgrades, and Node Migration

- **Graceful Stop and Binary Upgrades**:
  - `systemctl stop seancerd` (sending `SIGTERM`) stops accepting new connections, allows up to `30s` to drain in-flight HTTP requests, flushes a final billing heartbeat (`db.Tick`), and exits cleanly.
  - Note: in single-node `LocalBackend` mode, on restart the server cleanly marks local tasks that were `running` (or in the `dispatching` critical section) before shutdown as `failed` (`code: "system_error"`, `retryable: true`), while preserving `queued` (`dispatch_state = "none"`) tasks to resume scheduling after restart. Before upgrading, inspect `seancerd admin --config ... status` and prefer rolling restarts when `running=0`.
- **Backup and Migration Hard Rules**:
  - **In-Place Expansion / Migration Keeping Identity**: stop `seancerd`, then copy the entire `data_root` (including `<data_root>/instance_id`, `db/seancer.sqlite3*`, and `users/`) intact to the new disk or host. If `server.db_path` is explicitly configured outside `data_root`, migrate that SQLite database along with its sibling `-wal`/`-shm` files too. Clients see the identical `instance_id` and seamlessly continue using existing task handles and caches.
  - **Clean Wipe and Rebuild as a New Node**: if you delete the database and historical files to initialize from scratch, you must also delete `<data_root>/instance_id` so the server generates a brand-new UUID, ensuring clients clearly receive `instance_changed` instead of sending old task handles to an empty database.

---

## 5. Common Troubleshooting Reference

| Symptom / Error Message | Root Cause | Resolution |
|---|---|---|
| `lock data root: resource temporarily unavailable` | Another `seancerd serve` process already holds `serve.lock` under the same `data_root`, or `data_root` was mistakenly placed on a network filesystem with broken flock semantics | Check for duplicate processes with `fuser /var/lib/seancer/serve.lock` or `systemctl status seancerd`; confirm `df -T /var/lib/seancer` reports local `ext4`/`xfs` |
| `cgroup delegation: ...` or `no delegated service subtree` | Under `isolation = "cgroup_bwrap"`, the process is not inside a dedicated delegated cgroup v2 subtree, or `+cpu +memory +pids` controllers are missing (common when running directly from a shell or EL9 user systemd) | Start via a system-level `/etc/systemd/system/seancerd.service` with `Delegate=yes`; verify `/sys/fs/cgroup/cgroup.controllers` includes `cpu memory pids` |
| `sandbox mount: ...` or `expected EROFS` | Host kernel disables unprivileged User Namespaces (e.g., `kernel.unprivileged_userns_clone=0` or RHEL `user.max_user_namespaces=0`), or configured `bwrap_path` is not executable | Check `sysctl user.max_user_namespaces` (set non-zero, e.g., `15000`), or install `bubblewrap` and verify permissions on `bwrap_path = "/usr/bin/bwrap"` |
| `py.run requires cgroup_bwrap and server.internal_url` | `enable_builtin_py_run = true` is set while `backend.isolation` is still `"basic"` or `server.internal_url` is empty | Set `internal_url = "http://127.0.0.1:8080"` and switch to `isolation = "cgroup_bwrap"` |
| Client receives `502` (`relay upstream unavailable`) accessing a relay node | Entry node cannot reach `[[relays]].url` (downstream stopped, internal firewall dropping packets, or SSH tunnel disconnected) | Run `curl -v <relay.url>/v1/info` directly from the entry host (should immediately return HTTP `401`; if it times out or refuses connection, fix the worker daemon, firewall, or tunnel) |
| Client receives `401 unauthorized` accessing a downstream node via relay | (1) Entry `gateway_key_env` and downstream `key_env` values mismatch or were not exported into systemd; (2) Downstream lacks `[gateway] enabled = true`; (3) User is `disabled` on downstream or `auto_create_user` is turned off; (4) Caller mistakenly passed an ephemeral task `SEANCER_TOKEN` | Verify matching env var names and exact key values (no trailing whitespace) in both `EnvironmentFile`s; verify downstream `[gateway]` config, `admin key list`, and user state |
| `pending_fs_ops > 0` or `trash` accumulates indefinitely in `admin status` | Daemon is stopped (has not started yet to replay post-crash journal), or local disk is full / mounted read-only preventing background `Janitor` from completing `rename`/`unlink` | Check `df -h` and `dmesg` for disk errors; start `seancerd serve` so it replays and drains `pending_fs_ops` in order before cleaning `_internal/trash` in the background |
