# seancer Client Specification

> Status: Draft 1.0-draft. This document defines the scheduling, configuration, CLI, and MCP interfaces of the seancer client. For the client-server protocol, see [protocol.md](protocol.md).

## 1. Positioning

**The agent only says *what* to do; seancer decides *where* to run it and *how* to submit it.**

An agent submits a task request: task kind, local inputs, and parameters. Everything that follows is handled automatically by the client:

```text
Task request ─▶ Resolve      ─▶ Quote & place  ─▶ Upload        ─▶ Submit        ─▶ Track          ─▶ Result
                Fill defaults   Request quotes    Upload only      Attach quote     Merge events
                Fill resources  from servers      changed files    No duplicate     Retry on failure
                                                                   submissions
```

| Stage | What the client does automatically | How to intervene |
|---|---|---|
| Resolve | Merges defaults and resource requests from configuration; identifies local files and server references | Specify explicitly in the task specification |
| Place | Requests quotes from candidate servers and selects according to the scheduling strategy; decides whether to reroute while queued | `[routing]` in configuration, or the `route` section in the task specification |
| Upload | Packages multi-file inputs, names files by content hash, and uploads only files absent from the server | Preview with `seancer plan` |
| Track | Merges events across multiple servers; automatically retries retryable failures on another server | `[retry]` configuration |
| Result | Returns structured summary, elapsed time, and cost; can automatically download small files | `--fetch` |

**The client depends only on the core protocol and contains no task-kind-specific logic.**
- Knowledge of task kinds comes from each server's kind specifications.
- Default parameters and resources for a given kind are written in `[[rules]]` in configuration.
- Adding a new task kind on a server does not require upgrading the client.

## 2. Servers and References

### 2.1 Server Identity

- Each server in configuration has a local `name` and a `url`. `name` is purely a local alias used in handles and CLI commands.
- On first connection, the client records the server's `instance_id`. If the same URL later returns a different `instance_id`, the backend is no longer the original server. The client disables it and reports `instance_changed`. After verifying the change, run `seancer servers --accept <name>` to accept the new identity.
- Users are completely isolated and handles are meaningful only to the owning user, so aliases do not need to be globally unique.

### 2.2 Reference Syntax

| Syntax | Meaning |
|---|---|
| `hz-a/tsk_01JBX3K9…` | Task on server `hz-a` (used in CLI arguments, `after`, `parent`, and `params` references) |
| `hz-a:top-9f86d0e1.gds` | File in the server's `data/` directory |
| `hz-a:sim.spectre/tsk_01JBX3K9…/psf` | File in a server task directory |
| `./tb.scs`, `C:\work\tb.scs` | Local file |

- The server name in `<name>:<path>` is at least two characters long, so it cannot be confused with a Windows drive letter.
- Any path without a server name prefix is always a local path, including a bare filename like `tb.scs`. To reference a file in a server's `data/` directory, you must write `<name>:<filename>`.

**References in `params`**: If a string value in `params` is a task handle or a server file reference, the client does two things:

1. Pins the task to that server (§4.4).
2. Rewrites the value into server-local form before submission.

For example, if a monitor program's parameters include the handle of the task it monitors, it is handled this way. Pass `--no-ref-rewrite` to disable this behavior.

### 2.3 Automatic Relay Discovery

When connecting to a configured server whose `info.features` includes `"relays"` (Protocol §7.3) and whose `discover_relays` is `true` (default; see §5.2), the client automatically discovers and attaches its downstream relay nodes:

