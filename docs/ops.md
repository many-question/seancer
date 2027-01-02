# seancer-ops Fleet Operations

`seancer-ops` runs on an administrator workstation using the system OpenSSH client, reusing your SSH agent, trusted hosts, `~/.ssh/config`, and `ProxyJump` configuration. On the server side it invokes the existing `seancerd admin` subcommand—no extra server agent, daemon upgrade, or management port is required.

## Prepare the Fleet Inventory

Build from the repository root, copy the [example inventory](../deploy/fleet.example.toml) to your workstation, adjust it for your cluster, and run a status check first:

```sh
CGO_ENABLED=0 go build ./cmd/seancer-ops
./seancer-ops --fleet ./fleet.toml status
./seancer-ops --fleet ./fleet.toml ui
```

The inventory path is resolved in order from `--fleet`, the `SEANCER_OPS_FLEET` environment variable, and `<user config dir>/seancer/fleet.toml`. Unknown fields are strictly rejected. Restart the UI after modifying the inventory.

- `[fleet]` defines the cluster `name` and default `entry` node. The optional `rolling_order` must list every node exactly once; when omitted, nodes run in declaration order with `entry` last.
- Each `[[nodes]]` entry specifies a unique `name`, `role` (`entry` or `worker`), service-account SSH alias `ssh`, `systemd_scope` (`user` or `system`), and clean remote absolute paths `seancerd_bin`, `config_path`, and `data_root` (no spaces, `..`, or shell metacharacters). `service_name` defaults to `seancerd.service`.
- SSH and SCP run in batch mode with a 10-second connect timeout. Remote login shells may be `csh`; scripts are stripped of CR and piped into Bash via stdin. Inspection requires remote Python 3.6+ standard library, systemd, GNU coreutils, and `findmnt`. If `seancerd admin` requires environment variables, set `env_file` to a Bash environment file trusted by the service account. Never put secrets or keys directly in `fleet.toml`.
- User-scoped services are controlled over `ssh`. System-scoped start/stop/restart, `journalctl`, and optional SELinux `chcon` use `sudo_ssh` (defaulting to `ssh`) with `sudo -n`. The service account must be able to read the config and database and write to deployment target directories. When a user-scoped service cannot read `journalctl --user`, set optional `log_file` to read logs via `tail -n`.
- Set `adapter_dir`, `spectre_bin`, and `pdks_file` as needed. `pdks_file` follows the [adapter PDK catalog format](../adapters/sim.spectre/pdks.example.json). Optional `pdks_root` restricts the directory tree allowed for inspected model roots.

## Inspection and User Management

```sh
seancer-ops status --json
seancer-ops service status --node worker-a
seancer-ops logs worker-a --lines 100
seancer-ops pdk list
seancer-ops user list
seancer-ops user create alice --quota 10GiB
seancer-ops user disable alice
seancer-ops user enable alice
seancer-ops key create alice --desc "batch jobs"
seancer-ops key list alice
seancer-ops key revoke abcdef12
seancer-ops user budget alice --cap 1000 --refill-amount 100 --period-s 3600
seancer-ops user credit alice add 50
seancer-ops user show alice
seancer-ops user limits alice --cpu 8 --memory-mb default
seancer-ops quota set alice default --all
```

`status` inspects all nodes in parallel using a single SSH connection per node. `pdk list` additionally counts non-symlink files, checks whether the service account has write permissions, and lists variant/corner names while skipping symlinks. Both accept `--node` to target one node and never return raw model paths or contents.

On nodes with compute wallets enabled, `user credit alice add 50`, `sub 10`, and `set -20` adjust real-time available balance (top-ups may exceed the automatic refill cap), and individual budget policy overrides accept `default` to inherit node settings. By default wallets are managed per node. In the web UI, the user card's Wallet action queries `admin user show` on demand; `user list` does not compute live balances.

Per-user concurrency limits aggregate reservations across all three modes (`0` means unlimited, `default` inherits node config, and omitted dimensions stay unchanged). Inspecting and updating user limits/wallets requires a `seancerd` build supporting those admin subcommands; `user list` remains backward-compatible with older databases.

