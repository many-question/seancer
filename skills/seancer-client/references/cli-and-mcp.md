# `seancer` Configuration, Full CLI Command, and MCP Tool Reference

This document strictly matches the `internal/client/config/`, `internal/client/cli/`, and `internal/client/mcp/` source implementations.

## 1. Configuration File Paths, Precedence, and Field Defaults

### 1.1 Loading Precedence (Later Overrides Earlier)

1. **Built-in defaults**
2. **User configuration file**: uses `SEANCER_CONFIG` if that environment variable is set; otherwise uses `seancer/config.toml` under the OS user config directory:
   - Linux: `$XDG_CONFIG_HOME/seancer/config.toml` (default `~/.config/seancer/config.toml`)
   - Windows: `%APPDATA%\seancer\config.toml`
   - macOS: `~/Library/Application Support/seancer/config.toml`
3. **Project configuration file `.seancer.toml`**: discovered by walking upward from the current working directory to the first `.seancer.toml`. **May only contain `[mcp]`, `[pack]`, `[routing]`, `[retry]`, and `[[rules]]`** (project `[[rules]]` are appended after user rules and matched in order); presence of `[client]` or `[[servers]]` fails immediately with an error.
4. **Per-task `route` section and CLI routing flags** (`--server`, `--exclude`, `--strategy`): allowed only when effective configuration has `routing.allow_override = true`.

### 1.2 Config Sections and Source Defaults

| Section / Key | Default | Description |
|---|---|---|
| `client.default_wait` | `"10s"` | Default wait budget for `seancer run` (`batch`/`service`) when `--wait` is omitted |
| `client.auto_fetch` | `"1MiB"` | Per-file size threshold for automatic downloads with `seancer result --fetch auto` |
| `client.state_dir` | Linux `~/.local/state/seancer` (or `$XDG_STATE_HOME/seancer`); Windows `%LOCALAPPDATA%\seancer` | Directory for the local SQLite WAL state database and `ui-prefs.json` |
| `[[servers]]` | `[]` | `name` (>= 2 chars, no `:`, `/`, or whitespace), `url`, one of three credentials (`key_env` / `key_cmd` / `key`), `disabled` (default `false`), `discover_relays` (default `true`, controls automatic expansion of 1-hop `relays` child nodes) |
| `pack.external_paths` | `[]` | Shared absolute path prefixes already present on the server (e.g., `["/pdk", "/tools"]`); netlist references under these paths are kept as-is without packing |
| `pack.absolute_paths` | `"error"` | Handling for other absolute path references: `"error"` (fail) or `"copy"` (copy into archive and rewrite references) |
| `routing.strategy` | `"cheapest_available"` | `"cheapest_available"` (under the same `price.unit`, prefer immediately runnable nodes with lowest per-minute compute price) or `"priority"` (follow `order`) |
| `routing.order` | `[]` | Ordered list of nodes to try under the `priority` strategy |
| `routing.quote_timeout` | `"3s"` | Parallel quoting timeout (`> 0`) |
| `routing.start_grace` | `"30s"` | Grace period for a single `batch` task chosen as immediately runnable under a non-`priority` strategy without affinity binding when it starts `queued` and overall wait budget remains (if still unstarted at expiry, conditionally withdraw via `?if_version=1` and re-route) |
| `routing.allow_override` | `true` | Whether CLI `--server`/`--exclude`/`--strategy` or per-task `route` sections may override routing policy |
| `routing.locality.{allow_transfer, max_transfer}` | `false`, `"2GiB"` | Whether cross-node references to existing files may be relayed via the client and per-task transfer cap (`parent`, `after`, and unfinished-task inputs are always strictly pinned to the same server) |
| `routing.affinity.{key, ttl}` | `""`, `"7d"` | Affinity grouping key (empty or `"none"` disables affinity; set `"label:campaign"` to opt in) and local affinity record TTL |
| `retry.{confirm_retries, max_attempts, switch_server}` | `2`, `2`, `true` | Confirmation retries to the original server on unknown submit outcome, max total attempts (including initial) for `retryable=true` runtime failures, and whether retries exclude failed nodes (when `true`, excludes failed instances; if `campaign` affinity or fixed server pinning leaves no other candidate, it will not retry on the failed server) |
| `mcp.{allow_purge, expose_kinds, max_wait}` | `false`, `[]`, `"30s"` | Whether to expose `seancer_purge` to MCP, list of task kinds to generate dedicated typed tools for (e.g., `["sim.spectre@1"]`), and max per-call wait cap for MCP tools |
| `[[rules]]` | `[]` | Matches `match = {kind, mode, labels}` (supports `*` wildcards) to merge `defaults = {params, resources, labels}` and override `routing`, `retry`, and `servers = {allow, deny}` |

