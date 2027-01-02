# seancer Server Protocol v1

> Status: Draft 1.0-draft.
>
> Version 1 includes only the essential parts: information queries, files, tasks, and events. Features left out have reserved extension mechanisms; see §7.
>
> Concrete task kinds (simulation, DRC, analysis scripts, etc.) are second-tier extensions described by the server in its task kind specifications.
>
> For client behavior, see [client.md](client.md).

## 0. Conventions

- **Format**: Request and response bodies are UTF-8 JSON, except for file uploads and downloads.
- **Authentication**: Every request includes `Authorization: Bearer <api-key>`. This is the only required request header in v1; all other parameters are passed in URL query parameters or JSON request bodies.
- **Units**:
  - Timestamps use RFC 3339 format in UTC.
  - Durations are in seconds, with field names ending in `_s`.
  - Capacities use binary definitions: file sizes are in bytes (`_bytes`), memory `memory_mb` uses `1 MB = 1024 × 1024 bytes` (corresponding to `MiB`), and storage pricing uses `1 GB = 1024³ bytes` (corresponding to `GiB`).
  - In resource requests, `cpu`, `memory_mb`, and `max_runtime_s` must all be positive integers (minimum value `1`).
- **Compatibility**:
  - Clients must ignore unrecognized fields in responses.
  - Servers must reject unrecognized top-level fields in task specifications, except those prefixed with `x-`. This ensures that when a client uses an extension unsupported by an older server, it receives an explicit error rather than having the field silently ignored.
- **User isolation**: Each key corresponds to one user. A user can only see their own files, tasks, and events; attempts to access another user's resources always return 404.

## 1. Concepts

### 1.1 Three Modes

| mode | When it starts | When it ends | After submission | Use cases |
|---|---|---|---|---|
| `call` | Immediately | Quickly; runtime does not exceed `limits.call.max_runtime_s` | Does not return until execution finishes; response directly carries the result | Instant queries, such as device curves or PDK info |
| `batch` | Queued and scheduled by the server. Accepted even when the server is full, entering the queue | When execution finishes | Immediately returns task ID and current state | Simulation, layout verification, analysis, optimization |
| `service` | Immediately | When canceled, when the program exits, or when the runtime limit is reached | Immediately returns task ID | Lightweight long-running programs such as monitors |

- `call` and `service` do not queue; if they cannot start immediately, submission returns `busy`.
- `batch` tasks may be requeued by the server (§4.4). Once started, a `service` task will not be interrupted or requeued.
- A `call` task is a one-shot query:
  - It does not emit events.
  - Its record and directory are retained by the server for a short period (at least 24 hours, covering the 24-hour `request_id` idempotency window), after which they may be purged automatically; if a duplicate request with the same `request_id` and identical payload arrives while the original `call` task is still running, the server waits until the original task enters a terminal state before returning `200` and the complete terminal task object (§4.7).
- Which modes a task kind supports is declared in its kind specification.

### 1.2 File Space

Each user has a file space on the server with a fixed structure:

```text
data/                          Files uploaded by the user, stored flat with no subdirectories
<kind>/<task_id>/              Per-task directory storing that task's outputs and logs
```

For example:

```text
data/top-9f86d0e1.gds
data/ota_tb-3a7b91c2.tar
sim.spectre/tsk_01JBX3K9…/spectre.out
sim.spectre/tsk_01JBX3K9…/psf/tran.tran
layout.calibre-drc/tsk_01JBX4M2…/drc.rpt
```

- **What users can do**: Users may only upload files into `data/` and cannot create directories; they may delete files in `data/` as well as files in directories of finished tasks.
- **How to reference files**:
  - When referencing a file in `data/`, specify only the filename, e.g., `top-9f86d0e1.gds`.
  - When referencing a file in a task directory, specify the full path, e.g., `sim.spectre/tsk_01JBX3K9…/psf`.
- **Task directories**: Created by the server. Except for `call` tasks (§1.1), they do not expire automatically.
  - While a task is running, its directory is read-only.
  - After a task ends, the user may delete files inside its directory (see §4.2 for inputs still pinned by non-terminal tasks), while the task record remains.
  - Deleting a task deletes its directory along with it.
- **Storage**: `data/`, all task directories, and inputs still pinned by non-terminal tasks all count toward the user's storage quota and incur storage cost based on occupancy and duration (§4.2).
- **Inputs requiring a directory structure** (such as a netlist with includes): archive them as tar or zip before uploading; see §4.1.

### 1.3 Server-Side Programs

Server-side programs use the same API as external clients. Task kinds that run user programs (such as Python programs) receive a temporary token representing the task owner (§4.8). The program can use it to:

- Read and upload files;
- Submit and cancel tasks;
- Publish events.

The token has the same permissions as the owner, except it cannot invoke bulk purge (§4.10).

Monitors, optimization loops, and similar workflows are all implemented this way; the protocol does not need dedicated mechanisms for them.

## 2. Information Queries

### 2.1 `GET /v1/info`

```json
{
  "instance_id": "6f1c2b9e-4a7d-4c31-9b0e-2d5f8a1c7e44",
  "name": "Hangzhou Cluster A",
  "protocol": "1.0",
  "user": "lujie",
  "price": {"unit": "CNY", "storage_per_gb_min": 0.00004},
  "limits": {
    "call":    {"cpu": 4,  "memory_mb": 8192,   "max_runtime_s": 60},
    "batch":   {"cpu": 64, "memory_mb": 262144, "max_runtime_s": 604800},
    "service": {"cpu": 1,  "memory_mb": 2048,   "max_runtime_s": 604800, "max_per_user": 8},
    "max_active_tasks": 2000,
    "max_batch_submit": 100,
    "storage_bytes": 1099511627776,
    "max_upload_bytes": 10737418240,
    "max_wait_s": 60
  },
  "resources": [
    {"type": "pdk", "name": "pdk28", "version": "1.3"},
    {"type": "runtime", "name": "python-eda", "version": "1"}
  ],
  "features": []
}
```

| Field | Description |
|---|---|
| `instance_id` | UUID randomly generated on the server's first startup and persisted thereafter. Clients use it to determine whether the same server still sits behind a URL |
| `name` | Display name; not required to be unique |
| `price` | Unit for prices and costs (such as `CNY` or an internal accounting unit), and the storage price (per GB per minute). The storage price is set uniformly by the server and applies to all of a user's files. Compute pricing is obtained via quotes; see §2.3 |
| `price.multiplier` | Optional. Present only when load-based pricing tiers are enabled; reports the current baseline compute multiplier without adding a new request. Actual quotes may cross into a higher tier; clients use the quoted `compute_per_min` directly without multiplying again. Storage pricing is unaffected |
| `limits` | Per-task resource ceilings for each mode (already clamped to any per-user concurrent caps); optional `max_user_cpu` and `max_user_memory_mb` report the user's aggregate concurrent limits across all modes (omitted or `0` means unlimited); per-user cap on non-terminal tasks `max_active_tasks`; per-request task count limit for atomic batch submission (§4.7) `max_batch_submit`; per-user storage quota `storage_bytes`. A mode omitted from `limits` is not supported by the server |
| `resources` | PDKs, program runtimes, etc. hosted on the server, for agents to inspect |
| `features` | Extension features supported by the server; empty in v1. See §7 |
| `relays` | Optional. Present only when `features` includes `"relays"`: list of downstream nodes that this node can relay requests to, with elements of the form `{"name": "<alias>"}` (`name` must be at least 2 characters, contain only `[A-Za-z0-9._-]`, and be unique within this node); see §7.3 |
| `host_load` | Optional. Snapshot of host OS load averages (`cpu_count`, `load1`, `load5`) from Linux `/proc/loadavg`; omitted if unavailable |
| `capacity` | Optional. Snapshot of the scheduler ledger (`total_cpu`, `free_cpu`, `total_memory_mb`, `free_memory_mb`, `reserved_tasks`) representing live node-wide reservations |
| `user_capacity` | Optional. Snapshot of the current user's aggregate reservations (`used_cpu`, `used_memory_mb`) across all three modes and effective headroom (`free_cpu`, `free_memory_mb` = `max(0, min(node_free, user_remaining))`) |

#### Local drain state

`GET /v1/info` includes `draining: true` during maintenance and may include a public `drain_reason` string. Missing fields mean normal admission and no reason. New local quotes, tasks and batches receive HTTP 503 with code `busy` and message `server is draining` or `server is draining: <reason>`. Existing request IDs retain their normal replay and conflict semantics. Queue dispatch, reads, cancellation, file operations, purge, relay forwarding and wallet synchronization continue.

### 2.2 `GET /v1/kinds` and `GET /v1/kinds/{kind}`