- **Single-hop virtual node expansion**: Each `name` in `info.relays` is expanded into a virtual server node whose base URL is fixed to `<gateway.url>/v1/relays/<name>` (with any trailing `/` stripped from `<gateway.url>`), directly reusing that gateway's authentication credentials. **Expansion is strictly 1 hop (never recursively expanding a relay node's own `relays`).**
- **Alias conflict rules**: When a relay name collides with an explicitly configured `[[servers]]` entry, the explicit configuration takes precedence and the relay entry is skipped. When multiple gateways expose a relay node with the same name, following the order of `[[servers]]` in configuration, the first gateway keeps `<name>` and later ones are automatically qualified as `<gateway_name>.<name>` (or skipped if the qualified name still collides).
- **Independent identity verification and local cache**: Each auto-discovered relay node has its own `instance_id`, independently recorded and verified against its expanded URL (§2.1); when its identity changes, accept it with `seancer servers --accept <alias>` as usual. The discovery mapping is cached in the local state database (bound to its parent gateway and that gateway's `instance_id`), allowing single-handle commands such as `status`, `logs`, `cancel`, `result`, and `explain` to resolve the target address directly while syncing additions and removals on the next connection to the gateway.
- **Configuration boundary**: Auto-discovered relay nodes participate normally in placement routing, status and usage observation, event subscriptions, MCP, and UI, but are **never written back to the user's `config.toml`**.

## 3. Task Specification

### 3.1 Format

A task specification can be written as a YAML or JSON file, or provided entirely through CLI flags (§6). Its fields match the protocol's task specification, with the following conveniences:

```yaml
kind: sim.spectre
mode: batch
inputs:
  netlist: ./tb/tb_ota.scs        # Local file: packaged and uploaded with its includes
params:
  pdk: pdk28@1.3
  corner: tt
resources: {cpu: 8, memory: 32GiB, max_runtime: 2h}
labels: {campaign: ota-opt-7}
```

| Convenience | Description |
|---|---|
| Durations written as `"2h"`, memory as `"32GiB"` | Converted to `max_runtime_s` and `memory_mb` (binary units: `1 MiB = 1 MB = 1024 × 1024 bytes`, `1 GiB = 1024 MB`; fractional converted values are rounded up, and like `cpu`, must be positive integers ≥ `1`) |
| Local paths or server references in `inputs` | See §2.2 and §3.3 |
| Task handles in `after` or `parent` | Rewritten to bare task IDs before submission and pins the task to that server (§4.4) |
| `kind` written as `sim.spectre@2` | Selects only servers offering version `2` of that kind (§4.4); split into `kind: "sim.spectre"` and `kind_version: "2"` when sent to the server (if `@<version>` is omitted but the selected server declares a `version`, that `kind_version` is filled in automatically) |
| Defaults from configuration | Merged from matching `[[rules]]`, with values in the task specification taking precedence |
| `request_id` | Do not write manually. The client automatically generates it when atomically registering `run_id` and its lease in a SQLite transaction, and persists it together with the target server, request payload, and initial send timestamp before sending the request (§4.3, §8) |

A task specification may also include a client-only `route` section to temporarily override scheduling. It is never sent to the server:

- `server`: target a specific server;
- `exclude`: exclude specific servers;
- `strategy`: scheduling strategy to use for this submission.

`route` takes effect only when `routing.allow_override = true` is configured. It is normally unnecessary.

### 3.2 Resource Requests

The protocol requires every task to specify `cpu`, `memory_mb`, and `max_runtime_s`, and all three must be positive integers ≥ `1` (fractional values are rounded up; values ≤ `0` exit with code 2). The client fills missing fields in the following order:

1. Values from the task specification or CLI flags;
2. `defaults.resources` from matching `[[rules]]` in configuration;
3. `default_resources` from each candidate server's kind specification.

If any field is still missing after the first two sources, during placement the client **fills it independently per candidate server using that server's own `default_resources`**, then checks that server's resource limits and requests a quote; any server that also does not provide `default_resources` is excluded. If the first two sources omit a field and no candidate server can supply all three, the command exits with code 2 and reports which field is missing. The actual resource specification adopted on the selected server is recorded in `placement.resources` (§4.6).

### 3.3 Uploads

**File naming**
- Local files are uploaded to the server's `data/` directory under the filename `<original-name>-<first-8-hex-of-SHA-256><ext>`, for example `top-9f86d0e1.gds`.
- Files with identical content get the same name. Before uploading, the client checks the server's file listing and skips files that already exist.
- Files with different content almost always get different names, so multiple agents uploading identically named local files concurrently will not overwrite each other.
- An 8-character digest has a tiny chance of colliding. Therefore, determining whether a file "already exists" compares the full `sha256` from the listing; if the name matches while the content differs, the client switches to a 16-character digest.

**Multi-file inputs**
- For netlists with includes, or when an input itself is a directory, the client archives them into a tar file (also content-named) and writes `{"file": "ota_tb-3a7b91c2.tar", "entry": "tb.scs"}` in the task specification.
- For known netlist types, the client follows references to find files that must be archived together:

  | File | Tracked references |
  |---|---|
  | `.scs` | `include`, `ahdl_include`, and `.include`, `.lib` inside spice sections |
  | `.sp` `.cir` `.spi` | `.include`, `.inc`, `.lib`, `.hdl` |
  | `.cdl` | `.INCLUDE` |

- Reference handling rules:
  - Relative paths (including parent-directory references such as `../models/`): packaged together. The archive root is the **lowest common ancestor directory** of the entry file and all relatively referenced files, preserving the relative directory structure inside the archive; `entry` in the task specification is set to the entry file's path relative to that archive root.
  - Absolute paths under `pack.external_paths` (such as PDK installation directories): kept as-is and not packaged, assuming the same path exists on the server.
  - Other absolute paths: handled according to `pack.absolute_paths`. `error` (default) fails immediately; `copy` puts the file into the archive and rewrites the reference.
  - References that cannot be resolved statically (such as paths containing environment variables, macros, or parameter concatenation): fail immediately (exit code 2), prompting the user to explicitly archive the relevant directory or bundle before submitting.
- Directory packaging respects `.seancerignore`.

`seancer plan` lists the files to be uploaded, their sizes, and any preserved or rewritten references.

**Cleanup**

Content-based naming means every modified file adds a new version in `data/`, all of which consume storage quota and incur storage cost.

`seancer gc` handles cleanup (§6.2). Before deleting, it first queries the `inputs` of all non-terminal tasks on the server, skips files and task outputs still referenced by any non-terminal task, and deletes only two categories of files:
- Files in `data/` uploaded by this client as the current user that have been unused by tasks for longer than the specified duration and are not referenced by any non-terminal task (local upload history is stored isolated by `(instance_id, user, path, sha256)`; before deletion, only the current user's upload records are matched and verified against the full `sha256` in the server's file listing—if the current user has no matching record or the `sha256` mismatches, the file is skipped);
- Files in task directories for tasks that finished longer ago than the specified duration and whose outputs are not referenced by any non-terminal task (task records are preserved).

The client never deletes any files automatically.

### 3.4 Workflow Files

Multi-step workflows (such as LVS → PEX → post-layout simulation) can be written in a single file and submitted in one shot:

```yaml
tasks:
  lvs:
    kind: layout.calibre-lvs
    inputs: {layout: ./out/top.gds, schematic: ./top.cdl}
    params: {top: OTA}
  pex:
    kind: layout.calibre-pex
    after: [lvs]
    inputs: {lvs_db: "@lvs/svdb"}
    params: {top: OTA, rc_corner: cworst}
```

- Each entry under `tasks` is a `batch`-mode task specification whose key is its name within the file (must not contain `/` or start with `@`).
- `after` may contain task names from the same file (either `lvs` or `@lvs` is accepted; the client normalizes them to `@<name>` on submission; existing task handles on that server may also be mixed in).
- `@<name>/<path>` in `inputs` refers to a file in the directory of an upstream task in the same file (the referenced task must be **listed directly** in this task's `after`), and is rewritten uniformly to actual paths by `POST /v1/tasks/batch` on the server.
- **Whole-workflow placement and atomic submission**: All tasks in the file are placed together onto a single server. The client retains only servers that provide all required task kinds and satisfy all constraints, requesting quotes for each subtask separately (including each subtask's `kind_version`, omitting unbound `after` and `@<name>/<path>` references during quoting per Protocol §2.3; identical-spec subtasks may combine quoting via `count`):
  - **Batch `start_now` aggregation rule**: Subtasks in the workflow that have no intra-batch `after` upstream dependencies are called **entry tasks**. A server is considered "able to start immediately" only when the quotes for **all entry tasks** on that server have `start_now == true`. Under `cheapest_available`, the client prefers the server among those "able to start immediately" with the lowest sum of per-minute compute unit rates (`compute_per_min`) across all subtasks; if no server can start immediately, it picks the server among all candidates with the lowest sum of `compute_per_min` (comparing the sum of unit rates, not estimated total cost).
  - **Atomic submission and quote refresh**: After selecting a server and uploading inputs, the client calls `POST /v1/tasks/batch` for a **single atomic submission**, sharing a single `--run-id` and a single top-level `request_id` across the entire batch so no partial submission state can occur. If the initial submission receives `409 quote_invalid`, the client re-quotes the invalidated (or all) subtasks on that server and re-ranks candidates before deciding the target server (excluding the server or failing once consecutive failures exceed the limit). If a network interruption leaves the outcome unknown, the client strictly enters the confirmation phase in §4.3, locking onto the original server and original `request_id`.
- **No automatic withdrawal and rerouting**: In v1, workflow files (multi-task batch submissions) do not perform `start_grace` automatic withdrawal and rerouting; once a server is chosen, the workflow is submitted and waits in queue there.
- **Opt-in cross-node spreading (`--spread` / `route.spread: true`)**: By default, a workflow file stays atomic on one server. For multi-task `batch` workflows containing independent components (at least 2 tasks, no explicit `--server`, and not using `priority`), pass `--spread` on `plan`/`run` or set top-level `route.spread: true` (subject to `routing.allow_override`). The client validates acyclicity upfront, groups tasks by undirected internal `@task` dependency edges and explicitly configured affinity keys (a shared `campaign` label alone does not force co-location), simulates per-node capacity pressure to assign components (merging components mapped to the same server into one `POST /v1/tasks/batch` and deduplicating shared local uploads per `(instance_id, user)`), freezes the plan under a single parent `run_id` lease before the first POST, and commits each accepted part atomically. Partial failures never auto-rollback; `run` returns `partial: true`, known `tasks` handles, `pending` task names, and `failed_server`, and re-running with the same `--run-id` skips accepted parts and replays any locked in-flight part verbatim (stopping permanently on terminal `409` idempotency conflicts).
- Add a common label to tasks in a workflow (e.g., `labels: {campaign: ota-signoff-1}`) so they can be queried together with `seancer ls --label` or canceled and cleaned up together with `seancer purge --label`.
- The output contains one §6.3 structure per task, keyed by task name.

Submitting steps individually with `--after` also works, but placement then considers only the first task: if the selected server lacks a task kind needed by later steps, those later steps will have nowhere to run. Use a workflow file for multi-step pipelines.

## 4. Scheduling

### 4.1 Principles

- **Agents do not participate in scheduling**: An agent only submits tasks and waits for results; it does not need to know where a task landed or whether it is queued.
- **Scheduling is client policy**: Selecting a server and deciding whether to reroute while queued are client decisions. Policies live in configuration and can be adjusted at any time without affecting the protocol or agent usage.
- **Scope of this section**: Defines only the information available to the client, the general behavior of the default strategy, and the mandatory constraints. Exact strategy heuristics are left to implementation.

### 4.2 Available Information

| Information | Source | Purpose |
|---|---|---|
| Supported task kinds, versions, modes, and resource limits | `info`, `kinds` (cached) | Exclude servers that cannot execute the task |
| Remaining storage capacity | `usage` (cached) | Exclude servers that cannot fit the input files |
| Compute price and whether it can start immediately | Quotes | Rank the order in which servers are tried |
| Whether the task is queued after submission | Task state returned by submission | Decide whether to keep waiting or withdraw and reroute |
| Historical runtime and failure rate | Local state | Optional, e.g., avoiding servers that fail frequently |

### 4.3 Default Strategy and Submission Confirmation

The default strategy is `cheapest_available`. Its general procedure is:

1. Fill default resources independently per candidate server (§3.2), determine the `kind_version` to send (§4.4), and exclude servers that do not satisfy constraints (§4.4).
2. Request quotes in parallel from the remaining servers (including `kind_version`). When submitting multiple identical-spec tasks at once, set `count` in the quote request to the number of tasks; if the returned `max_tasks` is smaller than required, request additional quotes for the remaining count before submitting (excluding the server if the full count cannot be covered).
   - Servers returning `unsupported` or `bad_request` are excluded.
   - If no server returns a valid quote and at least one server returns `bad_request`, the task specification itself is likely invalid. The command exits with code 2 and reports the server's `message`.
   - **Price unit check**: `cheapest_available` compares only quotes sharing the same `price.unit`. If candidate servers returning valid quotes have different `price.unit` values, the client must not sort them numerically; the command exits with code 2 and prompts switching to the `priority` strategy or restricting to servers with the same unit.
   - **Ordering**: Sort in ascending order of per-minute compute rate `compute_per_min` (for workflow files, the sum of `compute_per_min` across tasks—not estimated total cost). Within the same `start_now` tier and equal `compute_per_min`, candidates that both expose `host_load` and/or `capacity` break ties by lower dynamic pressure `max(load1/cpu_count, 1 - free_cpu/total_cpu, 1 - free_memory_mb/total_memory_mb)` using only metrics present on both candidates (missing telemetry is never treated as zero load); remaining ties preserve `[[servers]]` configuration order (stable sort). `priority` and explicit `--server` are unaffected. `seancer plan` also reports equivalent `total_slots` and `free_slots` when `capacity` is available.
3. First, try submitting sequentially to servers that can "start immediately" (for a single task, quote `start_now == true`; for a workflow file, all entry task quotes have `start_now == true`, see §3.4) in the order above, attaching the corresponding quote and `kind_version`:
   - **Once an outcome becomes unknown**: **Stop placement immediately** (do not try any other candidates and do not proceed to step 4) and enter the confirmation phase below.
   - **Once confirmed accepted (`201`) but ineligible for automatic withdrawal**: Including workflow/batch submissions, `--wait 0` (or remaining wait budget of `0`), or a returned task object that **does not simultaneously satisfy** `state == "queued"`, `started_at == null`, and `version == 1` (for example, already `running`/terminal, or an idempotent replay whose `version > 1` or `started_at != null` indicates it previously started and was transparently requeued), **placement ends immediately** and the client remains on the current server to track or return (without proceeding to step 4).
   - **Conditional withdrawal and rerouting for single-task `batch`**: Only when a single-task `batch` submission returns `201`, simultaneously satisfies `state == "queued"` **and** `started_at == null` **and** `version == 1`, and `--wait` is greater than `0`, does the client wait up to the start grace period `routing.start_grace` (counted within the total `--wait` budget) using `?wait=…&until=started` for the task to leave `queued`:
     - If the task leaves `queued` within the grace period, or the total `--wait` budget expires before `start_grace`: placement ends and the task stays on the current server.
     - If `start_grace` expires (within the `--wait` budget) while the task is still `queued`, send `POST /v1/tasks/{id}/cancel?if_version=1`:
       - **Only when** `200` is returned and the response task satisfies both `state == "canceled"` **and** `started_at == null` is the task confirmed withdrawn without ever having started; after verifying the current `lease_epoch`, generate a new `request_id` and reroute to the next candidate server.
       - **In all other cases**—including `409 conflict` (`reason: "version_mismatch"`, indicating it started, was requeued after starting, or reached a terminal state), or `200` where `state != "canceled"` or `started_at != null` (e.g., an external scheduler started the task at the instant of withdrawal), or a lost `cancel` response where querying cannot confirm the task was canceled unstarted—**rerouting is strictly forbidden**; placement ends immediately and the client continues tracking on the current server.
4. **Fallback submission (strict precondition)**: **Only when after step 3 there is no accepted attempt (that has not been confirmed withdrawn) and no attempt in an unknown-outcome state** (i.e., step 3 had no candidates to try, or every attempted candidate was confirmed unaccepted on initial submission or confirmed withdrawn with `state == "canceled"` and `started_at == null`), submit to the remaining available candidate server with the lowest unit rate and let it queue there.

**Atomic `run_id` registration and `lease_epoch` mutual exclusion**

- **Atomic registration**: Before initiating the first submission (and generating `request_id`), the client atomically registers `run_id` and the current attempt via a **SQLite transaction (e.g., `BEGIN IMMEDIATE`) and a `run_id` unique constraint**, persisting: lease owner, expiration time `lease_expires_at`, a monotonically increasing **lease epoch `lease_epoch`** (initially `1`), target server (`name` and `instance_id`), user identity, `request_id`, actual request payload, and attempt reference timestamp `first_sent_at` (written when the attempt is atomically persisted).
- **Unexpired lease exclusion**: If another process currently holds an unexpired lease for that `run_id`, the current process **must not** generate a new `request_id` or resubmit; it only waits for the lease holder to write the result (if its own wait budget expires before completion, it exits with code `4` stating that another process is submitting that `run_id`).
- **Expired lease takeover**: If the original holder crashes and the lease expires, a takeover process atomically acquires the lease in a SQLite transaction by conditionally incrementing the epoch (`WHERE run_id = ? AND lease_epoch = ?`), and **strictly reuses** the persisted `request_id`, target server `instance_id`, user identity, and request payload to enter the confirmation phase below (never switching servers or changing `request_id`).
- **Verification before every send and state transition**: Before **every actual network request** (including what an old process believes is its initial send, confirmation resends, and automatic withdrawal requests), and before every attempt-state update or transition to a next attempt (including generating a new `request_id` to reroute after confirmed non-acceptance/withdrawal, and runtime retries), the holder must re-verify that it is still the lease owner, `lease_epoch` is unchanged, and the lease has not expired (`now < lease_expires_at`). For all persisted submission/confirmation requests, it must also verify `now < first_sent_at + 23h` (even if the process believes this is the first send, preventing duplicate execution if a process stalls between persisting and sending across the 24-hour idempotency window). If any condition is not met, stop immediately and exit.

**Strict boundary between initial submission and confirmation phase**

The client strictly distinguishes "initial submission" from the "confirmation phase after entering an unknown outcome":

1. **Initial submission phase** (first transmission of a given `request_id`):
   - **Confirmed accepted** (`200` or `201`): verify `lease_epoch`, then record the task handle, `version`, and related metadata.
   - **Confirmed not accepted**:
     - Pre-connection failure (DNS/TCP/TLS failure before the request was sent), or explicit `422 unsupported`, `503 busy`, `507 storage_full`: the server did not create the task; after verifying `lease_epoch`, generate a new `request_id` and try the next candidate server.
     - `409 quote_invalid`: re-handle quoting with a new `request_id` (single tasks re-quote; workflow files re-quote and re-rank per §3.4; `call` mode resubmits directly without a quote per the rule below).
     - Explicit `400 bad_request`, `401 unauthorized`, `404 not_found`, and `409 conflict` received on initial submission (e.g., `reason: "upstream_terminal"`): **must not blindly reroute**; exit immediately with the corresponding error (`400` exits with code `2`).
   - **Entering unknown outcome**: Connection dropped after sending the request, read timeout, or `500 internal`. Immediately lock onto the current server instance and current `request_id`, and transition to the **confirmation phase**.
2. **Confirmation phase after unknown outcome** (automatic confirmation retries, manual `--run-id` recovery, and expired-lease takeover confirmation **all share the exact same rules**):
   - **Never reroute automatically**: Strictly lock onto the persisted target server (verifying `instance_id` and user identity are unchanged), the original `request_id`, and the original request payload. **Throughout the confirmation phase, the client must never automatically reroute to another server or change `request_id` under any circumstances.**
   - **23-hour idempotency safety window**: The server's idempotency window is `recorded_at + 24h` (Protocol §4.7). Counting from `first_sent_at` written when the attempt was atomically persisted to leave a safety margin, every persisted submission and confirmation request checks `now < first_sent_at + 23h` before each actual send; once **23 hours** have elapsed (`now >= first_sent_at + 23h`), stop sending, preserve the unknown-outcome record, and exit with code `5` (`error_code: "idempotency_expired"`) to avoid creating a duplicate task past the window.
   - **Confirmation response handling**:
     - `200` or `201`: confirmed accepted; record the handle and latest state and proceed to normal tracking.
     - `409 conflict` (`reason` is `"idempotency_deleted"` or `"idempotency_payload_mismatch"`): **stop resending immediately** and exit with code `5` (with the corresponding `error_code`); do not retry, reroute, or change `request_id`.
     - **Any other failure or non-`200`/`201` response** (including connection failure, timeout, disconnect, `401`, `400`, `404`, `422`, `500`, `503 busy`, `507`, other `409`, or `instance_changed`): **never lift the "unknown outcome" lock and never treat it as unaccepted to reroute** (an earlier in-flight request may still have taken effect or be about to take effect; see Protocol §6). For transport/connection errors, `500`, and `503`, while within `retry.confirm_retries` attempts and within the 23-hour safety window, continue resending to the original server with short backoff; if `200`/`201` is still not received, stop and exit with code `5` (`error_code: "submit_unknown"`). All other clearly non-retryable errors stop immediately and exit with code `5` (retaining the lock record for manual or agent verification).

**New attempts use a new `request_id`**: A new `request_id` is generated only when rerouting after an initial submission is **confirmed not accepted**, when rerouting after a single-task grace-period withdrawal is **confirmed unstarted and canceled**, and during runtime failure retries.

**Other strategies**: `priority` is also provided; it tries servers in the configured `order` without comparing prices (and is therefore unaffected by differing `price.unit` values across servers). Additional strategies can be added as needed.

**`call` mode**: To keep latency low for instant queries, `call` mode does not send `POST /v1/quotes`:
- **Strategy and units**: Under `priority`, servers are tried directly in `routing.order` (taking precedence over locally cached prices). Under `cheapest_available`, only locally cached prices sharing the same `price.unit` are compared (if candidates have multiple differing cached `price.unit` values, the command likewise fails with exit code `2`, advising switching to `priority` or restricting servers; candidates without cached prices sort after candidates with cached prices, preserving `[[servers]]` order within each group).
- **Attaching quotes and invalidation refresh**: If a locally cached, unexpired quote with matching specification (including `kind_version`) and remaining task count exists, attach it; on `409 quote_invalid`, discard that cached quote and **resubmit directly without a quote** to that server using a **new `request_id`** to complete the query and cache the new equivalent quote (without sending an extra `POST /v1/quotes`). When no local cached quote exists, submit directly without a quote.

### 4.4 Constraints

Regardless of the strategy chosen, all of the following constraints must be respected.

**Exclusion filters**

| Exclusion reason | Condition |
|---|---|
| `disabled` | Disabled in configuration |
| `unreachable` | Connection failed |
| `instance_changed` | `instance_id` does not match the recorded value |
| `no_kind` | Does not offer the requested task kind |
| `kind_version` | Task kind version does not match the requirement (see below) |
| `no_mode` | Task kind does not support the required mode |
| `over_limit` | Requested resources (or batch task count) exceed the server's `info.limits` |
| `storage` | Remaining storage space cannot fit the files to be uploaded |
| `locality` | Task references content on another server (see below) |
| `affinity` | Affinity group is already pinned to another server (see below) |
| `policy` | Excluded by `servers.allow` or `servers.deny` in configuration |
| `no_quote` | Server returned `unsupported` or `bad_request` when quoting, or could not fill default resources |

When all servers are excluded, the command exits with code 3 and lists the exclusion reason for each server (except for cases explicitly specified to exit with code `2`, such as all candidates lacking default resources, or all quotes rejected with at least one server returning `bad_request`).

**Kind versions**

Task kinds are defined independently by each server, with incompatible changes identified by bumping `version` (Protocol §2.2, Protocol §7.1); a kind with no declared `version` is compatible only with that server itself and cannot be interchanged with other servers. The client enforces version consistency via the protocol's `kind_version` field:

- When a version is specified in the task description (`sim.spectre@2`), select only servers declaring `version == "2"`, and split it into `kind: "sim.spectre"` and `kind_version: "2"` in both quote and submission requests.
- When no version is specified:
  - If only 1 candidate server passes all other filters: if that server declares a `version`, automatically populate `kind_version`; if undeclared, omit `kind_version`.
  - If multiple candidate servers pass and **all declare the same non-empty `version`**: proceed with normal placement and automatically populate that `kind_version`.
  - If candidate servers have multiple distinct `version` values, **some declare a `version` while others do not (mixed candidates)**, or multiple servers do not declare a `version` (mutually incompatible): the client **must not blindly interchange across servers**; the command exits with code `2`, lists each candidate server's version, and requires explicitly specifying `kind@<version>` or constraining servers via rules/`--server`.
- During withdrawal rerouting and runtime-failure retries on another server, select only servers compatible with the original task's kind version (a server without a declared `version` is compatible only with itself), preserving the same `kind_version`.
- `seancer kinds` lists each kind's version on every server; `seancer kind <kind>[@<version>]` displays specifications, examples, and the optional per-server `catalog` (for example, logical PDKs, variants, and corners for `sim.spectre`, or applicable rules and custom-rule status for Calibre).

**Data locality**
- When a task's inputs, `after`, `parent`, or parameters reference content on server X, it can by default only be sent to X.
- When `routing.locality.allow_transfer = true`, already-existing files can be copied to another server—downloaded from X and uploaded to the target server's `data/` directory. Total copied size for a single task must not exceed `max_transfer`.
- **Same-server hard constraint**: When `parent` points to a task on X, `after` contains a task on X, or an input references a non-terminal task on X, the task **must be sent to X regardless of `allow_transfer`**.

**Affinity**

Optimization loops, comparative experiments, and similar scenarios require related tasks to run on the same server to keep tool versions and environments consistent.

- **Affinity key**: Disabled by default (`routing.affinity.key = ""`; legacy `"none"` also disables affinity). To pin related tasks to the server selected for their first task, set `key = "label:campaign"` under `[routing.affinity]` or in a matching `[[rules]]` entry. Subsequent tasks with that key go to that same server, even if it has to queue.
- **When the original server is unreachable**: Report an error rather than rerouting elsewhere. If you truly need to move, use a new `campaign` label.
- **The first task decides the server**: Placement inspects only the first task's kind. If subsequent tasks in the same group require additional kinds, constrain that campaign to suitable servers using `servers.allow` in `[[rules]]`, or use a workflow file (§3.4).

### 4.5 Failure Retries

- **Hard constraints always take precedence**: Data locality (`locality`, including `parent`), `campaign` affinity (`affinity`), task kind-version compatibility (`kind_version`), and input-content identity **always take precedence over automatic retries and server switching**. For example, if a task is pinned to its original server by an affinity key and `retry.switch_server = true` excludes that server, the client will not violate affinity to reroute elsewhere; instead it stops automatic retries and returns the failure for the user or agent to handle.
- **Three input categories and consistency boundary**: On initial submission, the client records the normalized task specification (including `kind_version`) in local SQLite and classifies inputs into three categories (without requiring the client to keep local copies of large inputs permanently):
  1. Locally uploaded files or remote `data/` files with `sha256`: record the full `sha256` and source path/reference (client uploads to `data/` are content-hash named, so normal uploads do not overwrite by name);
  2. Output files inside already-terminal remote task directories: record the full `sha256` when provided by the server's file listing, or mark as "missing digest" when not provided;
  3. Outputs of non-terminal `after` upstream tasks (including intra-batch `@<name>/<path>`): record only the upstream dependency relationship.
  Before an automatic retry (v1 does not add an expected-digest check field to the protocol submission API), the client verifies all non-future-dependency inputs: **if any non-future-dependency input lacks a `sha256`, or if the local/remote source file has been modified or deleted so exact identity with the initial content cannot be proven, stop automatic retries immediately and report the exact reason** (preserving the original task's failure record; see §6.4).
- **Runtime retries**: When a task fails during execution with `retryable == true`, provided all hard constraints and input-consistency checks pass, resubmit according to the scheduling strategy:
  - When `switch_server = true`, exclude the failed server.
  - Select only servers compatible with the original task's kind version (§4.4).
  - Try at most `max_attempts` times (including the initial run).
  - Mark the old handle locally as `superseded_by` the new handle.
- **Chained retry criteria and boundaries**: If a failed task has downstream tasks (depending on it via `after` and terminating with `upstream_failed`), v1 resubmits the failed root together with its downstream tasks only when **the complete dependency graph is recoverable locally, all non-future-dependency inputs are obtainable with matching `sha256`, and the target server satisfies the hard constraints of every task in the chain** (a chain belonging to a workflow file is resubmitted atomically via `POST /v1/tasks/batch`, rewriting `after` and paths pointing to old task directories). When only `wait`ing on a downstream task observes `upstream_failed`, the client traces local records back to the failed root task and decides based on the root's `retryable` flag and the entire chain's hard constraints; **if local records are missing and cannot be traced, multiple independent failed root tasks exist, or multi-upstream cross-server conflicts prevent satisfying hard constraints or input consistency, stop automatic retries and return `upstream_failed` directly**.
- **Multi-process deduplication, root-task mutual exclusion, and lease takeover**: Single-task retries register a lease keyed uniquely by the failed task handle; **chained retries uniformly register a lease keyed uniquely by the "failed root task handle"** (preventing separate processes `wait`ing on upstream and downstream tasks from resubmitting the same chain twice). Registration writes the lease owner, `lease_expires_at`, and monotonically increasing **lease epoch `lease_epoch`** in a SQLite transaction, and persists the target server `instance_id`, user, `request_id`, request payload, and `first_sent_at` before sending a new request. The holder checks `lease_epoch` before advancing each step; if the holder crashes and the lease expires, a takeover process atomically acquires it by conditionally incrementing `lease_epoch`: whenever a `request_id` is already persisted in the registration, it must be treated as possibly sent and strictly follow the §4.3 confirmation-phase rules within the 23-hour safety window locked to the original server and original `request_id` (never switching servers or changing `request_id`); a new submission is initiated only when no `request_id` has yet been assigned and persisted.
- **Trigger timing (read-only queries)**: Query commands such as `status`, `events`, `ls`, `result`, and `logs` are **read-only by default and never trigger automatic retries**. Automatic retries run only when `run` (while waiting) or `wait` observes a failure, requiring no background daemon. `wait` follows the `superseded_by` chain and continues waiting; `attempts` in the output lists every attempt.
- **Not automatically retried**: Failures with `retryable == false`, such as invalid input, simulation non-convergence, or exceeding resources. Switching servers will not fix these, so they should be handed back to the agent.

### 4.6 Placement Explanation

Each `seancer plan` candidate may include `price_multiplier`: for a workflow or `--spread` placement this is the highest multiplier among that candidate's explicit quotes; `call` mode and older nodes fall back to the current node baseline multiplier when available. The quoted `compute_per_min` already includes the multiplier.

`seancer usage` keeps per-server entries under `servers` and, when shared cluster wallets are present, adds a top-level `shared_wallets` summary grouped by `(wallet_id, user)` so shared balances are counted once rather than per node.

`seancer result --fetch auto` and `--fetch all` skip directory outputs (such as `raw_dir` from `sim.spectre` with `raw_mode=dir`) while preserving their `ref` for downstream same-server consumers such as `post.waveform@1`; explicitly requesting a directory key fails before downloading any file. Directory outputs referenced as inputs are pinned to their originating server.

Inspect optional `budget.balance` from `seancer usage` to check available compute credits on each node. When non-positive, `plan` and `run` (including `call` and `--spread`) exclude that candidate with `over_limit`. Already-submitted tasks stay queued on their original node and are never migrated or killed due to debt; check `next_refill_at` and `refill_amount` to estimate recovery (negative balances may require multiple refill periods).

`user_capacity` in `seancer servers` reports your current concurrent reservations and remaining headroom across all three modes. Both slot counts (`total_slots` / `free_slots`) and `--spread` projected pressure are bounded by the tighter of your user limit and node capacity; batch submissions may run across multiple waves.

Every submission output includes `placement`, recording which server was selected, the actual resource specification adopted, and why it was chosen. `seancer explain <handle>` displays the same information afterward.

```json
{
  "server": "sh-b",
  "strategy": "cheapest_available",
  "price_unit": "CNY",
  "resources": {"cpu": 16, "memory_mb": 65536, "max_runtime_s": 7200},
  "reason": "hz-a had the lowest unit rate, but remained queued 30s after submission and was conditionally withdrawn at version=1; sh-b started running",
  "pinned_by": null,
  "candidates": [
    {"server": "hz-a", "compute_per_min": 1.2, "start_now": true, "tried": "queued_withdrawn"},
    {"server": "sh-b", "compute_per_min": 1.6, "start_now": true, "tried": "running"},
    {"server": "ws1", "excluded": "no_quote", "detail": "PDK pdk28@1.3 not available"}
  ]
}
```

`pinned_by` indicates whether placement was pinned, taking one of `affinity:<key>`, `locality`, `override`, or `null`. When candidate servers fill in different default resources, each entry in `candidates` also includes that candidate's corresponding `resources`.

### 4.7 Not Included for Now

- **Cross-server sharding**: Automatically distributing a batch of homogeneous tasks across multiple servers and aggregating results.
- **Server-to-server data channels**: Cross-server data currently passes through the client.
- **Central gateway**: For global fair scheduling. A gateway exposes the same protocol externally and appears to the client as just another server, so adding one later requires no client changes.

### Draining nodes

`plan`, `run` and `--spread` exclude draining nodes and show the operator's reason. A gateway may still route to its workers. Explicit targets and locality constraints remain binding. If a node starts draining after planning, a definite drain rejection permits a fresh run to reassign pending work. Accepted tasks retain their handles. Recovery of an uncertain submission replays the frozen request on its original node.

## 5. Configuration

### 5.1 File Locations and Merge Order

| Layer | Location | Allowed contents |
|---|---|---|
| Built-in defaults | — | All |
| User config | `~/.config/seancer/config.toml` (`%APPDATA%\seancer\config.toml` on Windows), or the path specified by `SEANCER_CONFIG` | All |
| Project config | The first `.seancer.toml` found searching upward from the current directory | Everything except `[client]` and `[[servers]]` |
| CLI flags | `--server`, `--strategy`, etc. | Effective only when `routing.allow_override = true` |

Later layers override earlier ones. `seancer config show --effective --json` outputs the merged result.

### 5.2 Example

```toml
[client]
default_wait = "10s"          # How long run waits by default before returning a handle
auto_fetch = "1MiB"           # Max size per output file automatically downloaded under --fetch auto
state_dir = "~/.local/state/seancer"

[[servers]]
name = "hz-a"                 # Local alias used in handles
url = "https://eda-hz-a.corp.example:8443"
key_env = "SEANCER_KEY_HZ_A"  # Read key from environment variable
discover_relays = true        # Default true: auto-discover relay nodes declared by this gateway (§2.3)

[[servers]]
name = "entry"                # Private CA + mTLS + SNI entry gateway
url = "https://192.0.2.10"
key_env = "SEANCER_ENTRY_KEY"
ca_file = "credentials/team/ca.crt"
client_cert = "credentials/team/client.crt"
client_key = "credentials/team/client.key"
server_name = "gateway.example.org"
proxy = "direct"

[[servers]]
name = "ws1"
url = "http://10.0.3.21:8080"
key_cmd = "pass show seancer/ws1"   # Key can also be read from command output

[pack]
external_paths = ["/pdk", "/tools"]   # Absolute paths assumed to exist on servers; do not package
absolute_paths = "error"              # error | copy

[routing]
strategy = "cheapest_available"       # cheapest_available | priority
order = ["ws1", "hz-a"]               # Used by the priority strategy
quote_timeout = "3s"
start_grace = "30s"                   # Grace period after submission to wait for start before withdrawing and rerouting
allow_override = true

[routing.locality]
allow_transfer = false
max_transfer = "2GiB"

[routing.affinity]
key = ""                      # Empty or "none" disables affinity; set "label:campaign" to opt in
ttl = "7d"                    # Retention period for affinity records

[retry]
confirm_retries = 2           # Automatic confirmation retries locked to original server and request_id on unknown submit outcome
max_attempts = 2              # Maximum attempts (including initial run) on retryable runtime failure
switch_server = true

# Add defaults or override settings above by matching tasks. Rules apply in order; later ones take precedence.
[[rules]]
match = { kind = "sim.*" }
defaults = { params = { pdk = "pdk28@1.3" }, resources = { cpu = 8, memory = "32GiB", max_runtime = "12h" } }

[[rules]]
match = { kind = "layout.*" }
routing = { strategy = "priority", order = ["hz-a"] }
```

The optional `discover_relays` field in `[[servers]]` is a boolean (default `true`); setting it to `false` disables expanding relay nodes declared in that server's `info.relays` (§2.3).

Optional per-entry TLS and proxy fields on `[[servers]]`:

- `ca_file`, `client_cert`, `client_key`: PEM files (each must be a regular file `<= 1 MiB`, loaded lazily on first connect). Relative paths resolve strictly against the directory containing user `config.toml` (absolute paths and `~/` / `~\` are also supported). Specifying `ca_file` trusts only CAs in that file without falling back to OS roots. `client_cert` (chain permitted) and unencrypted `client_key` must be paired and enforce `TLS 1.3` minimum; API Keys are still required alongside mTLS. TLS fields are forbidden on `http://` URLs.
- `server_name`: optional ASCII DNS hostname used for TLS SNI, server certificate verification, and HTTP `Host` while keeping the dial address and port from `url` (useful for bare-IP endpoints behind SNI-gated `ssl_reject_handshake on` Nginx gateways).
- `proxy`: `"direct"` or `"env"` (defaults to `"direct"` when `client_cert` is set, `"env"` otherwise; `https://` proxies are rejected when custom TLS settings are active to prevent leaking private client credentials).
- Each explicit `[[servers]]` entry uses an isolated transport pool inherited by its discovered 1-hop relays. Changing the target scheme, host, port, base path, `ca_file`, or `server_name` requires explicitly re-supplying credentials. In Web/Desktop/VS Code UI settings, credential bundles are selected from `<user_config_dir>/credentials/<name>/{ca.crt,client.crt,client.key}` (custom CLI paths are preserved read-only). Use `seancer config add ... --replace --clear-tls` to clear TLS settings, and `seancer servers --json` to inspect normalized TLS diagnostics (`tls_ca_invalid`, `tls_client_invalid`, `tls_server_untrusted`, `tls_certificate_expired`, `tls_handshake_failed`).

Rules for `[[rules]]`:

- `match` can specify `kind` (wildcards supported), `mode`, and `labels` (wildcards supported). All conditions must be satisfied to match.
- Once matched, a rule can set `defaults` (merged into the task specification's `params`, `resources`, and `labels`), and can also override `routing`, `retry`, `servers.allow`, and `servers.deny`.

## 6. CLI

### 6.1 General Conventions

- **Output format**: Automatically outputs JSON when stdout is not a terminal; outputs human-readable formatting when stdout is a terminal. `--json` forces JSON output.
- **Output streams**: stdout contains results only. Progress and warnings are written to stderr and can be suppressed with `--quiet`.
- **Non-interactive**: Never prompts interactively.
- **Parameter syntax**:
  - `--in <name>=<value>` sets an input, using the syntax in §2.2.
  - `--set <path>=<value>` sets a parameter. A path without a prefix belongs under `params`; full paths such as `resources.cpu=8` can also be written. Values are parsed as JSON when valid JSON, otherwise treated as strings.

### 6.2 Commands

| Command | Purpose |
|---|---|
| `seancer run [<kind>] [-f <file>] [--in …] [--set …] [--mode call\|batch\|service] [--after <handle>] [--label k=v] [--wait <duration>] [--run-id <id>]` | Resolve, quote, place, upload, submit, and wait up to `--wait`. `-f` can be either a single task specification or a workflow file (§3.4) |
| `seancer plan …` | Same flags as `run`; requests quotes from candidate servers and lists each server's compute price, whether it can start immediately, and the try order under the current strategy. Does not upload or submit |
| `seancer status <handle>…` | Query task state, elapsed time, and cost |
| `seancer wait <handle>… [--any] [--timeout <duration>]` | Wait until all (or any) tasks reach a terminal state |
| `seancer result <handle> [--fetch none\|auto\|all\|<output>…] [-o <dir>]` | Retrieve results, optionally downloading outputs |
| `seancer logs <handle> [--tail <lines>] [--follow]` | Display the main log. `--tail` fetches only the trailing lines and `--follow` continuously streams new output; both use range requests without downloading the entire log |
| `seancer cancel <handle>…` | Withdraw queued tasks or stop running tasks |
| `seancer ls [--state …] [--kind …] [--label …] [--server …]` | List tasks |
| `seancer files ls\|get\|put\|rm …` | Manage server files; paths are written as `<name>:<path>` |
| `seancer usage [--server <name>]` | Storage usage and quota per server, plus compute and storage costs for the current billing period |
| `seancer gc [--uploads <duration>] [--task-files <duration>] [--server <name>] [--dry-run]` | Checks `inputs` of non-terminal tasks on the server and skips still-referenced files and outputs; deletes `data/` files unused for longer than the specified duration whose server `sha256` matches local upload records, and task outputs from tasks finished longer ago than the specified duration (task records are preserved) |
| `seancer purge (--server <name> \| --all-servers) [--cancel] [--delete outputs,tasks,data] [--label k=v] --yes` | Bulk-cancel tasks and clear storage, corresponding to `POST /v1/purge`. Omitting `--delete` cancels without deleting (corresponding to `"delete": []` in the request body); without `--yes`, nothing is executed and the command exits with code 2 |
| `seancer events [--sub <name>] [--follow \| --wait <duration>] [--task <handle>]` | Read-only merged events across all servers, one JSON object per line |
| `seancer emit <server> <type> [--task <handle>] [--data <json>]` | Publish a custom event |
| `seancer kinds` | Summarize task kinds across all servers, showing which servers offer each kind and their versions |
| `seancer kind <kind>[@<version>]` | Show full task kind specifications and examples grouped by version (or only that version when `@<version>` is specified) |
| `seancer servers [--accept <name>]` | Show connectivity, limits, resource pricing, and storage pricing per server; accept a changed `instance_id` |
| `seancer explain <handle>` | Show placement explanation |
| `seancer config show [--effective]` | Inspect configuration |
| `seancer mcp` | Start the MCP server over stdio |

`run` and `plan` also accept `--server`, `--exclude`, `--strategy`, and `--spread`, with the same effect as the `route` section (§3.1, §3.4). All commands and sub-operations also accept `-h` / `--help` (exiting `0` offline without requiring configuration or network access, supporting `--json`).

For `files rm`, `srv:data/<name>` and `srv:<name>` are equivalent (`data/` accepts only a single filename); passing `-r` is accepted only for `files rm <server>:<kind>/<task_id>` and translates to the protocol's trailing-slash directory-clearing request.

For `gc` and `purge`, bulk cleanup without `--server` targets only explicitly configured servers by default. Pass `--all-servers --include-relays` explicitly to include live-discovered 1-hop relays of reachable, identity-verified gateways (deduplicated by `(instance_id, user)`).

**Avoiding duplicate submissions with `--run-id`**
- `--run-id` is a caller-chosen ID for a `run` invocation (any string). If omitted, the client generates one automatically and returns it in the `run_id` output field (including on exit code 5).
- Concurrent or repeated invocations with the same `--run-id` are mutually excluded via SQLite unique constraints and `lease_epoch` (§4.3):
  - **Another process holds an unexpired lease**: The current process does not generate a new `request_id` or initiate a submission; it only waits for the result (if its own `--wait` budget expires before completion, it returns exit code `4` **without a handle**, indicating that the `run_id` is currently being submitted; re-running `run` with the same `--run-id` later queries or takes over the registered result while respecting lease mutual exclusion and avoiding duplicate submissions).
  - **Previously confirmed accepted** (handle recorded; not subject to the 23-hour window): Directly returns the existing handle and current latest state (continuing to wait if `--wait` is specified).
  - **Previously in "unknown outcome"** (or the prior holder crashed and its lease expired, so the current process takes over by atomically incrementing `lease_epoch`): Strictly enters the **confirmation phase** in §4.3—**never rerouting automatically to another server and never changing `request_id`**:
    - **23 hours** or more since local `first_sent_at` (idempotency safety window expired): Stop automatic resends, exit with code `5` (`error_code: "idempotency_expired"`), and advise verifying manually with `seancer ls`.
    - Less than 23 hours: Lock onto the persisted original server (verifying `instance_id` and user are unchanged) and original `request_id` to resend confirmation—on `200`/`201`, transition to normal tracking; on `409 conflict` (`idempotency_deleted` or `idempotency_payload_mismatch`), stop immediately and exit with code `5`; on any other failure (including connection failure, `401`, `500`, `503`, etc.), keep the "unknown outcome" lock intact without rerouting, returning exit code `5` when retries are exhausted or on non-retryable errors.
- **When to retry with the same `--run-id`**: Re-run `run` with the same `--run-id` to query or take over the registered result when exit code is `5` with `error_code == "submit_unknown"` (or when a higher-level tool call timed out without receiving a response and less than 23 hours have elapsed since `first_sent_at`), or when waiting on a concurrent same-`run_id` lease timed out and returned exit code `4` **without a handle**. For all other `error_code` values, inspect manually per the error message.
- This is not the same as the protocol's `request_id`: one `run` corresponds to one `run_id`; rerouting after confirmed non-acceptance on initial submission, rerouting after confirmed unstarted withdrawal during the grace period, and runtime failure retries each generate a new `request_id`; once an attempt enters "unknown outcome", the entire confirmation phase reuses the same persisted `request_id`.

**Values of `--wait`**
- Defaults to `client.default_wait`.
- `--wait` is the total wait budget for this `run`, **including the `routing.start_grace` start grace period for single-task `batch` submissions**.
- `0` **applies only to `batch` and `service` modes**, meaning return immediately after submission (single-task `batch` does not wait for `start_grace` and does not perform queued auto-withdrawal/rerouting).
- `inf` waits indefinitely until the task reaches a terminal state.
- **`call` mode always ignores CLI `--wait` (including `--wait 0`)**, always waiting synchronously for the server to finish execution and return the result (for MCP `seancer_run` validation of `wait_s`, see §7).
- Internally, the client implements long waits via repeated `GET /v1/tasks/{id}?wait=N` calls.

**Reading `events`**
- `events` is strictly read-only and does not trigger failure retries.
- `--sub <name>` isolates event cursors in local state by "(server `instance_id`, user, subscription name)" and binds the filter criteria (such as `--task`) from the first invocation of that subscription name; if a subsequent invocation with the same `--sub` changes the filter criteria, the command errors (exit code 2) to avoid silently missing events.
- **First-time initialization**: When a new `--sub` is invoked for the first time against a server with no local cursor yet, the client first sends `GET /v1/events` without `after` to fetch `last_seq`, initializes the local cursor to `last_seq`, and then receives new events thereafter.
- **Cursor advancement and empty results**: In subsequent polls, if all events in the response have been delivered to the caller (including when `items` is empty, such as no events matching `--task`), advance the local cursor to that response's `last_seq`; if truncated by a per-call limit (such as MCP's `max`) leaving undelivered events, advance the cursor only to the `seq` of the last actually delivered event, advancing to `last_seq` once the remaining events are delivered.
- **Handling `gap: true`**: When a server returns `gap: true`, the client explicitly reports the event gap in its output (noting that `gap: true` indicates only that purged events existed after `after` with no exact lost range, and that custom `x.*` events during the gap cannot be recovered by re-querying task state); the cursor still advances according to the rules above (to `last_seq` when untruncated or when `items` is empty) to prevent the next call from looping forever at the same gap.
- `--wait 60` returns when at least one event arrives or 60 seconds elapse. Agents can use it to "sleep until something happens."
- `--follow` streams continuously and does not return.

```text
seancer run layout.calibre-drc --in layout=./out/top.gds --set top=ADC_TOP --wait 30m
seancer run query.device --mode call --set device=nch_lvt --set curve=id-vgs --set vds=0.9
seancer run py.run --mode service --in code=./watch.py --set args.target=hz-a/tsk_01JBX3K9…
seancer run layout.calibre-pex --after hz-a/tsk_01JBX6B2… --in lvs_db=hz-a:layout.calibre-lvs/tsk_01JBX6B2…/svdb --set top=OTA --wait 0
seancer events --sub agent-1 --wait 60
seancer gc --uploads 14d --task-files 30d --dry-run
```

### 6.3 Output Structure

`run`, `status`, `wait`, and `result` output the same structure:

```json
{
  "ok": true,
  "exit_code": 7,
  "run_id": "run_7c1e2a90",
  "handle": "sh-b/tsk_01JBX4M2…",
  "version": 3,
  "kind": "layout.calibre-drc",
  "kind_version": "1",
  "mode": "batch",
  "state": "succeeded",
  "message": null,
  "quote": {"id": "quo_01JC2F8M…", "expires_at": "2026-11-06T03:10:00Z", "max_tasks": 1,
            "price": {"unit": "CNY", "compute_per_min": 1.6}},
  "usage": {"queued_s": 0, "run_s": 843, "cost": 22.48, "cpu_s": 11940, "peak_memory_mb": 41200},
  "verdict": "fail",
  "summary": {"violations_total": 12, "by_rule": {"M2.S.1": 9, "V1.EN.2": 3}},
  "outputs": {
    "report": {"ref": "sh-b:layout.calibre-drc/tsk_01JBX4M2…/drc.rpt", "local": "./out/drc.rpt"}
  },
  "error": null,
  "placement": {"server": "sh-b", "strategy": "cheapest_available", "price_unit": "CNY",
                "resources": {"cpu": 16, "memory_mb": 65536, "max_runtime_s": 7200}, "reason": "…"},
  "attempts": [{"handle": "sh-b/tsk_01JBX4M2…", "state": "succeeded"}]
}
```

- `ok` indicates whether the command itself executed normally (independent of whether the task succeeded or had violations); `exit_code` is the stable machine-readable exit code (same as §6.4). When the command itself errors (`ok` is `false`, e.g., validation failure, no available server, unknown submission outcome, or requesting `result` on a non-terminal task), the top level also includes machine-readable `error_code` and `message` (and `run_id` when `run` is involved).
- `quote` is the compact quote snapshot from the server task object (containing `id`, `expires_at`, `max_tasks`, `price`; see Protocol §4.4).
- When an output has been downloaded, its entry includes `local` (the local path).
- `cpu_s` and `peak_memory_mb` in `usage` are actual resource consumption and are present only when supplied by the server. When requested resources significantly exceed actual usage, request less next time.
- When operating on multiple tasks at once: `run` submitting a workflow file includes the shared `run_id` at the top level and outputs `{"ok": true, "exit_code": 0, "run_id": "…", "tasks": {"lvs": {…}, "pex": {…}}}`; `status` or `wait` given multiple handles outputs `{"ok": true, "exit_code": …, "tasks": [{…}, …]}`, where each item has the single-task structure above.

### 6.4 Exit Codes

| Exit code | Meaning |
|---|---|
| 0 | Command succeeded. For read-only query commands such as `status`, returns `0` whenever the query itself succeeds (check `state` and `verdict` in the output for `queued`, `running`, or terminal status); for `run`, `wait`, and `result`, indicates the task finished (`succeeded`) and verdict is not `fail` |
| 1 | Task execution failed (`failed`). If an automatic runtime retry of an accepted task is aborted because the new submission fails with `bad_request` or fails input-consistency verification, the original task's failure record is preserved and `1` is returned (with an `error_code` explaining why retry was aborted) |
| 2 | Usage, parameter validation, configuration/price-unit/kind-version conflict, or unrecoverable precondition state error (e.g., calling `seancer result` on a non-terminal task returns `ok: false, error_code: "not_terminal"`). Only when an initial single-task or workflow submission fails with this code does it mean the task was not submitted |
| 3 | No available server; the output lists the exclusion reason for each server |
| 4 | `run` or `wait` timed out waiting (including returning immediately with `--wait 0`, or waiting while another process holds an unexpired lease submitting the same `run_id`); the task is still in progress and this is not a failure (`status` does not use this code) |
| 5 | Network, server, or submission/idempotency anomaly—including unknown submission outcome (`error_code: "submit_unknown"`), confirmation phase terminating on a non-`200`/`201` response, exceeding the 23-hour idempotency safety window (`"idempotency_expired"`), hitting an idempotency tombstone of a deleted task (`"idempotency_deleted"`), idempotency payload conflict (`"idempotency_payload_mismatch"`), as well as network or server errors encountered by `status`, `ls`, `events`, `servers`, `kinds`, `usage`, etc. **Only when `error_code == "submit_unknown"` (and within the 23-hour safety window)** may confirmation be automatically resent with the same `--run-id` (§4.3, §6.2) |
| 6 | Task was canceled (`canceled`) |
| 7 | Task completed (`succeeded`), but verdict is `fail` (e.g., DRC violations found) |

When operating on multiple tasks at once, the exit code is determined by the following precedence:

1. **Command-level errors take precedence over task-level states**: usage/precondition errors return `2` (no available server returns `3`), network/server/idempotency anomalies return `5`, and `run` or `wait` timeouts (with tasks still non-terminal) return `4`.
2. Once all target tasks cleanly obtain terminal states (for `run`, `wait`, `result`), select the first matching condition in order: any task failed → `1`, any task canceled → `6`, any task has verdict `fail` → `7`, otherwise `0` (`status` uniformly returns `0` when all queries succeed).
3. For `wait --any`, when no command-level error or timeout occurs, the exit code is determined by the first task to reach a terminal state.

## 7. MCP

`seancer mcp` wraps CLI capabilities as MCP tools and always returns a JSON object whose top level includes stable machine-readable `ok`, `exit_code` (matching all exit codes `0–7` in §6.4), and `error_code` on error.

| Tool | Equivalent command |
|---|---|
| `seancer_kinds` / `seancer_kind` | `kinds` / `kind` |
| `seancer_servers` | `servers` |
| `seancer_plan` | `plan`, arguments `{task}` |
| `seancer_run` | `run`, arguments `{task, wait_s?, run_id?}`. `task` can be either a single task specification or a workflow (§3.4) |
| `seancer_status` / `seancer_wait` | `status` (read-only, does not trigger retries; arguments `{handles}`) / `wait` (may trigger retries; arguments `{handles, any?, timeout_s?}`) |
| `seancer_result` | `result`, arguments `{handle, fetch?, out_dir?}` |
| `seancer_logs` | `logs`, arguments `{handle, tail?}` (default last 200 lines). Returns JSON: `{"ok": true, "exit_code": 0, "handle": "…", "log": "…", "text": "…"}` (on error returns `ok: false`, `exit_code`, and `error_code`) |
| `seancer_cancel` | `cancel` |
| `seancer_files` | `files`, arguments `{op, ref, …}` |
| `seancer_usage` / `seancer_gc` | `usage` / `gc` |
| `seancer_purge` | `purge`. Not exposed by default; appears only when `mcp.allow_purge = true` is configured |
| `seancer_events` | `events` (read-only), arguments `{sub, wait_s?, max?, task?}` |

- **Pass `run_id` to guard against call timeouts**: When calling `seancer_run`, the agent **should generate and pass `run_id` beforehand**. If the MCP tool call itself times out before returning a response, calling `seancer_run` again with the same `run_id` within the 23-hour safety window from initial send safely recovers according to the confirmation-phase rules (concurrent calls with the same `run_id` are protected by SQLite lease mutual exclusion).
- **Wait-budget parameters and `call`-mode validation**: The wait-budget parameter is uniformly named `wait_s` for `seancer_run` and `seancer_events`, and `timeout_s` for `seancer_wait`; actual wait duration for any single call never exceeds the effective wait budget `min(passed_value, MCP single-call wait cap)` (using the client's MCP default/cap wait time when omitted) so as not to trigger MCP host timeouts. Long-running tasks should return a handle first (`exit_code: 4`) and be followed up with `seancer_wait` or `seancer_events`. For synchronous `call` mode, `resources.max_runtime_s` is validated against the **effective wait budget `min(wait_s, MCP single-call wait cap)`** (using the MCP default/cap wait time when `wait_s` is omitted): when `wait_s == 0` or the effective wait budget is less than `max_runtime_s`, `seancer_run` rejects the request before submission (`ok: false`, `exit_code: 2`), prompting the caller to increase the wait budget or switch to `batch` mode.
- **Event cursors and gaps**: `seancer_events` follows the exact same subscription cursor rules as §6.2—a new `sub` initializes to the current `last_seq` on first invocation; subsequent pulls advance to `last_seq` when not truncated by `max` (including empty `items` or `gap: true`), or advance only to the `seq` of the last actually returned event when truncated by `max` with undelivered events remaining; when `gap: true` occurs, the returned JSON explicitly includes a `gaps` list noting that purged events existed (with no exact range) and that custom `x.*` events are unrecoverable.
- **Dedicated tools, multi-version suffixes, and name-collision detection**: Configuring `mcp.expose_kinds` generates additional dedicated tools (using a server's `params` specification directly as the tool's parameter schema when it is JSON Schema). When only a single explicit version of a `kind` is exposed (e.g., `["sim.spectre@2"]`), the tool name is `run_sim_spectre`; when **multiple explicit versions of the same `kind` are exposed simultaneously** (e.g., `["sim.spectre@1", "sim.spectre@2"]`), the tool name automatically appends a version suffix (replacing non-alphanumeric characters with `_`), generating `run_sim_spectre_v1` and `run_sim_spectre_v2`. If an entry omits `@<version>` while candidate servers have multiple differing versions (or mixed declared/undeclared versions, or multiple servers with undeclared versions), or if normalized tool names still collide, `seancer mcp` fails immediately on startup and never mixes different schemas.

## 8. Local State

Local state is stored in a SQLite database (WAL mode) under `state_dir`, allowing concurrent access by multiple agents. It stores:

- Each server's `instance_id`
- Atomic `run_id` registration and persisted submission data: `run_id` (unique key), lease owner, lease expiration time `lease_expires_at`, and monotonically increasing **lease epoch `lease_epoch`**; per-attempt target server (`name` and `instance_id`), user identity, `request_id`, normalized task specification (including `kind_version`) and actual request payload, initial send timestamp `first_sent_at` (used for the **23-hour** idempotency safety window check), confirmation status, handle and task `version`, placement explanation, and `superseded_by` chain (§4.3)
- Three categories of input records: recorded at initial submission for local or digest-bearing remote `data/` files (recording full `sha256` and source), existing task outputs (recording `sha256` if present, or marking missing if absent), and `after` future dependencies (recording upstream reference), used for verification before automatic retries (§4.5)
- Runtime failure retry registrations: keyed uniquely by single-task handle or the **root task handle** of a chained failure, storing lease owner, `lease_expires_at`, `lease_epoch`, plus the pending confirmation attempt's `request_id`, target server `instance_id`, user, request payload, and `first_sent_at`, supporting atomic takeover and confirmation after crashes (§4.5)
- Affinity records: affinity key → server
- Per-server, per-kind statistics: runtime and `system_error` rate
- Unexpired quotes, including equivalent quotes returned by servers on direct submission
- File digest cache
- Files uploaded by this client: stored isolated by `(instance_id, user, path, sha256)` along with the most recent time each file was used by a task; used by `seancer gc` to match only the current user's records and verify `sha256` equality before cleanup (§3.3)
- Event subscription cursors and filter criteria: stored isolated by "(server `instance_id`, user, subscription name)", keeping the cursor sequence number (initialized to `last_seq`, advanced to `last_seq` when untruncated, or to the last delivered `seq` when truncated) and the bound filter criteria (§6.2)

Deleting local state only loses these conveniences and never loses already-accepted tasks or results: task inputs, parameters, state, and results are all persisted in the server's task objects.

## 9. Typical Agent Usage

1. Run `seancer kinds` to see what capabilities are available (noting each server's kind versions), then inspect specifications and examples with `seancer kind <kind>[@<version>]`; when multiple versions of a kind exist, specify `kind@<version>` on submission.
2. Use `--mode call` for instant queries so results are returned directly.
3. Submit compute jobs with `seancer run … --wait <reasonable-duration>`. Where to submit and whether to queue are decided by seancer; the agent simply waits for the result.
4. On exit code 4: if a handle was returned, save the handle and do other work, then follow up later with `seancer wait` or `seancer events --sub … --wait` (note that `status` and `events` are read-only queries; only `run` and `wait` perform automatic retries). If exit code `4` was returned **without a handle** due to a concurrent same-`run_id` lease wait timeout, re-run `seancer run` with the same `--run-id` to query or take over the registered result. Withdraw or stop unneeded tasks with `seancer cancel`.
   - On exit code 5 with `error_code` equal to `"submit_unknown"` (or if a tool call timed out and it is uncertain whether submission occurred), re-run with the same `--run-id` within 23 hours of initial send to confirm (when calling `seancer_run` via MCP, generate and pass `run_id` beforehand); for other `error_code` values such as `"idempotency_deleted"` or `"idempotency_expired"`, inspect manually with `seancer ls` first.
5. Read `summary` and `error` first to decide the next step instead of downloading full outputs up front. When details are needed, submit an analysis task to compute on the server and fetch only the conclusions.
   - To check how far a running task has progressed, use `seancer logs --tail`.
   - Check actual consumption in `usage` to tune resource requests next time.
6. For long-running simulations, attach a `service` monitor program so it can cancel the simulation and emit an event when problems arise.
7. During iterative optimization, give related tasks the same `campaign` label so they run on the same server.
8. Write multi-step pipelines (such as LVS → PEX → post-layout simulation) as a workflow file for a single atomic submission (§3.4) without waiting for earlier steps to finish. Note that `after` checks only whether the previous step finished, not its verdict: PEX will still run even if LVS fails; submit step by step if you do not want that.
9. Storage also has costs and quotas. Delete large outputs (such as waveforms) once conclusions are retrieved, check usage periodically with `seancer usage`, and clean up with `seancer gc`.
10. To stop an entire batch of tasks (for example, abandoning an optimization run), use `seancer purge --all-servers --label campaign=… --cancel --yes` (or `--server <name>` for a single server) instead of canceling one by one; omit `--delete` to cancel without deleting files (corresponding to `"delete": []` in the protocol request body).