---

## 2. Full CLI Subcommand and Actual Flag Quick Reference

All commands support global flags `--json`, `--quiet` (suppressing stderr progress/warnings), and offline `-h` / `--help` (exiting `0` without loading config or contacting servers); `seancer --version` is also supported. Standard commands output a single JSON object with `ok`/`exit_code` when stdout is non-TTY or `--json` is passed; exceptions: `events` always outputs newline-delimited JSON, `logs --follow` streams raw logs, `ui` outputs handshake JSON only when `--json` is explicitly passed, and `mcp` uses stdio JSON-RPC.

| Command & Arguments | Supported Flags | Key Semantics |
|---|---|---|
| `seancer config show` | `--effective` | Output effective configuration, `user_config_path`, and `project_config_path` (all keys redacted) |
| `seancer config add <name>` | `--url <url>`, `--key-env <ENV>` \| `--key-cmd <CMD>` \| `--key-stdin` \| `--key <KEY>`, `--ca-file`, `--client-cert`, `--client-key`, `--server-name`, `--proxy`, `--clear-tls`, `--disabled`, `--replace` | Add or update a node in user `config.toml` (refuses to modify `.seancer.toml`); when updating with `--replace` and omitting credential flags, the existing key is preserved. Changing target (including base path), CA, or SNI requires re-supplying credentials |
| `seancer config remove\|enable\|disable <name>` | None | Remove, enable, or disable a node in user config |
| `seancer servers` | `--accept <name>` | Probe enabled nodes and auto-discovered 1-hop relay nodes; `--accept` confirms acceptance of a changed `instance_id` |
| `seancer kinds` | None | Summarize task kinds and versions across all available nodes |
| `seancer kind <kind[@version]>` | None | Fetch full documentation, parameter schema, examples, and optional live `catalog` (PDKs/variants/corners/rules) for a kind (optionally pinned to `@version`) |
| `seancer plan [<kind[@ver]>]` | `-f <file>`, `--in k=v` (repeatable), `--set path=v` (repeatable), `--mode call\|batch\|service`, `--after <handle>` (repeatable), `--parent <handle>`, `--label k=v` (repeatable), `--wait <dur>`, `--run-id <id>`, `--server <name>`, `--exclude <a,b>` (repeatable), `--strategy <name>`, `--spread`, `--no-ref-rewrite` | Run completion, local packaging checks, and parallel quoting (`call` mode plans using local cached metadata without remote pre-quoting), outputting `placement` (including candidate `price_multiplier` when load tiers are configured, or `placements`, `task_servers`, `uploads_by_server` with `--spread`) and files to upload without uploading or submitting |
| `seancer run [<kind[@ver]>]` | Same as `plan` | Deduplicate-upload inputs and submit a single task or YAML/JSON multi-step workflow file (`tasks:` map). `--set` without a top-level prefix writes to `params.<key>`; also supports `resources.cpu=8`, `resources.memory=32GiB`, `resources.max_runtime=2h`; `--wait` accepts `0` (return handle immediately) and `inf` (wait until terminal; `call` mode always waits synchronously until completion) |
| `seancer status <handle>...` | None | **Strictly read-only** query for current state, runtime, and cost of one or more tasks (never triggers retries) |
| `seancer wait <handle>...` | `--timeout <dur>`, `--any` | Wait for all (or `--any` first) tasks to reach a terminal state; automatically retries eligible `retryable=true` failures and follows the `superseded_by` chain |
| `seancer result <handle>` | `--fetch none\|auto\|all\|<out1,out2>` (repeatable or extra output name args), `-o <dir>` | Fetch `verdict`, `summary`, `outputs`, and `error` of a terminal task and optionally download artifacts locally (`auto`/`all` skip directory outputs such as `raw_dir` while preserving `ref`; calling on a non-terminal task returns exit code `2`, `error_code: "not_terminal"`) |
| `seancer logs <handle>` | `--tail <n>`, `--follow` | Read the primary log incrementally via HTTP `Range` (`--tail` fetches only trailing lines; `--follow` streams until task completion) |
| `seancer explain <handle>` | None | Inspect locally recorded placement decisions and candidate exclusion reasons for the task |
| `seancer cancel <handle>...` | None | Withdraw queued tasks (refunding quote count if unstarted) or stop running tasks |
| `seancer ls` | `--state queued\|running\|succeeded\|failed\|canceled`, `--kind <kind>`, `--label k=v` (repeatable), `--server <name>` | List tasks on remote nodes |
| `seancer files ls <server>:[<dir>]` | None | `<server>:` lists `data/` files; `<server>:<kind>/<task_id>[/<subpath>]` recursively lists task directory files |
| `seancer files get <server>:<path> [<local>]` | `-o <local>` | Download a remote `data/` file or task directory file locally |
| `seancer files put <local> <server>:<name>` | None | Upload a single file directly to `<server>`'s `data/<name>` (`name` must not contain `/`) and record it locally |
| `seancer files rm [-r] <server>:<path>` | `-r` (task root `<kind>/<task_id>` only) | Delete `data/<name>` (`srv:data/<name>` and `srv:<name>` are equivalent), a file inside a terminal task directory, or an entire terminal task directory's outputs when ending with `/` (or with `-r <server>:<kind>/<task_id>`) |
| `seancer usage` | `--server <name>`, `--since <RFC3339>` | Query per-node storage usage (`used_bytes`/`data_bytes`/`tasks_bytes`/`quota_bytes`), active task counts, and cumulative compute/storage costs. When optional `budget.balance` is non-positive, new submissions avoid that node while already-queued tasks wait for refill (inspect `next_refill_at` and `refill_amount` to estimate recovery) |
| `seancer gc` | `--uploads <dur>`, `--task-files <dur>`, `--server <name>` \| `--all-servers [--include-relays]`, `--dry-run` | **At least one of `--uploads` or `--task-files` is required**. Scans remote non-terminal task `inputs` first to skip active references, then safely deletes expired `data/` files uploaded by this client matching the `(instance_id, user, path, sha256)` 4-tuple and expired terminal task outputs (by default scans only explicitly configured nodes; add `--all-servers --include-relays` to include live-discovered 1-hop relays) |
| `seancer purge` | `--server <name>` \| `--all-servers [--include-relays]` (choose one), `--cancel`, `--delete outputs,tasks,data`, `--label k=v` (repeatable), `--yes` (required) | Bulk-cancel non-terminal tasks and/or purge storage (cancellation requires explicit `--cancel`; omitting `--delete` guarantees no files are deleted; deleting `data` is forbidden when `--label` is set; `--all-servers` applies only to explicitly configured nodes unless `--include-relays` is explicitly passed) |
| `seancer events` | `--sub <name>`, `--wait <dur>` \| `--follow` (mutually exclusive), `--task <handle>`, `--server <name>` | **Strictly read-only** merged multi-node event stream emitting one JSON object per line. `--sub` persists the cursor and bound `--task` filter locally (changing filters for the same subscription name returns exit code `2`) |
| `seancer emit <server> x.<type>` | `--task <handle>`, `--data <JSON>` | Publish a custom `x.*` event to the specified node (`--data` <= 64 KiB; `--task` must belong to the same `<server>`) |
| `seancer mcp` | None | Start the newline-delimited JSON-RPC MCP server on stdin/stdout |
| `seancer ui` | `--listen <host:port>`, `--panel`, `--exit-on-stdin-eof`, `--allow-origin <origin>` (repeatable) | Start the authenticated loopback-only web console server (see [ui-and-shells.md](ui-and-shells.md)) |