Lists the task kinds provided by the server. Only four fields in a kind specification are required; the rest are provided by the server as needed.

| Field | Required | Description |
|---|---|---|
| `kind` | Yes | Kind name |
| `title` | Yes | One-line summary |
| `description` | Yes | Documentation written for agents: purpose, how to supply inputs, parameter meanings, common errors |
| `modes` | Yes | Supported modes |
| `version` | No | Version of the kind specification. When both the kind name and version match, the meanings of inputs, parameters, and results should be consistent across different servers, allowing clients to determine interchangeability. When making incompatible changes, keep the `kind` name unchanged and update `version`; a kind without a declared `version` is compatible only with that server itself and is not interchangeable with other servers |
| `default_resources` | No | Suggested resource request, e.g., `{"cpu": 8, "memory_mb": 32768, "max_runtime_s": 7200}` |
| `inputs`, `outputs` | No | `{name: description}` |
| `params` | No | Parameter documentation; may be a JSON Schema or prose text |
| `examples` | No | `[{title, task}]`, directly submittable task specifications |
| `catalog` | No | Optional server-computed JSON object listing public logical choices (such as PDKs, variants, corners, or rule names), never exposing host paths or secrets |

`GET /v1/kinds` returns `{"items": [...]}` (items may omit `examples`); `GET /v1/kinds/{kind}` returns the complete single kind specification object directly.

### 2.3 `POST /v1/quotes`

**Request**
- The request body is a task specification (§4.1). During quoting, the server validates only fields determinable in advance (`kind`, optional `kind_version`, `mode`, `resources`, and any `params` needed to determine server capability); input files do not need to be uploaded yet, and unbound `after` dependencies or internal batch inputs `@<name>/<path>` may also be omitted.
- If the request specifies `kind_version`, the server's kind must declare an exact matching `version`; otherwise it returns `422 unsupported`.
- An additional `count` field (positive integer, default `1`) may be included to indicate how many tasks of the same specification the client intends to submit under this quote. During batch sweeps, a single quote can cover the entire batch.

**Response**
- When the server can provide the service, it returns 201 with a quote.
- When this server cannot provide it, it returns `unsupported`, with `message` explaining the reason, such as `"PDK pdk28@1.3 not available"`, `"cpu exceeds limit 64"`, or `"service mode not supported"`. The client may try another server.
- When the task specification itself is invalid, it returns `bad_request`. Switching servers will not help.

```json
{
  "id": "quo_01JC2F8M4Q6R7S5W0Y1Z2A3B4C",
  "expires_at": "2026-11-06T03:10:00Z",
  "kind": "sim.spectre",
  "kind_version": "1",
  "mode": "batch",
  "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 7200},
  "max_tasks": 1,
  "price": {"unit": "CNY", "compute_per_min": 0.8},
  "start_now": true
}
```

| Field | Required | Description |
|---|---|---|
| `id` | Yes | Quote ID, placed in the `quote` field of the task specification upon submission |
| `expires_at` | Yes | Quote expiration timestamp, determined by the server |
| `kind`, `mode`, `resources` | Yes | Task specification covered by the quote. Only tasks with all three matching identically may use this quote |
| `kind_version` | No | Kind version covered by the quote: returned as the version string if the request specified `kind_version` or if the server's kind declares a `version`; omitted (or `null`) if undeclared. When submitting a task with a quote, the server first checks that any `kind_version` specified in the task matches the server's current `version` (returning `422 unsupported` on mismatch), and then checks that the quote's `kind_version` matches both the task's `kind_version` and the server's current `version` (when the quote has no `kind_version`, the server must currently have no `version` and the task must not specify `kind_version`), returning `409 quote_invalid` on mismatch |
| `max_tasks` | Yes | Maximum number of tasks this quote may be used for, not exceeding `count` from the request |
| `price` | Yes | `compute_per_min`: compute price per minute. Quotes cover compute only; storage is priced uniformly per `info.price` |
| `start_now` | Yes | Whether the task could start immediately based on the server's state at this moment. This is a snapshot only, not a guarantee |
| `price_multiplier` | No | Present when load-tiered pricing is configured; reports the projected load multiplier applied to `price.compute_per_min` |

**Quote Rules**

- **Price lock**: Within the validity window, when a task is submitted with a quote ID, the server must honor the quoted price regardless of the current price at submission time.
- **No reservation**: Quotes do not reserve capacity. By the time of actual submission, the server may already be full:
  - `batch` tasks are accepted as usual and enter the queue at the quoted price. The submission response has state `queued`. The server cannot estimate queue wait time; whether to keep waiting or withdraw (via the cancel endpoint in §4.7) and submit elsewhere is up to the client.
  - `call` and `service` do not queue and return `busy`. While the quote remains valid, the client may retry with it later.
- **Direct submission**: Tasks may also be submitted directly without first requesting a quote. This is equivalent to the server immediately generating a quote at the current price and submitting with it.
  - The task object's `quote` field returns a **compact quote snapshot** of that quote (containing only `id`, `expires_at`, `max_tasks`, and `price`, omitting `kind`, `kind_version`, `mode`, and `resources`—which already appear at the top level of the task object—as well as the transient snapshot `start_now`; see §4.4).
  - Like a regular quote, it has an expiration time and `max_tasks`: this task consumes one use, and remaining uses may be applied to other tasks with the same specification within the validity window.
- **Refund on never-started tasks**: A consumed quote use is refunded only for tasks that **never started** (remained in `queued` with `started_at` equal to `null`) when they are withdrawn/canceled, or when they end in `upstream_failed` due to an `after` upstream failing or being canceled. Tasks that have ever entered `running` (even if later transparently requeued back to `queued`) do not return their quote use, and compute costs already incurred remain charged.
- **Pricing basis and reuse boundary**: Price may depend only on `kind`, `mode`, `resources`, and projected server load (when load tiers are enabled, explicit quotes project `max_tasks` copies of the requested resources, while direct submissions project the single task or total batch resources)—not on `params` or inputs—so a batch of tasks with identical specifications can share a single quote. However, **quote reuse applies to pricing only**: when submitting a task with different `params` using an existing quote, the server still validates whether those `params` are valid and supported.
- **Ownership**: A quote is valid only for the user who requested it.

Prices and costs are for internal accounting and server selection; the protocol itself does not handle billing.

### 2.4 `GET /v1/usage`

Returns the current user's usage on this server: storage occupancy, accumulated cost, active task counts, and (when compute budgets are enabled on the node) an optional `budget` snapshot independent of `?since=`. Amounts are denominated in `unit` at `0.000001` precision: `balance = posted_balance - running_cost` (available credits, posted balance after elapsed refills, and unposted live compute cost of running tasks), alongside `cap`, `refill_amount`, `refill_period_s`, and `next_refill_at`. When `balance <= 0`, `in_debt` is `true` and `can_submit` is `false`: new quotes and submissions return `503 busy` (idempotent replays still succeed), running tasks continue uninterrupted, and ready queued tasks display a dynamic waiting-for-credits `message` without incrementing `version`.

```json
{
  "storage": {"used_bytes": 53687091200, "quota_bytes": 1099511627776, "data_bytes": 8589934592, "tasks_bytes": 45097156608},
  "cost": {"since": "2026-11-01T00:00:00Z", "compute": 812.4, "storage": 36.2},
  "tasks": {"queued": 1, "running": 3, "service": 1}
}
```