**Unified cluster wallet**: set `server.cluster_wallet = true` on both the entry gateway and every managed worker, using the same `price.unit` across the cluster. Configure `[budget]` and enabled `[[relays]]` on the entry node only; on workers enable `[gateway]` and omit all `[budget]` settings. Create matching usernames on the entry node first, and run `seancer-ops user show`, `user credit`, and `user budget` on the entry node only. If `user show` reports `stale_relays`, verify connectivity, gateway keys, and `price.unit` before adjusting credits. Workers that lose sync for more than 10 seconds pause new dispatches and catch up automatically upon reconnect; before decommissioning a worker, drain running tasks and confirm a clean sync so no unreported compute cost is lost.

User, key, and quota commands default to the `entry` node and accept `--node`. `quota set` also supports `--all` (each target node must already have the user). `user list` queries `[server].db_path` (or `<data_root>/db/seancer.sqlite3`) in read-only mode; on older Python versions without `tomllib`, standard single-line quoted `db_path` entries are supported. `key create` prints the plaintext token once—avoid logging or redirecting its output. `key revoke` accepts a full key ID or an 8-character prefix.

Interactive terminals render tables by default. With `--json` or non-TTY stdout, commands return JSON containing `ok`, `fleet`, `entry`, and per-node `results` (each with node name, role, duration, success flag, and data or error). Exit code `0` means all target nodes succeeded, `1` means at least one node failed, and `2` indicates CLI usage, inventory, or local artifact validation errors.

## Rolling Maintenance

```sh
seancer-ops service start --node worker-a
seancer-ops service stop --node worker-a
seancer-ops service restart --all
seancer-ops deploy bin ./seancerd --all --restart
seancer-ops deploy adapter ./adapters/sim.spectre --node worker-a
```

Service lifecycle and deployment commands require either `--node` or `--all`. Before stopping or restarting a node, `seancer-ops` checks the running task count and aborts if tasks are running or status cannot be read. `--force` bypasses this guard and may interrupt active tasks. Note that the check cannot prevent a new task from starting between the check and the stop signal. After `start` or `restart`, `is-active` and `admin status` are verified in order; rolling operations stop immediately on the first failure, reporting only attempted nodes.

Deployments validate local artifacts first (binaries must carry an ELF header). Files are uploaded to temporary files in the target directory, verified with `sha256sum`, chmodded, and optionally labeled via `selinux_bin_type`, then atomically swapped in place. Deployments do not restart services unless `--restart` is specified, and already-replaced files are not rolled back automatically. Adapter deployments update only `run.py` by default; pass `--with-manifest` explicitly to overwrite node-specific `manifest.json` files.

## Local Web GUI

Run `seancer-ops ui` and open the full URL printed in the terminal. `--panel` switches to a compact layout, `--json` prints a single-line startup handshake, and `--exit-on-stdin-eof` exits cleanly when stdin closes. `--listen` defaults to `127.0.0.1:0` and accepts loopback addresses only. The printed URL contains a per-session secret token—do not share or log it.

The **Cluster** tab shows node health, logs, and restart controls. The **Users & Keys** tab supports switching target nodes, copying newly issued keys immediately, and clearing the displayed key once the dialog closes. The **Deploy & PDKs** tab takes local paths on the machine running `seancer-ops`; double-check target nodes and overwrite options before submitting.

### Maintenance

```sh
seancer-ops service reload --node worker-a
seancer-ops drain on --node worker-a --reason "planned upgrade"
seancer-ops status
seancer-ops drain off --node worker-a
```

Status queries the entire fleet by default. Use `--all` with reload or drain to target the fleet. Reload runs `admin check` before `systemctl reload` on each target. Verify acceptance in the journal. SIGHUP can rotate inline gateway keys or switch to another variable already in the daemon environment. Restart the service to pick up changed values in a systemd `EnvironmentFile`. Drain blocks new local work until explicitly cleared. Check both running and queued counts before restarting.

### Binary upgrades

Install the unit with `KillMode=process` and `Delegate=yes` and run `systemctl daemon-reload` first. Drain legacy nodes before the first upgrade. Between shim-aware versions, replace the binary atomically and restart one node at a time, keeping the data root, database and cgroup layout unchanged. The CLI restart guard still checks running jobs. Use drain for a quiet window or restart the updated unit directly for a live handoff.

Running jobs survive a daemon restart. Allow HTTP and relay clients to reconnect after a brief gap, typically 1–2 seconds. Check job IDs, progress and capacity before moving on. Stopping the unit alone leaves jobs running. A host reboot or a lost shim without a receipt still interrupts the job.