**Cross-Node Workflow Spreading (`--spread` / `route.spread: true`)**: opt-in for multi-task `batch` workflows (`>= 2` tasks; requires `routing.allow_override`, cannot combine with `--server` or `priority`). Default workflow submission stays atomic on one server. Preview with `seancer plan --spread -f workflow.yaml` (`placements`, `task_servers`, `uploads_by_server`). Internal dependencies and shared effective affinity keys stay co-located; shared local files are deduplicated per `(instance_id, user)`. If a partial failure returns `partial: true`, inspect `tasks`, `pending`, and `failed_server`, and re-run with the same `--run-id` (within 23 hours on `submit_unknown`) to recover without duplicating already-accepted parts.

> **Automatic Netlist & Multi-File Packaging Rules**: when a local input is a directory or a netlist containing relative references (`.scs` tracks `include`/`ahdl_include` by default and switches to `.include`/`.inc`/`.lib`/`.hdl` inside `simulator lang=spice` blocks; `.sp`/`.cir`/`.spi` track `.include`/`.inc`/`.lib`/`.hdl`; `.cdl` tracks `.INCLUDE`), `plan`/`run` automatically packs from the nearest common ancestor into `<name>-<sha256[:8]>.tar` (respecting `.seancerignore`) and compares the full remote `sha256` to skip redundant uploads. References to files already on the server must include the server prefix, e.g., `entry:top-9f86d0e1.gds`. For `sim.spectre@1` circuit simulation parameters see [spectre-sim.md](spectre-sim.md); for Calibre 2025.2 (`layout.calibre-{drc,lvs,pex}@1`) layout verification see [calibre-verify.md](calibre-verify.md).