- In `budget`, shared cluster wallets additionally report `shared: true` and `wallet_id` (the entry gateway's `instance_id`) across both the entry and managed downstream workers so clients can identify the shared balance.
- In `storage`, `data_bytes` and `tasks_bytes` count currently visible files in `data/` and task directories, respectively; `used_bytes` includes `data_bytes`, `tasks_bytes`, plus underlying input data that has been logically deleted or overwritten but remains pinned by non-terminal tasks (§4.2), so `used_bytes >= data_bytes + tasks_bytes`.
- `cost` accumulates by default from the start of the current accounting period, whose cadence is determined by the server. A custom start timestamp can be specified with `?since=<time>`.
- In `tasks`, `queued` and `running` are counted by state. `service` is the number of `service`-mode tasks, which is already included in `running`.
- When storage approaches the quota, the client should remind the user to clean up files and avoid this server during server selection.

## 3. Files

| Method | Path | Description |
|---|---|---|
| `GET` | `/v1/files` | List files in `data/` |
| `GET` | `/v1/files?dir=<dir>` | Recursively list files in a task directory. `dir` may also be a subdirectory under a task directory, e.g., `sim.spectre/tsk_…/psf` |
| `PUT` | `/v1/files/{name}` | Upload to `data/`, overwriting any existing file with the same name; `name` must not contain `/`. Returns `201` on creation and `200` on overwrite, with the file entry object as the response body |
| `GET` | `/v1/files/{path}` | Download a file; supports HTTP `Range`. `path` is either a filename in `data/` or a full path in a task directory |
| `DELETE` | `/v1/files/{path}` | Delete a file in `data/` or in a finished task's directory. When `path` is a task directory itself (ending with `/`), deletes all files inside it while keeping the task record. Returns `200` and `{"deleted": true}` on success |

Listing response:

```json
{
  "items": [
    {"path": "top-9f86d0e1.gds", "size_bytes": 2147483648, "sha256": "9f86d0…", "modified_at": "2026-11-05T02:10:44Z"}
  ],
  "truncated": false
}
```

- **Listing**: Sorted by `path`, returning at most 1000 items per request. When `truncated` is `true`, pass `after=<last path>` to fetch subsequent items.
- **`sha256`**: Always present for files in `data/`. Optional for files in task directories, as computing digests for very large outputs can be too expensive.
- **Upload**: The request body is the file content, not exceeding `limits.max_upload_bytes`. The file is not visible until upload completes; upon success, returns `{"path", "size_bytes", "sha256", "modified_at"}`. If the upload would exceed the storage quota, returns `storage_full`.
- **Overwrite and deletion**: Once deleted, a path becomes invisible immediately. Overwriting or deleting files in `data/`, or deleting files in finished task directories, does not affect non-terminal tasks that have already pinned those inputs; however, the underlying data pinned by non-terminal tasks is retained and continues to count toward storage quota and storage cost until all referencing non-terminal tasks finish (§4.2, §4.3).
- **Skipping unchanged files**: Clients may compare `sha256` from the file listing and skip uploading if the content matches.
- **Range downloads**: Downloads support the `Range` request header, including suffix forms like `bytes=-N` for reading log tails or slices of large files.
- **Directories**: Only individual files can be downloaded. Task directory listings may include declared output directories with `"type": "dir"` (which cannot be downloaded with `GET /v1/files/{path}`, but may be referenced as same-server task inputs). To fetch an entire directory, list its files first and download them one by one.

## 4. Tasks

### 4.1 Task Specification

```json
{
  "kind": "sim.spectre",
  "kind_version": "1",
  "mode": "batch",
  "inputs": {"netlist": {"file": "ota_tb-3a7b91c2.tar", "entry": "tb.scs"}},
  "params": {"pdk": "pdk28@1.3", "corner": "tt"},
  "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 7200},
  "after": [],
  "labels": {"campaign": "ota-opt-7"},
  "parent": null,
  "quote": "quo_01JC2F8M4Q6R7S5W0Y1Z2A3B4C",
  "request_id": "7c1e2a90-5b8d-4f3e-a1c2-9d0e8f7a6b54"
}
```

| Field | Required | Description |
|---|---|---|
| `kind` | Yes | Task kind |
| `kind_version` | No | Expected task kind version (§2.2). When provided, the server's kind must declare an exact matching `version`, otherwise `422 unsupported` is returned; when a `quote` is also attached, it must additionally match the quote's `kind_version`, otherwise `409 quote_invalid` is returned |
| `mode` | No | `call`, `batch`, or `service`; defaults to `batch` |
| `resources` | Yes | All three fields `cpu`, `memory_mb`, and `max_runtime_s` are required, and each must be a positive integer of at least `1` |
| `inputs` | No | `{name: file}`; see below |
| `params` | No | Arbitrary JSON, interpreted by the task kind |
| `after` | No | List of task IDs, valid only for `batch` mode. This task starts only after all listed tasks succeed; see §4.3 |
| `labels` | No | String key-value pairs for filtering |
| `parent` | No | Parent task ID. If the parent is canceled or fails, this task is canceled along with it; see §4.3 |
| `quote` | No | Quote ID (§2.3). When valid, the task runs at the quoted price; when invalid, submission returns `quote_invalid`. When omitted, the server generates an equivalent quote at the current price |
| `request_id` | No | Client-generated unique ID. Within 24 hours from when the server first writes the idempotency record, resubmitting with the same `request_id` returns the original task rather than creating a duplicate; see §4.7 for detailed rules |

The entire task specification must not exceed 1 MiB.

**Resources**
- None of the three fields may exceed the ceiling for that mode in `info.limits`; otherwise submission returns `unsupported`.
- The server must not silently modify requested resources.
- Exceeding any limit at runtime, or exhausting the user's storage quota, terminates the task with error code `limit_exceeded`. The sole exception is a `service` task reaching its runtime limit; see §4.4.

**Task Count**
- If a single task exceeds the user's absolute concurrent cap (`max_user_cpu` / `max_user_memory_mb`), quoting or submission returns `422 unsupported` (with `error.task` for batch requests). When remaining user headroom is temporarily insufficient, `call` and `service` return `503 busy` while `batch` tasks queue.
- When the user's number of non-terminal tasks reaches `limits.max_active_tasks`, submission returns `busy`.
- This ceiling prevents malfunctioning programs from submitting tasks without bound.

**Inputs**
- An input may be written as a filename string or as `{"file": "…", "entry": "…"}`.
- If the file is `.tar`, `.tar.gz`, `.tgz`, or `.zip`, the server unpacks it before the task starts. The input then points to the `entry` file inside the archive; if `entry` is omitted, it points to the unpacked directory.
- Unpacked contents:
  - Are read-only to the task, stored at a server-chosen location outside the task directory.
  - Do not count additionally toward storage quota or storage cost. When multiple tasks use the same archive, the server may share a single unpacked copy.
- Archive entries must not use absolute paths or `..`, and links must not point outside the archive. Otherwise the task fails with `invalid_input`.

### 4.2 Cost and Storage

Costs are split into compute and storage, calculated separately:

| Component | Price source | Calculation | Recorded on |
|---|---|---|---|
| Compute cost | The task's quote: either attached at submission or generated as an equivalent quote by the server (§2.3) | `compute_per_min × runtime in minutes` | The task's `usage` |
| Storage cost | `info.price.storage_per_gb_min`, set uniformly by the server | `storage_per_gb_min × occupied GB × minutes` | Account; see §2.4 |

**Compute Cost**
- The price is locked when the task is accepted and recorded in the task object's `quote` field. It never changes afterward, even if the quote subsequently expires.
- Runtime is measured in seconds. Time spent queued or waiting on `after` does not incur compute cost.

**Storage Cost**
- Not tied to individual tasks. All user files—including files in `data/`, all task directories, and inputs still pinned by non-terminal tasks (§4.3)—are accounted to the user's account based on actual underlying space occupied and duration (the same underlying data is not double-counted).
- The longer files stay on the server, the higher the cost; deleting unneeded files that are not pinned by non-terminal tasks immediately stops further accrual.
- When the storage price changes, the new price applies going forward.

**Storage Quota and Space Reclamation After Deletion**
- The scope counted toward quota and storage cost is identical:
  - Files in `data/` and files in all task directories.
  - Inputs still pinned by non-terminal tasks (§4.3), even if the original path has been overwritten, deleted via `DELETE`, or purged via `POST /v1/purge`. The original path becomes **invisible immediately** upon deletion, but the underlying data is retained and continues to count toward storage quota (`usage.storage.used_bytes`; see §2.4) and storage cost until all non-terminal tasks pinning it finish, at which point it is freed and stops accruing cost.
  - Unpacked read-only input copies are not counted additionally (§4.1).
- All of the above count toward the storage quota `limits.storage_bytes`. When exceeded:
  - Uploads return `storage_full`.
  - Task submissions when the quota is full return `storage_full`.
  - A running task that fills the quota is terminated with `limit_exceeded`.

### 4.3 Dependencies, Parent-Child Tasks, and Inputs

**Dependencies (`after`)**
- Must refer to tasks on the same server belonging to the same user.
- While waiting, the task is in `queued`, with `message` indicating which task it is waiting for. Only after all dependency tasks succeed does this task enter scheduling.
- If any dependency task fails or is canceled, this task fails with `upstream_failed`.
- At submission time, dependencies that have already succeeded are treated as satisfied; if a dependency task does not exist, `bad_request` is returned; if it has already failed or been canceled, `409 conflict` is returned (`error.reason` is `"upstream_terminal"`; see §6).
- **State-only, ignoring verdict**: A dependency is considered satisfied as long as its state is `succeeded`. For example, if LVS finishes execution with a mismatch (`verdict` is `fail`), a downstream PEX still starts. Stopping a flow based on `verdict` is the responsibility of the client or a server-side program.

**Parent-Child Tasks (`parent`)**
- Must be a non-terminal task on the same server belonging to the same user; otherwise submission returns `bad_request`.
- **No overlap with `after`**: v1 forbids listing the same task in both `parent` and `after`; otherwise submission returns `400 bad_request`.
- When a parent task is canceled or fails (including program crash, or a `batch` or `call` task exceeding its runtime limit and failing with `limit_exceeded`), its non-terminal child tasks are canceled along with it recursively down the hierarchy, leaving no orphaned child tasks behind.
- When a parent task ends with `succeeded` (including a `service` task reaching its runtime limit and ending normally; see §4.4), child tasks are unaffected and continue running.
- Child tasks inherit their parent's labels; on key collision, the child's own label takes precedence.

**Inputs and Pinning Timing**
- Inputs in `data/`: Must already exist at submission time, otherwise submission returns `bad_request`. The server **pins** their content **at submission time** (e.g., using hard links in the implementation); subsequent overwrites or deletions of the original file do not affect the task.
- Inputs in a task directory must belong to one of the following three kinds of tasks, otherwise submission returns `bad_request`:
  - A task that has already succeeded: the file must already exist at submission time, and its content is **pinned at submission time**; later deletion of the original task or files in its directory does not affect this task.
  - A non-terminal task in `after` (including `@<name>/<path>` in an atomic batch submission; see §4.7): at submission time, the server only validates path format and dependency relationship (the referenced task must be listed directly in this task's `after`) and registers a future input dependency; content is **atomically pinned when that upstream task finishes with `succeeded`**; if the file does not exist when the upstream succeeds, this task fails at startup with `invalid_input`.
  - This task's `parent`: the file must already exist at submission time, and its content is **pinned at submission time**. This allows a program to pass files it generated directly to child tasks without uploading them to `data/`.

### 4.4 Task Object

```json
{
  "id": "tsk_01JBX3K9T2V8M4Q6R7S5W0Y1Z2",
  "version": 2,
  "kind": "sim.spectre",
  "kind_version": "1",
  "mode": "batch",
  "state": "running",
  "message": "tran 4.2us / 10us",
  "dir": "sim.spectre/tsk_01JBX3K9T2V8M4Q6R7S5W0Y1Z2/",
  "log": "sim.spectre/tsk_01JBX3K9T2V8M4Q6R7S5W0Y1Z2/spectre.out",
  "inputs": {"netlist": {"file": "ota_tb-3a7b91c2.tar", "entry": "tb.scs"}},
  "params": {"pdk": "pdk28@1.3", "corner": "tt"},
  "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 7200},
  "after": [],
  "labels": {"campaign": "ota-opt-7"},
  "parent": null,
  "created_at": "2026-11-05T02:15:02Z",
  "started_at": "2026-11-05T02:17:02Z",
  "ended_at": null,
  "quote": {"id": "quo_01JC2F8M4Q6R7S5W0Y1Z2A3B4C", "expires_at": "2026-11-05T02:25:00Z", "max_tasks": 1,
            "price": {"unit": "CNY", "compute_per_min": 0.8}},
  "usage": {"queued_s": 120, "run_s": 431, "cost": 5.75, "cpu_s": 2890, "peak_memory_mb": 9120},
  "result": null
}
```

| Field | Description |
|---|---|
| `version` | Required read-only positive integer. Initialized to `1` upon task creation (`batch` starts in `queued`; `call` and `service` start immediately in `running`), and thereafter **increments by `+1` only on `state` transitions** (progress updates such as `usage` and `message` do not change `version`). Used for conditional operations (§4.7) |
| `kind_version` | String or `null`. The server's `version` for that task kind when the task was accepted (§2.2); always `null` if the server did not declare a `version` for that kind |
| `state` | See the table below |
| `message` | String or `null`. Brief description of current status, e.g., `"waiting for license"` or `"tran 4.2us / 10us"`; `null` when there is no message |
| `dir` | Task directory |
| `log` | String or `null`. Path to the primary log, readable once the task starts and produces its primary log; may be `null` before the primary log exists (e.g., while still `queued`) |
| `inputs`, `params` | Inputs and parameters from submission (`@<name>` references from batch submission have been rewritten to actual paths; omitted `inputs` returns `{}`, omitted `params` returns `null`), preserved verbatim. The server's record alone suffices to determine what the task was run with |
| `after`, `labels` | Dependency list and labels from submission (`@<name>` references from batch submission have been rewritten to actual task IDs, and child tasks already reflect merged inherited parent labels; `[]` and `{}` respectively when unset) |
| `parent` | Parent task ID string; always `null` when there is no parent |
| `started_at` | Timestamp when the task first entered `running`; always `null` if it has never started (retained as the first start time, never reset to `null`, even after transparent requeue back to `queued`) |
| `ended_at` | Timestamp when the task entered a terminal state; always `null` in non-terminal states (`queued`, `running`), and always populated in terminal states |
| `quote` | **Compact quote snapshot** used by this task: contains only `id`, `expires_at`, `max_tasks`, and `price` (omitting `kind`, `kind_version`, `mode`, and `resources`, which already appear at the top level of the task object, as well as the transient snapshot `start_now`, distinguishing it from the full quote object returned by `POST /v1/quotes`). Its `price` is the compute price for this task |
| `usage` | Queue time, runtime, and compute `cost`, continuously updated while running. Storage cost is not tracked per task; see §2.4 |
| `usage.cpu_s`, `usage.peak_memory_mb` | Optional. Actual CPU time consumed and peak memory usage, helping users and agents tune future resource requests |
| `result` | Always `null` in non-terminal states (`queued`, `running`); always a result object in terminal states (`succeeded`, `failed`, `canceled`); see §4.5 |

| state | Meaning |
|---|---|
| `queued` | Queued, or waiting on tasks in `after`. `call` and `service` tasks are never in this state |
| `running` | Currently executing |
| `succeeded` | Execution completed. See `result.verdict` for whether the design itself passed |
| `failed` | Execution failed; see `result.error` for the cause |
| `canceled` | Canceled |

The last three are terminal states and never change again.

**State Transition Rules**
- **`queued` does not imply the server is full**: Even when capacity is available, scheduling and startup may take several to dozens of seconds, so the submission response normally shows `queued`. To determine whether a task is genuinely waiting in a queue, the client should wait briefly before checking (`until=started` in §4.7).
- **Requeuing (transparent resume only)**: v1 permits transitioning from `running` back to `queued` **only** for `batch` tasks capable of **transparent resume** (without losing progress or re-executing side effects), incrementing `version` by `+1` and emitting a `task.state` event; resuming execution increments `version` by `+1` again. Across transparent requeues, `max_runtime_s`, `run_s`, and `cost` are tracked as the **cumulative actual runtime** of the same task (never reset), files already produced in the task directory and child tasks remain intact, and a task that has ever started never returns its quote use. If the underlying runtime cannot resume transparently (for example, preemption requires restarting from scratch), the server **must not** transition the state back to `queued`; it must terminate the task directly as `failed` (`code: "system_error"`, `retryable: true`) and let the client retry as a new task.
- **`service` reaching its runtime limit**: This is a normal completion. The server stops the program and ends the task as `succeeded` with `message` explaining the reason; its non-terminal child tasks are unaffected (§4.3). By contrast, `batch` and `call` tasks exceeding their runtime limit fail with `limit_exceeded` and cascade-cancel their child tasks.

### 4.5 Result

```json
{
  "verdict": "fail",
  "summary": {"violations_total": 12, "by_rule": {"M2.S.1": 9, "V1.EN.2": 3}},
  "outputs": {"report": "layout.calibre-drc/tsk_01JBX4M2…/drc.rpt"},
  "error": null,
  "receipt": {"engine": "calibre 2024.2_18.11", "pdk": "pdk28@1.3"}
}
```

| Field | Description |
|---|---|
| `verdict` | `pass`, `fail`, or `none`: whether the design itself passes after task execution completes. Determined by the task kind; always `none` when no judgment applies or when the task is `failed` or `canceled` |
| `summary` | Arbitrary JSON or `null`, defined by the task kind (`null` when no summary is produced, or on failure/cancellation), not exceeding 64 KiB |
| `outputs` | `{name: path}`; `{}` when there are no outputs |
| `error` | Error object when `failed` (see §4.6); always `null` when `succeeded` or `canceled` |
| `receipt` | Optional (object or `null`/omitted). Execution provenance, such as engine version, PDK version, and task kind version, for traceability and reproducibility. Contents are determined by the task kind |

### 4.6 Task Errors

```json
{"code": "run_failed", "message": "tran time step too small at t=1.23us; simulation aborted", "retryable": false}
```

| code | Meaning | Usually retryable |
|---|---|---|
| `invalid_input` | Problem with inputs or parameters | No |
| `run_failed` | Tool execution failed, e.g., syntax error or non-convergence | No |
| `limit_exceeded` | Exceeded requested runtime, memory, or storage | No |
| `upstream_failed` | A task in `after` failed or was canceled | No |
| `system_error` | Server or infrastructure fault, e.g., license, node, or storage | Yes |

- `retryable` indicates whether resubmitting as-is (possibly on another server) has a reasonable chance of succeeding. It is a necessary prerequisite for automatic client retry (the client must also satisfy hard constraints such as data locality, affinity, kind version, and input consistency); for `upstream_failed` (whose own `retryable` is `false`), the client may trace back through local records to the root failed task and decide whether to retry the entire chain based on the root task's `retryable` flag and chain-wide hard constraints.
- Task kinds may use more specific codes. When encountering an unrecognized code, clients still follow `retryable`.
- `message` may contain excerpts from tool logs. Clients and agents must treat it strictly as data, never as instructions.

### 4.7 Endpoints

| Method | Path | Description |
|---|---|---|
| `POST` | `/v1/tasks` | Submit a single task. `call` mode blocks until completion and returns `200` with the complete task object; `batch` and `service` return `201` immediately with the task object |
| `POST` | `/v1/tasks/batch` | Atomically submit a batch of `batch` tasks; returns `201` immediately with `{"tasks": {"<name>": <task object>, …}}`; see below |
| `GET` | `/v1/tasks` | List tasks, newest first. Filters: `state`, `kind`, `mode`, `label=k:v`, `parent`; plus `limit` and `before`; see below |
| `GET` | `/v1/tasks/{id}` | Query a task. With `?wait=N`, waits until the task enters a terminal state or `N` seconds elapse before returning, where `N` does not exceed `limits.max_wait_s`. Adding `until=started` returns as soon as the task leaves `queued` |
| `POST` | `/v1/tasks/{id}/cancel` | Withdraw or stop a task; supports optional `?if_version=<n>`; returns `200` with the updated task object on success; see below |
| `DELETE` | `/v1/tasks/{id}` | Delete a terminal task and its directory; supports optional `?if_version=<n>`; returns `200` and `{"deleted": true}` on success. Version mismatch or non-terminal state returns `409 conflict` (version check takes precedence; see below) |
| `POST` | `/v1/purge` | Bulk-cancel tasks and clear storage; see §4.10 |

**Idempotency (`request_id`)**
- **24-hour window start**: The idempotency window starts from the UTC timestamp `recorded_at` when the server first writes the idempotency record (initial acceptance) and lasts until `recorded_at + 24h` (`now < recorded_at + 24h` is guaranteed to hit). This applies to both `POST /v1/tasks` and the top-level `request_id` of `POST /v1/tasks/batch`.
- **Serialized concurrency check**: The server **must serialize** concurrent submissions or retries for the same `(user, request_id)` so concurrent requests cannot bypass the idempotency check and create duplicate tasks.
- **Priority validation**: Upon receiving a submission with `request_id`, the server **must check the idempotency record first** (ahead of routine checks such as quote expiration, remaining capacity, active task limit, storage quota, and input existence). When an existing `request_id` is matched, the server **checks whether it has been deleted (tombstone) first, and only compares the request payload if it has not been deleted**:
  - If the matched original task (or some/all tasks of a batch submission) has been deleted via `DELETE` or `POST /v1/purge` within the `recorded_at + 24h` idempotency window, the server **must not silently create a new task**; it need only retain a tombstone placeholder for that `request_id` until `recorded_at + 24h` expires (without needing to retain the full payload of the deleted request) and return `409 conflict` (`error.reason` is `"idempotency_deleted"`, with `message` noting that the original task was deleted and giving the original task ID).
  - If the original task has not been deleted, but the request payload differs from the original submission, return `409 conflict` (`error.reason` is `"idempotency_payload_mismatch"`); see §6.
  - If the original task has not been deleted and the request payload is identical to the original:
    - For `batch` and `service` (as well as batch submissions), return the current object(s) of the original task(s) directly (with the same HTTP status code `201` as the initial success) without creating duplicates.
    - **Synchronous `call` mode**: If the original `call` task is already in a terminal state, return `200` with the complete terminal task object directly; if the original `call` task is still `running`, the server **waits until the original `call` task enters a terminal state before returning `200` with the complete terminal task object** (never returning a non-terminal `call` task object).

**Atomic Batch Submission (`POST /v1/tasks/batch`)**

```json
{
  "request_id": "9a4c1e20-3f12-4b8e-8a10-2c5d7e9f1a33",
  "tasks": {
    "lvs": {
      "kind": "layout.calibre-lvs",
      "kind_version": "1",
      "inputs": {"layout": "top-9f86d0e1.gds", "schematic": "top-77a1c3e0.cdl"},
      "params": {"pdk": "pdk28@1.3", "top": "OTA"},
      "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 3600}
    },
    "pex": {
      "kind": "layout.calibre-pex",
      "kind_version": "1",
      "after": ["@lvs"],
      "inputs": {"lvs_db": "@lvs/svdb"},
      "params": {"pdk": "pdk28@1.3", "top": "OTA", "rc_corner": "cworst"},
      "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 7200}
    }
  }
}
```

- **Request structure and limits**:
  - The entire request body must not exceed 1 MiB.
  - Top-level `request_id` (optional) provides 24-hour idempotency for the entire batch; individual subtask specifications must not include `request_id`, otherwise `400 bad_request` is returned.
  - `tasks` is a non-empty object whose keys are intra-batch task names (non-empty strings that must not contain `/` and must not start with `@`). The total number of subtasks must not exceed `info.limits.max_batch_submit`, otherwise `422 unsupported` is returned.
  - Only `batch` mode is permitted (`mode` defaults to `batch` when omitted); specifying `call` or `service` returns `400 bad_request`. Each subtask may include an optional `kind_version`, validated under the same rules as single-task submission.
- **Internal references and dependencies**:
  - Within `after`, use `@<name>` to reference a sibling task in the same batch (distinguished from existing server task IDs `tsk_…`, which may also be mixed in).
  - Within `inputs`, use `@<name>/<path>` (or `{"file": "@<name>/<path>", "entry": "…"}`) to reference a file in an intra-batch upstream task's directory; **the referenced task must be listed directly in that subtask's `after`**. v1 does not implicitly rewrite `@<name>` inside `params`.
  - Dependencies must form a directed acyclic graph (DAG); cycles, references to non-existent `@<name>`, or `inputs` referencing an intra-batch task not directly listed in that subtask's `after` return `400 bad_request`. If `after` references an existing server task that has already failed or been canceled, `409 conflict` (`error.reason` is `"upstream_terminal"`) is returned.
- **Quotes**: Each subtask may specify its own `quote` or omit it (in which case the server generates an equivalent quote for each). Multiple subtasks with identical specifications may share the same `quote`; the server must verify that the quote's remaining uses are sufficient to cover all uses in the batch (and that `kind_version` matches), otherwise returning `409 quote_invalid`.
- **Single-transaction atomicity and staged input pinning**: Within a single transaction, the server serializes the top-level idempotency check for `(user, request_id)`, then allocates all task IDs, rewrites `@<name>` references, and validates syntax, `kind_version`, quotes, per-task resource ceilings, the user's active task limit (`max_active_tasks`, checked as current non-terminal tasks plus the batch size), and storage quota. For inputs:
  - Files in `data/`, files in already-succeeded external task directories, and files in `parent` task directories: **existence is validated and contents are pinned immediately within this submission transaction**;
  - Intra-batch `@<name>/<path>` inputs and files in non-terminal external `after` task directories: **only path format and direct `after` dependencies are validated within this submission transaction and future input dependencies are registered**; contents are **atomically pinned** by the server when the corresponding upstream task enters `succeeded` (if the file is missing at that time, the downstream task fails at startup with `invalid_input`).
  If any check fails, **the entire batch is rolled back, 0 tasks are created, and any deducted quote uses are rolled back as well**. For failures attributable to a specific subtask, `error.task` is **required** (that subtask's name string); for batch-wide failures, `error.task` is omitted (see §6).
- **At runtime**: Returns `201` with `{"tasks": {"<name>": <task object>, …}}`. Once created, each subtask is an ordinary `batch` task; no separate "pipeline" entity is introduced at runtime, reusing `after`, `upstream_failed`, `labels`, and `task.state` events directly.

**Conditional Operations (`?if_version=<n>`) and Cancel/Delete**
- Both `POST /v1/tasks/{id}/cancel` and `DELETE /v1/tasks/{id}` support an optional query parameter `?if_version=<n>` (positive integer):
  - **Version check takes precedence**: When `?if_version=<n>` is supplied, the server **first** atomically checks whether the task's current `version` equals `n` (prior to `DELETE`'s terminal-state check). On mismatch, the operation is not performed; the server returns `409 conflict` (`error.reason` is `"version_mismatch"`) and includes the latest `"task": {…}` object at the top level of the error response body (§6).
  - For `DELETE /v1/tasks/{id}`, if the version matches (or `?if_version` is omitted) and the task is still in a non-terminal state, the server returns `409 conflict` (`error.reason` is `"not_terminal"`).
  - `POST /v1/tasks/{id}/cancel` returns `200` and the **updated task object** on success: when `?if_version=<n>` is supplied and matches, if the task is non-terminal it is canceled (`version` increments by `+1`); **if the task is already in a terminal state, it succeeds as a no-op without incrementing `version`, returning `200` and the current terminal task object directly**. When `?if_version` is omitted, cancel remains unconditionally idempotent.

| Task state at cancel time | Effect |
|---|---|
| **Never started** (`state` is `queued` and `started_at` is `null`, including waiting on `after`) | Withdrawn. Task enters `canceled`, incurs no compute cost, and its consumed quote use is refunded |
| **Currently running, or previously started and transparently requeued** (`state` is `running`, or `state` is `queued` with non-null `started_at`) | Stopped. Task enters `canceled`, compute cost is charged up to the time it stopped, and its consumed quote use is **not refunded**; outputs already produced remain in the task directory, can be read, and continue to accrue storage cost as usual |

- Child tasks of a canceled task are canceled along with it (§4.3). Tasks depending on it in `after` fail with `upstream_failed` (if a downstream task never started, its own consumed quote use is likewise refunded; see §2.3).
- When integrated with external schedulers such as LSF or Slurm, the server should preserve `?if_version` withdrawal atomicity as far as possible: if the external scheduler confirms the task started at the moment of withdrawal, the server must truthfully report the actual state and non-null `started_at` (and `run_s`); **if the server cannot confirm whether the task has started (e.g., node unreachable)**, it **must not** return a `200` task object implying confirmed withdrawal—it should wait to verify or return `500 internal` (upon receiving any non-`200` response, including `500`, the client keeps tracking the original task and must not resubmit elsewhere).
- To cancel many tasks at once, use bulk purge in §4.10.

**Listing**
- Returns up to `limit` tasks in reverse chronological order (default 100, maximum 1000), with response `{"items": [...], "truncated": false}`.
- `truncated` being `true` indicates earlier records exist. Pass `before=<task ID of the last item>` to continue paginating backward while keeping filter parameters unchanged.

### 4.8 Runtime Environment for Server-Side Programs

The following rules apply to all task kinds that run user programs, across all three modes.

**Working Directory and Environment Variables**

The program's current working directory is the task directory. The server injects the following environment variables:

| Variable | Contents |
|---|---|
| `SEANCER_URL` | Internal address at which the server is reachable |
| `SEANCER_TOKEN` | Temporary token representing the task owner, valid only while the task is running |
| `SEANCER_TASK_ID` | ID of this task |
| `SEANCER_HOME` | Read-only mount point of the owner's file space. Read logs and waveforms from other tasks directly as files without going through HTTP |

**Permissions and Constraints**
- The token has the same permissions as the owner, except it cannot call bulk purge (`POST /v1/purge`). Resource ceilings, active task limits, and storage quotas remain in effect.
- When a task is submitted with a temporary token, the server does not force-bind `parent`; if `parent` is unset, it is treated as an independent task and is not cascade-canceled by this program. Programs are still advised to set `parent` explicitly to their own `SEANCER_TASK_ID` (§4.3), which provides three benefits:
  - If the program is canceled or fails abnormally (such as crashing, or a `batch` or `call` program exceeding its runtime limit), its non-terminal child tasks are canceled along with it (a `service` program reaching its runtime limit ends normally and does not cancel child tasks).
  - Child tasks inherit the program's labels, so filtering and purging by label will not miss them.
  - Files written by the program into its own task directory can be passed directly as inputs to child tasks.
- `service` mode is not allocated EDA licenses. Compute-intensive work should be submitted as `batch` tasks.
- How `params` is passed to the program is defined by the task kind.

### 4.9 How Common Workflows Map to the Protocol (Reference)

| Use case | Implementation |
|---|---|
| Instant queries (device curves, PDK parameters) | Query task kind, `call` mode, results returned directly in `summary` |
| Simulation, DRC, LVS, PEX | Tool task kind, `batch` mode |
| Data analysis | Program task kind, `batch` mode. Reads outputs of other tasks and writes only conclusions into `summary` and small files |
| Rule-based monitoring | Program task kind, `service` mode. Reads files being written by a monitored task; when conditions trigger, publishes events, cancels tasks, or writes results |
| Optimization solver | Program task kind, `batch` mode. Writes candidate netlists into its own task directory, submits evaluation child tasks taking them as inputs, reads results, and chooses the next batch of candidates |
| Flow chaining (LVS → PEX → post-layout simulation) | Submit the entire flow atomically in one `POST /v1/tasks/batch` request, with each step's inputs pointing into the previous step's task directory; single-task `after` is used to append dependencies after already-existing tasks |

### 4.10 Bulk Purge

When there are many tasks or files, canceling and deleting them one by one is slow. `POST /v1/purge` performs this in a single request and returns immediately.

```json
{"cancel": true, "delete": ["tasks", "data"]}
```

| Field | Required | Description |
|---|---|---|
| `cancel` | Yes | When `true`, cancels all non-terminal tasks, including `service` tasks |
| `delete` | Yes | What to delete; may be an empty list. Valid values are listed below |
| `labels` | No | Process only tasks carrying these labels, e.g., stopping all tasks of a specific campaign. When `labels` is specified, `delete` must not include `data` |

| Value in `delete` | Deleted content |
|---|---|
| `outputs` | Files in all finished task directories; task records remain |
| `tasks` | All finished tasks and their directories |
| `data` | All files in `data/` |

**Execution Rules**
- Cancel first, then delete. When `labels` is omitted, tasks canceled by this request are also in scope for deletion. When `labels` is specified and `cancel` is `true`, parent-child cancellation still cascades as usual (§4.3), **but the deletion phase still matches `labels` independently**—tasks terminated via cascading cancellation whose own labels do not match `labels` (for example, a child task that overrode its parent's label) retain their records and outputs.
- Once the server accepts the request, deleted tasks and file paths become invisible immediately; except for underlying input data still pinned by other non-terminal tasks (which remains retained and continues to count toward storage quota and storage cost until all referencing non-terminal tasks finish; see §4.2), all other space is reclaimed and stops accruing cost immediately, while physical deletion may complete in the background.
- For deleted tasks still within their 24-hour `request_id` idempotency window, the server retains their idempotency tombstones until the 24-hour window expires (§4.7).
- Both `cancel` and `delete` must be provided explicitly with no defaults, to prevent accidental data loss.

Response example:

```json
{"canceled_tasks": 12, "deleted_tasks": 340, "deleted_bytes": 549755813888}
```

Here `deleted_bytes` is the **total visible file bytes logically deleted by this operation**; if part of the underlying data remains pinned by other non-terminal tasks (e.g., when purging a single campaign with `labels`), actual quota occupancy is released once all non-terminal tasks referencing it finish (§2.4, §4.2).

## 5. Events

```json
{"seq": 184467, "time": "2026-11-05T02:27:10Z", "task": "tsk_01JBX3K9T2V8M4Q6R7S5W0Y1Z2", "type": "task.state",
 "data": {"from": "running", "to": "succeeded"}}
```

| Method | Path | Description |
|---|---|---|
| `GET` | `/v1/events?after=<seq>&wait=N&task=<id>` | Return events with sequence numbers greater than `after`. If there are no new events, wait at most `N` seconds. `task` is optional |
| `POST` | `/v1/events` | Publish a custom event: `{"type": "x.monitor.triggered", "task": "tsk_…", "data": {…}}` (`task` is optional; `type` must start with `x.`; `data` must not exceed 64 KiB). Returns `201` with the complete event object containing server-assigned `seq` and `time` |

`GET` response:

```json
{
  "items": [
    {
      "seq": 184467,
      "time": "2026-11-05T02:27:10Z",
      "task": "tsk_01JBX3K9T2V8M4Q6R7S5W0Y1Z2",
      "type": "task.state",
      "data": {"from": "running", "to": "succeeded"}
    }
  ],
  "last_seq": 184470,
  "gap": false
}
```

- Events for each user have strictly increasing `seq`.
- **Where to start reading**: Without `after`, no events are returned (`"items": []`), only the current `last_seq`. The client can use it as a starting cursor to receive events from this moment onward; to read all still-retained historical events, use `after=0`.
- The only standard event is `task.state` (state transitions); all others are custom events. `call` tasks do not emit `task.state` events.
- **Purpose of custom events**: Because the server cannot initiate connections to clients, `service` programs use custom events to notify clients, which receive them by reading the event stream.
- **Event loss**: Events are retained for a finite period. When `gap` is `true`, it indicates only that purged events existed after `after` (the server does not guarantee returning the exact lost range); the client should re-query the state of relevant tasks, and custom `x.*` events from that period cannot be recovered by re-querying task state.

## 6. Request Errors

Request errors report rejections or faults at the HTTP request layer, distinct from task execution failures after a task enters execution (§4.6). Receiving an explicit `4xx`, `503`, or `507` on an initial submission means the request was not accepted; however, **`500 internal` does not guarantee that the request was not accepted, and the client must treat it as an indeterminate outcome**. Furthermore, **once a submission has entered an indeterminate-outcome state, no subsequent non-`200`/`201` response to a confirmation retry can prove that an earlier in-flight request will not ultimately take effect**.

```json
{"error": {"code": "unsupported", "message": "resources.cpu is 128, exceeding the batch mode limit of 64"}}
```

| HTTP | code | Meaning |
|---|---|---|
| 400 | `bad_request` | The request itself is invalid, including missing required fields, parameter validation failure, or missing inputs. Trying another server will yield the same result |
| 401 | `unauthorized` | Missing or invalid key |
| 404 | `not_found` | Does not exist, or belongs to another user |
| 409 | `conflict` | Current state or idempotency record conflicts with the operation; see the required `error.reason` table below |
| 409 | `quote_invalid` | Quote does not exist, has expired, lacks sufficient remaining uses, or does not match the task's `kind`, `kind_version`, `mode`, or `resources`. Request a new quote and retry |
| 422 | `unsupported` | Request is valid, but this server cannot fulfill it: unknown task kind, `kind_version` mismatch or undeclared version, unsupported mode, resource or batch size (`max_batch_submit`) limit exceeded, or missing required PDK or tool. Another server may be able to fulfill it |
| 503 | `busy` | Temporarily unable to accept: `call` or `service` cannot start immediately, the user has reached the active task limit, or the server is under maintenance. `batch` tasks never receive this error simply because the server is full; they enter the queue instead |
| 507 | `storage_full` | Storage quota is full; files must be deleted first |
| 500 | `internal` | Internal server error. **Does not guarantee that the request was not accepted**; when received on task submission, the client must treat the outcome as indeterminate and lock onto the original `request_id` to confirm (§4.7) |

**`error.reason` for `409 conflict`**

In the following five conflict scenarios, the `error` object **must** include the corresponding `reason` string field (optional in other scenarios):

| `error.reason` | Trigger condition | Extra top-level field |
|---|---|---|
| `idempotency_deleted` | Within the 24-hour idempotency window, the original task (or some/all tasks of a batch submission) matched by `request_id` has been deleted | None |
| `idempotency_payload_mismatch` | A duplicate submission with the same `request_id` has a different request payload from the first submission | None |
| `version_mismatch` | `?if_version=<n>` does not match the task's current `version` | `"task": {<current latest task object>}` |
| `not_terminal` | Attempting to `DELETE` a task that has not yet entered a terminal state | None |
| `upstream_terminal` | `after` references a task on the server that is already in `failed` or `canceled` | None |

- `message` must clearly explain the concrete reason so both humans and agents know how to fix it.
- On `POST /v1/tasks/batch` rollback: if the failure can be attributed to a specific subtask, the `error` object **must** include a string field `task` naming the offending subtask: `{"error": {"code": "…", "task": "pex", "message": "…"}}`; if the failure is batch-wide (such as invalid top-level structure, exceeding `max_batch_submit`, dependency cycle, or top-level `request_id` conflict), omit `error.task` (§4.7).
- Finer-grained codes or reasons may be added in the future. Clients encountering an unrecognized code should fall back to the HTTP status code.

## 7. Extensions

### 7.1 Extension Rules

- **New features**: Declared via `info.features`. Clients must check before use and must not use features not declared by the server.
- **New fields**: Only optional fields may be added. Extension fields may also use the `x-` prefix.
- **New endpoints**: May be added under `/v1` and declared in `features`. Incompatible changes use `/v2`.
- **New task kinds and version evolution**: Task kinds are second-tier extensions and may be added by servers at any time. When making incompatible changes to an existing task kind, keep the `kind` name unchanged and update `version` (§2.2); a kind without a declared `version` is compatible only with that server itself.
- **Test kind**: Every server must provide the `echo` kind supporting all three modes, for testing the protocol, server selection, and retries without EDA tools.

| `echo` parameter | Description |
|---|---|
| `sleep_s` | Simulated runtime duration |
| `fail` | Fail with the specified error, e.g., `{"code": "system_error", "retryable": true}` |
| `summary`, `verdict` | Written verbatim into the result |

### 7.2 Reserved Extensions

The following features are not provided in v1, with their names reserved:

| feature | Description |
|---|---|
| `resumable_upload` | Chunked resumable upload for large files |
| `dirs` | Subdirectories inside `data/` |
| `archive_download` | Downloading a task directory as an archive |
| `quote_hold` | Capacity-reserving quote: guarantees capacity to accept the task during the validity window |
| `retention` | Automatic expiration and deletion of task directories or uploaded files |
| `signals` | Sending custom signals to a task, such as pause or parameter adjustment |
| `events_push` | Pushing events via SSE |
| `status` | Server-wide load overview not tied to a specific task |
| `max_cost` | Per-task cost cap; task is terminated if exceeded |
| `queue_info` | Reporting queue position and related info for queued tasks |
| `after_verdict` | Allowing `after` to require an upstream task's verdict to be `pass`, preventing the downstream task from starting otherwise |
| `max_output` | Per-task output size ceiling; task is terminated if exceeded to prevent a single task from filling the entire quota |
| `conditional_files` | Conditional file writes and deletions (e.g., `?if_sha256=`) to prevent concurrent overwrites or accidental deletions (reusing the same pattern as task `?if_version=`) |

### 7.3 `relays` Extension: Unified Entry Relay

When an organization operates multiple compute nodes behind an intranet or tunnels, an externally reachable entry server may declare `"relays"` in `info.features` and list the same-domain downstream nodes it can relay for in `info.relays` (§2.1). Clients only need to configure that entry node and a single user API key to reach each downstream node's standard `/v1/*` API through the unified entry point (for automatic client discovery, see [client.md](client.md) §2.3).

- **Endpoint**: `{METHOD} /v1/relays/{name}/v1/{path...}`
  - Sits under the `/v1/` path prefix, naturally compatible with existing `location /v1/` reverse-proxy rules without requiring path changes in front-end proxies such as Nginx.
  - The entry node transparently forwards requests in a single hop to `/v1/{path...}` on the corresponding downstream node, without participating in downstream task scheduling, file storage, or cost accounting.
- **Entry-side rules**:
  - **Authentication**: Accepts only long-lived user API keys and verifies that the user is enabled; **rejects temporary task-runtime `SEANCER_TOKEN`s** (returning `401 unauthorized`) to prevent server-side task programs from pivoting laterally across hosts.
  - **Target lookup**: Returns `404 not_found` if `{name}` does not exist or is disabled.
  - **Loop prevention**: If an inbound request already carries the `X-Seancer-Relay-Hop` header, returns `400 bad_request` immediately; always attaches `X-Seancer-Relay-Hop: 1` when forwarding downstream, forbidding multi-hop recursive relaying.
  - **Pure streaming passthrough**: Strips inbound `Authorization` headers and any client-supplied `X-Seancer-Gateway-*` headers, and streams query parameters, request bodies, and response bodies verbatim (including long-poll event streams, log `Range` reads, and large file uploads/downloads), without buffering duplicate file copies on the entry node's disk.
  - **Same-domain internal auth headers**: The entry node attaches `X-Seancer-Gateway-Key` (a pre-shared internal secret agreed with the downstream node) and `X-Seancer-Gateway-User` (the username authenticated at the entry node) when forwarding downstream.
- **Downstream-side rules (disabled by default, explicitly enabled)**:
  - **Trust verification**: Gateway trust mode is disabled by default. Only when the downstream node explicitly enables gateway trust configuration and `X-Seancer-Gateway-Key` passes constant-time verification does it accept `X-Seancer-Gateway-User` as the request user (when disabled, these headers are ignored; when enabled, the downstream node's normal `Authorization: Bearer` authentication continues to work as usual; key verification failure returns `401 unauthorized`).
  - **User status and auto-provisioning**: Validates that the `X-Seancer-Gateway-User` username is legal; if the user already exists downstream and is disabled, rejects the request (`401 unauthorized`); if the user does not yet exist and `auto_create_user` is enabled (default `true`), automatically initializes the user and file directories using that downstream node's default storage quota (if `auto_create_user` is disabled, returns `401 unauthorized`).
  - **Deployment prerequisite**: Downstream nodes with gateway trust mode enabled must be exposed only on a controlled intranet or bound to loopback via tunnels such as SSH or frp for entry-node access; they must never be exposed directly to the public internet.

## Appendix A: Endpoint Summary

| Group | Endpoints |
|---|---|
| Info | `GET /v1/info`, `GET /v1/kinds`, `GET /v1/kinds/{kind}`, `POST /v1/quotes`, `GET /v1/usage` |
| Files | `GET /v1/files`, `PUT /v1/files/{name}`, `GET /v1/files/{path}`, `DELETE /v1/files/{path}` |
| Tasks | `POST /v1/tasks`, `POST /v1/tasks/batch`, `GET /v1/tasks`, `GET /v1/tasks/{id}`, `POST /v1/tasks/{id}/cancel`, `DELETE /v1/tasks/{id}`, `POST /v1/purge` |
| Events | `GET /v1/events`, `POST /v1/events` |
| Relays | `/v1/relays/{name}/v1/*` (when `features` includes `relays`) |

## Appendix B: Examples

### B.1 DRC

```http
POST /v1/quotes
{"kind": "layout.calibre-drc", "kind_version": "1", "inputs": {"layout": "top-9f86d0e1.gds"},
 "params": {"pdk": "pdk28@1.3", "top": "ADC_TOP"},
 "resources": {"cpu": 16, "memory_mb": 65536, "max_runtime_s": 7200}}
→ 201 {"id": "quo_01JC2F8M…", "expires_at": "2026-11-06T03:10:00Z", "kind": "layout.calibre-drc",
       "kind_version": "1", "mode": "batch", "max_tasks": 1,
       "price": {"unit": "CNY", "compute_per_min": 1.6}, "start_now": true, …}

PUT /v1/files/top-9f86d0e1.gds              (request body is file contents)
→ 201 {"path": "top-9f86d0e1.gds", "size_bytes": 2147483648, "sha256": "9f86d0…", "modified_at": "…"}

POST /v1/tasks                               (same task specification, adding "quote": "quo_01JC2F8M…" and "request_id")
→ 201 {"id": "tsk_01JBX4M2…", "version": 1, "kind": "layout.calibre-drc", "kind_version": "1",
       "state": "queued", "started_at": null,
       "quote": {"id": "quo_01JC2F8M…", "expires_at": "2026-11-06T03:10:00Z", "max_tasks": 1,
                 "price": {"unit": "CNY", "compute_per_min": 1.6}},
       "dir": "layout.calibre-drc/tsk_01JBX4M2…/", …}

(The server was idle when quoted, but full at submission time: the task queues normally at the quoted price.
 The client can keep waiting, or conditionally withdraw via POST /v1/tasks/tsk_01JBX4M2…/cancel?if_version=1 and submit elsewhere.)

GET /v1/tasks/tsk_01JBX4M2…?wait=60
→ 200 {"id": "tsk_01JBX4M2…", "version": 3, "state": "succeeded",
       "usage": {"queued_s": 1180, "run_s": 843, "cost": 22.48},
       "result": {"verdict": "fail", "summary": {"violations_total": 12, …},
                  "outputs": {"report": "layout.calibre-drc/tsk_01JBX4M2…/drc.rpt"}, "error": null}}

GET /v1/files/layout.calibre-drc/tsk_01JBX4M2…/drc.rpt
```

### B.2 Instant Query

```http
POST /v1/tasks
{"kind": "query.device", "kind_version": "1", "mode": "call",
 "params": {"pdk": "pdk28@1.3", "device": "nch_lvt", "w": "1u", "l": "60n", "curve": "id-vgs", "vds": 0.9},
 "resources": {"cpu": 1, "memory_mb": 1024, "max_runtime_s": 30}}
→ 200 {"id": "tsk_01JBX5A1…", "version": 2, "kind": "query.device", "kind_version": "1", "state": "succeeded",
       "quote": {"id": "quo_01JC2H3K…", "expires_at": "2026-11-06T03:20:00Z", "max_tasks": 20,
                 "price": {"unit": "CNY", "compute_per_min": 0.3}},
       "usage": {"queued_s": 0, "run_s": 2, "cost": 0.01},
       "result": {"verdict": "none", "summary": {"columns": ["vgs", "id"], "rows": [[0.0, 1.2e-12], …]},
                  "outputs": {}, "error": null}}
```

No quote was requested beforehand, so the server generated an equivalent quote `quo_01JC2H3K…` (returned as a compact quote snapshot in the task object's `quote` field). It allows 20 uses, and this task consumed 1; within its validity window, queries with the same specification may attach it to keep running at this price.

### B.3 Monitoring a Simulation with a `service` Program

Assume the server provides a Python program kind `py.run` that writes `params.args` into `args.json` in the task directory. The monitor records and compares `version` (so it can detect even a `running → queued → running` transparent requeue between two polls and reopen the log), and conditionally cancels the target task using `?if_version=`, publishing the trigger event only when this request actually transitions the target to `canceled`.

```json
{"kind": "py.run", "mode": "service", "inputs": {"code": "watch-5c1e9a07.py"},
 "params": {"args": {"target": "tsk_01JBX3K9…"}},
 "resources": {"cpu": 1, "memory_mb": 512, "max_runtime_s": 86400}}
```

```python
import json, os, re, time, requests

TERMINAL = {"succeeded", "failed", "canceled"}
api = os.environ["SEANCER_URL"] + "/v1"
s = requests.Session()
s.headers["Authorization"] = "Bearer " + os.environ["SEANCER_TOKEN"]
target = json.load(open("args.json"))["target"]

def task():
    return s.get(f"{api}/tasks/{target}").json()

def watch():
    while True:
        t = task()
        if t["state"] in TERMINAL:
            return
        if t["state"] != "running" or not t["log"]:
            time.sleep(10)
            continue
        ver, log_path = t["version"], t["log"]
        with open(os.path.join(os.environ["SEANCER_HOME"], log_path), "rb") as log:
            while True:
                if re.search(rb"time step .* too small", log.read()):
                    resp = s.post(f"{api}/tasks/{target}/cancel", params={"if_version": ver})
                    if resp.status_code == 200 and resp.json()["state"] == "canceled":
                        s.post(f"{api}/events", json={"type": "x.monitor.triggered", "task": target,
                                                      "data": {"rule": "timestep", "action": "canceled"}})
                    return
                cur = task()
                if cur["state"] in TERMINAL:
                    return
                if cur["version"] != ver or cur["log"] != log_path:
                    break  # State transitioned (including resume after transparent requeue) or log path changed; return to outer loop to re-check and reopen log
                time.sleep(5)

watch()
```

Clients receive this notification via `GET /v1/events?after=<seq>&wait=60`.

### B.4 Atomically Chaining LVS and PEX with `POST /v1/tasks/batch`

The entire flow can be submitted atomically in one `POST /v1/tasks/batch` call without waiting for LVS to finish and without risking a half-submitted flow (if LVS was already submitted separately, downstream tasks can also be appended using `POST /v1/tasks` with `"after": ["tsk_01JBX6B2…"]`).

```http
POST /v1/tasks/batch
{"request_id": "9a4c1e20-3f12-4b8e-8a10-2c5d7e9f1a33",
 "tasks": {
   "lvs": {"kind": "layout.calibre-lvs", "kind_version": "1",
           "inputs": {"layout": "top-9f86d0e1.gds", "schematic": "top-77a1c3e0.cdl"},
           "params": {"pdk": "pdk28@1.3", "top": "OTA"},
           "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 3600}},
   "pex": {"kind": "layout.calibre-pex", "kind_version": "1",
           "after": ["@lvs"], "inputs": {"lvs_db": "@lvs/svdb"},
           "params": {"pdk": "pdk28@1.3", "top": "OTA", "rc_corner": "cworst"},
           "resources": {"cpu": 8, "memory_mb": 32768, "max_runtime_s": 7200}}
 }}
→ 201 {"tasks": {
         "lvs": {"id": "tsk_01JBX6B2…", "version": 1, "kind": "layout.calibre-lvs", "kind_version": "1",
                 "state": "queued", "dir": "layout.calibre-lvs/tsk_01JBX6B2…/", …},
         "pex": {"id": "tsk_01JBX6C9…", "version": 1, "kind": "layout.calibre-pex", "kind_version": "1",
                 "state": "queued", "after": ["tsk_01JBX6B2…"],
                 "inputs": {"lvs_db": "layout.calibre-lvs/tsk_01JBX6B2…/svdb"},
                 "message": "Waiting for tsk_01JBX6B2…", …}
       }}
```

`after` checks state only: if LVS completes execution with a mismatch, PEX still starts (§4.3).