---

## 3. Exit Codes (`0–7`) and Common `error_code` Handling Guidelines

| `exit_code` | `ok` | Meaning | Standard Agent / Script Action |
|---:|---|---|---|
| `0` | `true` | Read-only query succeeded, or `run`/`wait`/`result` task is `succeeded` with `verdict != "fail"` | Read `summary` and `outputs` normally |
| `1` | Depends on handle presence | Task failed during execution (`state == "failed"`), or runtime retry aborted due to input change (`retry_stopped`) | Inspect `error.code`/`error.message` or `logs --tail` and fix inputs/params |
| `2` | `false` | Argument/usage error, incompatible price unit or kind version, `not_terminal` (calling `result` on a running task), `filter_changed` | Fix flags, pin `kind@version` explicitly, or wait for terminal state before calling `result` |
| `3` | `false` | `no_server`: all candidate nodes were filtered out | Inspect each node's `excluded` reason in `placement.candidates` (e.g., missing PDK, limit exceeded, insufficient quota) |
| `4` | Depends on handle presence | Wait budget exhausted while task is still in progress (including `--wait 0`), or another process holds the same `run_id` submission lease | With a `handle`, continue via `wait` or `events`; without a `handle` (same `run_id` lease timeout), re-run `run` with the same `run_id` |
| `5` | `false` | Network/server error, unknown submit outcome, or idempotency/identity conflict | **Only when `error_code == "submit_unknown"`** (and `< 23h` since first send), re-invoke `run` with the **same `run_id`** to confirm and recover; for `idempotency_expired`, `idempotency_deleted`, `idempotency_payload_mismatch`, `identity_changed` (identity changed during confirmation/binding), or `instance_changed` (identity changed during server probe), stop retrying and verify with `ls`/`servers` |
| `6` | `true` | Task was canceled (`state == "canceled"`) | Follow cancellation handling branch |
| `7` | `true` | Task finished executing normally (`state == "succeeded"`), but design check failed (`verdict == "fail"`, e.g., DRC/LVS violations) | Tool execution itself succeeded; read violation details in `summary` and fix the design |

---

## 4. Complete `seancer mcp` Tool Inventory and Orchestration Rules

`seancer mcp` exposes the following tools over stdio. Every tool returns JSON text containing top-level `ok` and `exit_code` (MCP `isError` is set to `true` whenever `ok != true`):

| MCP Tool Name | Required Parameters | Optional Parameters | Description |
|---|---|---|---|
| `seancer_kinds` | None | None | List task kinds and versions across all available nodes |
| `seancer_kind` | `kind` | None | Inspect documentation, parameter schema, and examples for `kind` or `kind@version` |
| `seancer_servers` | None | `accept` | Inspect node status and limits; pass node alias in `accept` to confirm a new `instance_id` |
| `seancer_plan` | `task` | None | Preview placement and uploads for a single task or `{tasks: {...}}` workflow |
| `seancer_run` | `task` | `wait_s`, `run_id` | Submit a single task or workflow; **agents should always generate and pass a unique `run_id`** |
| `seancer_status` | `handles` (string[]) | None | Read-only status query for multiple task handles (does not trigger retries) |
| `seancer_wait` | `handles` (string[]) | `timeout_s`, `any` | Wait for tasks to reach terminal state (per-call wait capped by `mcp.max_wait`; triggers automatic retries) |
| `seancer_result` | `handle` | `fetch`, `out_dir` | Fetch terminal task result and optionally download outputs (`none\|auto\|all\|<name>`) |
| `seancer_logs` | `handle` | `tail` (default `200`) | Read trailing `tail` lines of the primary log in chunks; returns `log` / `text` |
| `seancer_cancel` | `handles` (string[]) | None | Withdraw or stop specified tasks |
| `seancer_files` | `op`, `ref` | `src`, `dst` | `op` is `ls`, `get` (with `dst`), `put` (with `src`), or `rm`; `ref` uses `<server>:<path>` |
| `seancer_usage` | None | `server` | Query storage usage, quotas, and cycle costs |
| `seancer_gc` | At least one of `uploads` or `task_files` | `server`, `uploads`, `task_files`, `dry_run` | Safely clean up expired historical uploads or terminal task outputs by age threshold (omitting both returns a parameter error) |
| `seancer_events` | `sub` | `wait_s`, `max`, `task` | Pull new events for a persistent subscription (returns `gaps` if events were missed; when truncated by `max`, cursor advances only to the last delivered sequence) |
| `seancer_emit` | `server`, `type` | `task`, `data` | Emit a custom `x.*` event |
| `seancer_explain` | `handle` | None | Inspect locally recorded placement details for the task |
| `seancer_purge` | Exactly one of `server` or `all_servers: true` | `server`, `all_servers`, `delete`, `cancel`, `labels` | **Not registered by default** (exposed only when `mcp.allow_purge = true`); `cancel: true` must be passed explicitly, omitting `delete` guarantees no files are deleted, and deleting `data` is forbidden when `labels` is set |
| `run_<kind>[_v<ver>]` | None | `params`, `inputs`, `resources`, `mode`, `labels`, `route`, `after`, `parent`, `wait_s`, `run_id` | Strongly typed dedicated submission tools auto-generated from server JSON Schema when `mcp.expose_kinds` is configured (appends `_v<ver>` automatically when multiple versions of the same `kind` are exposed) |

**MCP Wait Budget Note**: per-call wait budgets for `seancer_run` (`wait_s`), `seancer_wait` (`timeout_s`), and `seancer_events` (`wait_s`) are all clamped to `min(requested_seconds, mcp.max_wait)` (default `30s`). Consequently, when submitting a synchronous `call`-mode task via `seancer_run`, you must ensure the effective wait budget satisfies `min(wait_s, mcp.max_wait) >= resources.max_runtime_s` and `wait_s != 0`, or the client rejects it before submission with `exit_code: 2`. For longer-running tasks, always submit in `batch` mode and follow up incrementally with `seancer_wait` or `seancer_events`.

### TLS / mTLS Gateways

```sh
seancer config add entry --url https://192.0.2.10 --key-env SEANCER_ENTRY_KEY \
  --ca-file credentials/team/ca.crt --client-cert credentials/team/client.crt \
  --client-key credentials/team/client.key --server-name gateway.example.org --proxy direct
```

- Relative paths resolve against the user config directory. When `ca_file` is set, only CAs in that file are trusted. `client_cert` (chain allowed) and unencrypted PEM `client_key` must be paired (each `<= 1 MiB` regular file); mTLS enforces TLS 1.3 minimum and defaults to `proxy = "direct"` (other entries default to `"env"`). Set `server_name` to the certificate DNS SAN when connecting by IP to an SNI-gated gateway (HTTP `Host` also follows `server_name` while preserving the URL port).
- Web/Desktop/VS Code UI picks bundles from `<user_config_dir>/credentials/<name>/`. Changing the target URL, CA, or SNI requires re-supplying credentials. Clear TLS fields with `--replace --clear-tls`, inspect per-entry TLS diagnostics with `seancer servers --json`, and never upload or print private keys.
