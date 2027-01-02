# seancer Server Architecture and Implementation Specification

> Status: Draft 1.0-draft (incorporating first-round architecture review revisions). This document specifies the seancer server's internal module breakdown, data model, atomic transactions and file crash consistency, input pinning and snapshots, scheduler and execution backend contracts, task kind adapters, user program security boundaries, and failure recovery mechanisms.
>
> For the external HTTP protocol, see [protocol.md](protocol.md); for client behavior, see [client.md](client.md).
>
> This document uses single-node Linux + SQLite WAL (`synchronous = FULL`) as the baseline model. The core architecture remains web-framework agnostic and aligns with the finalized Go (`CGO_ENABLED=0` + `modernc.org/sqlite`) engineering assumptions for connection pooling, canonical JSON digesting, and Linux process limits, while preserving clean contract boundaries for migrating to PostgreSQL and integrating external cluster schedulers (LSF, Slurm).

## 1. Positioning, Deployment Topology, and Trust Boundaries

### 1.1 Deployment Topology

Each compute provider runs an independent seancer server instance exposing the unified v1 HTTP interface (all 18 core endpoints). Server instances do not communicate directly with one another:

| Topology | Deployment Location | Execution Backend | Storage Layout | Target Use Cases |
|---|---|---|---|---|
| **Single-Node Compute Deployment** | Runs directly on a Linux server/workstation with EDA tools and PDKs installed | Local process backend (`LocalBackend`) | Local filesystem (XFS / ext4 recommended; single disk or RAID) | Single large-memory EDA server, shared departmental simulation host, development/testing environments |
| **Internal Cluster Gateway Deployment** | Runs on a cluster submit/gateway node without carrying heavy compute workloads itself | External cluster backend (`ClusterBackend`: LSF `bsub` / Slurm `sbatch`) | Gateway and compute nodes mount the same shared filesystem (NFS / Lustre / GPFS); database resides on local SSD or internal PostgreSQL | Organization-wide multi-node EDA compute clusters |

Regardless of topology, clients observe the exact same protocol. If a central gateway is introduced in the future, it likewise exists strictly as an upper-layer server implementing the same protocol.

### 1.2 Multi-User Isolation Assumptions and Reverse Proxy Recommendations

- **Network and front-end reverse proxy**: The server assumes deployment within a controlled internal organizational network. Production deployments should place a reverse proxy (such as Nginx, Caddy, or Envoy) in front to centrally handle:
  - TLS termination and certificate rotation;
  - Connection concurrency limits and baseline rate limiting;
  - **Disabling proxy request-body buffering** for `PUT /v1/files/{name}` (enabling streaming passthrough) and raising the body size limit above `info.limits.max_upload_bytes`;
  - Setting the upstream read timeout greater than `max(limits.max_wait_s, limits.call.max_runtime_s) + 15s` for long-polling and synchronous invocation endpoints (`GET /v1/tasks/{id}`, `GET /v1/events`, and `call` mode of `POST /v1/tasks`).
- **Strict multi-user isolation**: Each long-lived API Key uniquely binds to one user (`user_id`). All files, quotes, idempotency records, tasks, and events are isolated primarily by `user_id`. Any cross-user access to a resource (task ID, quote ID, file path) always returns `404 not_found`, making no distinction between "resource does not exist" and "resource belongs to another user" (protocol §0).

### 1.3 Four Trust Boundaries

The server internals are partitioned into four boundaries by privilege and trust level; no layer may bypass a boundary:

```text
 External Client / Server-Side User Program
              │  HTTPS / HTTP (Bearer Token only)
══════════════▼══════════════════════════════════════════ Boundary 1: External HTTP Ingress Layer
 [1. External HTTP Layer] AuthN/AuthZ, size limits, unknown top-level field rejection, path sanitization
              │  Normalized internal requests
══════════════▼══════════════════════════════════════════ Boundary 2: State Machine & Transaction Core
 [2. State Machine & Transaction Layer] SQLite WAL (FULL) / PG tx: idempotency, quote deduction, quotas, state transitions & FS op log
              │  Persisted task commands / state callbacks
══════════════▼══════════════════════════════════════════ Boundary 3: Controlled Scheduler & Backend Layer
 [3. Scheduler & Backend / Kind Adapters] Workspace assembly, safe unpacking, env sanitization, resource limits & lifecycle monitoring
              │  Restricted OS process / cluster job (enforced per isolation profile + read-only SEANCER_HOME + temporary Token)
══════════════▼══════════════════════════════════════════ Boundary 4: Controlled Tool Process / User Program Sandbox
 [4. EDA Tool Process / Server-Side User Program] Write access restricted to current task dir; HTTP API callbacks via scoped SEANCER_TOKEN
```

1. **External HTTP Layer**: Treats all requests—both from external clients and from loopback callbacks—as untrusted input. Enforces `Authorization: Bearer <token>` validation, caps JSON request bodies at 1 MiB (`data` in `POST /v1/events` at 64 KiB; file uploads at `limits.max_upload_bytes`), rejects unrecognized top-level fields in task specifications that do not begin with `x-` (protocol §0), and performs lexical and physical path traversal checks on all filenames and relative paths.
2. **Internal State Machine & Transaction Layer**: The single source of truth. Idempotency records, remaining quote counts, active task counts, `version` state transitions, internal dispatch phases (`dispatch_state`), input pinning reference counts, file mutation intent logs (`pending_fs_ops`), event `seq` allocation, and storage billing watermarks may only be mutated via ACID transactions.
3. **Scheduler, Execution Backend (`Backend`), and Kind Adapters (`Kind`)**: Trusted internal execution components that prepare directories, dispatch jobs, and report execution outcomes strictly according to committed database state; they never bypass the transaction layer to alter task state directly.
4. **Server-Side User Programs**: **Treated as untrusted code requiring kernel-level sandbox isolation**. Although submitted by authorized internal users, they may contain defects (infinite loops, disk exhaustion, fork bombs, accidental data deletion) or attempt unauthorized access. User programs must never access the server's SQLite database, configuration files, other users' directories, or their own user's internal management directory (`_internal/`). **Whenever any task kind that executes arbitrary user code (such as `py.run`) is enabled, the host must enable and pass kernel-level execution isolation and read-only mount self-checks (`isolation = "cgroup_bwrap"`). The unprivileged `basic` profile is restricted strictly to trusted fixed-command adapters and single-node functional testing; registering user-program `Kind`s is strictly prohibited when host isolation capabilities are insufficient** (see §7).

---

## 2. Internal Module Breakdown and Dispatch Decoupling

### 2.1 Module Breakdown

The server comprises 11 resident runtime modules and 1 offline/administration CLI:

| Module | Core Responsibilities | Covered Protocol Endpoints / Internal Interfaces |
|---|---|---|
| **HTTP API Layer** | Routes all 18 endpoints, extracts Bearer tokens, enforces strict JSON deserialization (rejecting duplicate keys and unknown non-`x-*` top-level fields), formats standard errors, handles HTTP `Range` partial responses, and manages long-polling suspension and timeouts | All 18 endpoints in protocol Appendix A |
| **Authentication & User Management (`Auth`)** | Verifies long-lived API Keys (comparing SHA-256 hashes) and user enabled status; issues, validates, and immediately revokes runtime temporary `SEANCER_TOKEN` credentials (flagged to prohibit `purge`) | Global auth middleware, `SEANCER_TOKEN` lifecycle |
| **Idempotency & Transaction Coordinator (`Idempotency`)** | Serializes concurrent submissions per `(user_id, request_id)`; executes 24-hour idempotency checks (tombstone first, then endpoint and RFC 8785 payload digest); coordinates lock-free waiting for concurrent replays of running `call` tasks | `POST /v1/tasks`, `POST /v1/tasks/batch` |
| **Quote Engine (`QuoteEngine`)** | Computes unit price and `start_now` snapshot from `(kind, mode, resources)` and live load; issues explicit quotes and equivalent quotes for direct submissions; atomically deducts and refunds `max_tasks` for unstarted tasks | `POST /v1/quotes`, task submission and cancel / upstream-failure refunds |
| **File Storage, Pinning & Quotas (`Storage`)** | Crash-consistent upload/delete/purge driven by `pending_fs_ops`; hard links for immutable inputs and independent snapshots for running `parent` inputs; safe archive unpack cache; `used_bytes` accounting and terminal/runtime quota enforcement | `GET/PUT/DELETE /v1/files*`, `POST /v1/purge` |
| **Task State Machine & Scheduler (`Scheduler`)** | Manages five-state task transitions, `version` increments, and internal persistent dispatch states (`dispatch_state`/`dispatch_id`); handles `after` DAG unlocking, `parent` cascade cancellation, and downstream `upstream_failed`; dequeues queued tasks according to resource capacity | `POST/GET/DELETE /v1/tasks*`, `cancel`, `purge` |
| **Execution Backend (`Backend`)** | Encapsulates compute resource allocation, controlled launch wrappers (`dispatch_id` startup registration plus `rlimit`/cgroup setup), runtime and RSS/cgroup monitoring, conditional withdrawal and forced kills, and collection of actual `cpu_s`/`peak_memory_mb` | `LocalBackend` (MVP), `ClusterBackend` (LSF/Slurm) |
| **Task Kind Registry (`KindRegistry`)** | Loads and validates task kind manifests, `version`, and required isolation profiles; performs parameter validation, per-task input mounting/injection into workspaces, command construction, progress extraction, and terminal result parsing; provides built-in three-mode `echo@1` | `GET /v1/info`, `GET /v1/kinds`, `GET /v1/kinds/{kind}` |
| **Cost Accounting & Metering (`Metering`)** | Records `compute_ledger` and task `run_s`/`cost` by actual execution intervals; integrates per-user storage usage over time into `storage_ledger`; persists runtime heartbeat watermarks; serves `?since=` queries | `GET /v1/usage`, task object `usage` |
| **Event Log (`EventLog`)** | Atomically allocates per-user monotonically increasing `seq` and writes `task.state` events inside state-transition transactions; accepts `x.*` custom events; maintains in-memory subscription notifiers and `event_min_seq` gap (`gap`) detection | `GET /v1/events`, `POST /v1/events` |
| **Background Janitor (`Janitor`)** | Replays unfinished `pending_fs_ops` before asynchronously removing `_internal/trash/` on startup; periodically cleans expired >24h idempotency records, expired `call` tasks, expired quotes, aged events, orphan temporary files, and idle unpack caches | Startup recovery and background periodic goroutines |
| **Operations Admin CLI (`Admin CLI`)** | Creates/disables users, issues/revokes API Keys, adjusts per-user storage quotas, and inspects database and storage health (occupies no HTTP protocol endpoints) | Local administrative commands (see §10.3) |

### 2.2 Unified Submission Admission Order and Asynchronous Dispatch Decoupling

The server strictly moves all unbounded slow I/O (recursive hard-linking, snapshot copying, archive unpacking, process start/stop waiting) out of SQLite's single-writer transaction, and enforces a unified **5-step admission order** across all task submission endpoints (all three modes of `POST /v1/tasks` and `POST /v1/tasks/batch`):

1. **Unified 5-step submission admission path**:
   - **Step 1: `(user_id, request_id)` idempotency gating** (when `request_id` is supplied): Acquire the sharded in-memory gate lock for `(user_id, request_id)` and query unexpired `idempotency_records` via the read connection (or a short check).
   - **Step 2: Tombstone check**: If a record is found and `is_deleted == 1`, immediately release the gate lock and return `409 conflict` (`error.reason = "idempotency_deleted"`).
   - **Step 3: Endpoint and canonical payload digest comparison**: If a non-deleted record is found (`is_deleted == 0`), check both `endpoint` and the RFC 8785 canonical `payload_sha256`. Any mismatch returns `409 conflict` (`error.reason = "idempotency_payload_mismatch"`). **On an exact match, immediately enter idempotent replay** (before any capacity or slot reservation, preventing replays of running or completed `call`/`service` tasks from being erroneously rejected with `503 busy` when the host is currently full).
   - **Step 4: New-request preflight, out-of-transaction input staging, and immediate slot reservation**: For a new request that missed idempotency, perform synchronous structural/parameter preflight **outside** any SQLite write transaction, and stage hard-link trees for known inputs or independent stable snapshots for running `parent` inputs under `_internal/tmp/pin_<stage_id>/` (see §4.2). For `call` or `service` mode, atomically reserve `(cpu, memory_mb)` in the in-memory resource ledger at this point (and for `service`, synchronously check and reserve a `service.max_per_user` slot); if capacity is insufficient, clean up the staging directory and immediately return `503 busy` (without writing an idempotency record).
   - **Step 5: Atomic short write transaction commit**: Open a `BEGIN IMMEDIATE` short write transaction, re-verify idempotency, active task count, storage quota, and unchanged input sources, deduct quotes, and persist the task(s) (`batch` starts at `state = 'queued', version = 1, dispatch_state = 'none'`; `call` and `service` start at `state = 'running', version = 1, started_at = now, dispatch_state = 'dispatching', dispatch_id = 'dsp_<ulid>'`), input references, idempotency record, and `pending_fs_ops` entry, then commit immediately. **On any failure or rollback in Steps 4–5, deterministically release any reserved in-memory slots and asynchronously clean up `_internal/tmp/pin_<stage_id>/`**.

2. **Two-phase persistent dispatch and cancel serialization (eliminating double-run windows)**:
   - **`batch` asynchronous dispatch**: Immediately after the admission transaction commits, return `201` and wake the scheduler. When dispatching a task, the scheduler shares a **per-task mutex (`task_lock[task_id]`)** with `cancel` requests for that task and uses the internal persistent field `dispatch_state` (`'none' -> 'dispatching' -> 'dispatched'`; the external protocol `state` remains `'queued'`, without introducing a 6th external state) to bridge the process-spawn critical section:
     1) **Intent persistence (short write transaction)**: Verify `state == 'queued' AND unsatisfied_deps == 0 AND dispatch_state == 'none'`, write `dispatch_state = 'dispatching'` and a unique `dispatch_id = 'dsp_<ulid>'`, then commit.
     2) **Out-of-transaction workspace assembly and startup registration**: Execute `PrepareWorkspace` outside any transaction (validating deferred inputs and unpacking archives) and launch the backend wrapper. **Before actually calling `execve` on user/tool code**, the wrapper completes persistent startup identity registration (the local backend writes `_internal/runs/<dispatch_id>.json` and blocks on a server transaction confirmation pipe byte; the cluster backend returns the external Job ID tagged with `dispatch_id`).
     3) **Confirm running (short write transaction)**: Write `state = 'running'`, `version = version + 1`, `started_at = COALESCE(started_at, now)`, `last_resumed_at = now`, `dispatch_state = 'dispatched'`, `backend_ref`, a new `compute_ledger` execution segment, and the `task.state` event, then commit; immediately afterward release the local wrapper pipe so the target program formally executes.
   - **`call` and `service` immediate launch**: After the admission transaction persists (`state = 'running', version = 1, dispatch_state = 'dispatching'`), perform unpacking and child process spawning outside the transaction, register `_internal/runs/<dispatch_id>.json`, and update `dispatch_state` to `'dispatched'` in a short transaction (without modifying `state` or `version`). `service` immediately returns `201`; `call` releases the gate lock and waits until the task enters a terminal state (`version = 2`) before returning `200` (if post-admission unpacking or process launch fails, the task is already in `running`, so it uniformly transitions `running -> failed` and releases its slots; see §6.2).

3. **Lossless long-polling wakeup and list/event query rules**:
   - `GET /v1/tasks/{id}?wait=N` (`&until=started`), `GET /v1/events?after=<seq>&wait=N`, and concurrent idempotent replay waits for `call` mode uniformly follow the sequence: **"register in-memory notification subscription → release any held database/idempotency gate lock → re-check current state/terminal status/seq once via the read-only pool → if already satisfied, unsubscribe and return immediately; otherwise block until notified or timed out."** This completely eliminates missed single-shot terminal notifications between DB read and sleep, as well as lock-held blocking (`0 <= N <= limits.max_wait_s`; out-of-range returns `400 bad_request`).
   - `GET /v1/tasks` filters the current user's tasks with `is_deleted = 0` ordered by `task_seq DESC` (supporting `state`, `kind`, `mode`, multiple `label=k:v` filters, and `parent`; `limit` defaults to `100`, max `1000`), and `before=<task_id>` locates that task's `task_seq` for stable backward cursor pagination.
   - `GET /v1/events` without `after` returns only `{"items": [], "last_seq": users.event_last_seq, "gap": false}`. `POST /v1/events` enforces that `type` starts with `"x."` and serialized `data` does not exceed 64 KiB (otherwise `400 bad_request`); if optional `task` is provided, it must belong to the current user and not be deleted (otherwise `404 not_found`). Inside a write transaction, it increments `users.event_last_seq`, writes the event, and returns `201`.

---

## 3. Data Model and Critical Atomic Transactions

### 3.1 Database Durability Baseline, Connection Pooling, and Global Lock Ordering

- **SQLite WAL and `synchronous = FULL` durability baseline**:
  - Uses a pure-Go, CGO-free driver (`modernc.org/sqlite`, built with `CGO_ENABLED=0`). Because EDA tasks have high per-run cost and low metadata write QPS, **`PRAGMA journal_mode = WAL`** and **`PRAGMA synchronous = FULL`** are enforced by default (paired with `fsync` on critical files and parent directories), ensuring that idempotency records, task state transitions, and `pending_fs_ops` logs already acknowledged to clients with `200`/`201` are never lost even across sudden host power loss or kernel panics. (If a specific test environment explicitly downgrades to `synchronous = NORMAL`, only server-process crash consistency is guaranteed, not protection against host power-loss rollback.)
  - **Read/write connection pool separation and `sql.Tx` self-deadlock protection**: Split into two separate `database/sql` pools—the **writer pool is pinned to `SetMaxOpenConns(1)`**, while the **read-only pool** (`mode=ro` / `query_only=ON`) scales concurrently with CPU core count. All connection-level PRAGMAs (`foreign_keys = ON`, `busy_timeout = 5000`, `synchronous = FULL`, `journal_mode = WAL`) must be executed and verified on **every newly opened connection** via a connection initialization hook. Every write transaction opens explicitly with `BEGIN IMMEDIATE`; **all SQL inside the transaction body must execute exclusively through that `sql.Tx` handle, and calling any method on the writer pool `*sql.DB` while an uncommitted `sql.Tx` is active is strictly prohibited** (otherwise `MaxOpenConns(1)` guarantees permanent self-deadlock).
- **Global lock acquisition ordering and short write transaction red line**:
  - Whenever an operation involves multiple in-memory locks and a database write transaction, locks must be acquired strictly in the following one-way order, with no reverse re-entry:
    `1. (user_id, request_id) idempotency gate lock` → `2. per-task lock task_lock[task_id] / per-user file namespace lock user_fs_lock[user_id]` → `3. short scheduler in-memory resource ledger lock` → `4. SQLite single-writer transaction (BEGIN IMMEDIATE)`.
  - **No unbounded or slow operation may ever run while holding `(3)` or `(4)`**: including recursive traversal and hard-linking of large directories (`psf`/`svdb`), snapshot copying of running `parent` inputs, archive unpacking, child-process `SIGTERM -> SIGKILL` stop waits, or batch recursive directory deletion. All such work must either be staged prior to the write transaction or executed asynchronously afterward.
- **PostgreSQL migration compatibility constraints**:
  - All tables declare explicit strict column types, primary keys, and foreign keys without relying on SQLite dynamic type affinity or implicit `ROWID`.
  - Timestamps uniformly use fixed-width zero-padded UTC RFC 3339 strings (`YYYY-MM-DDTHH:MM:SS.ffffffZ`, whose lexicographical order strictly matches chronological order); JSON columns store standard UTF-8 JSON text (mapping to `JSONB` in PostgreSQL).

### 3.2 Core Table Schemas, Constraints, and Indexes

#### (1) `server_meta` (Instance Metadata and Runtime Heartbeat)

| Column | Type | Constraints / Description |
|---|---|---|
| `meta_key` | `TEXT` | `PRIMARY KEY`. Core keys: `instance_id` (UUIDv4 generated on first startup), `schema_version`, `storage_price_per_gb_min`, `storage_price_updated_at`, `last_heartbeat_at` (UTC liveness heartbeat refreshed periodically by the server, used as the metering cutoff watermark upon crash recovery) |
| `meta_value` | `TEXT NOT NULL` | Corresponding key value |

#### (2) `users` (Users and Event/Billing Watermarks)

| Column | Type | Constraints / Description |
|---|---|---|
| `user_id` | `TEXT` | `PRIMARY KEY` (internal immutable ID, e.g., `usr_01...`) |
| `username` | `TEXT NOT NULL` | `UNIQUE`, corresponding to `user` returned by `GET /v1/info` |
| `disabled` | `INTEGER NOT NULL` | `0` active, `1` disabled (when disabled, all requests return `401 unauthorized`) |
| `credit_balance`, `credit_settled_at` | `REAL`, `TEXT` nullable | Posted compute credit balance and last whole-period refill boundary; initialized to the user's effective cap after startup recovery when budgets are first enabled |
| `credit_cap`, `credit_refill_amount`, `credit_refill_period_s` | `REAL`, `REAL`, `INTEGER` nullable | Per-user overrides for refill cap, fixed refill amount, and refill period in seconds; `NULL` inherits node defaults |
| `max_cpu`, `max_memory_mb` | `INTEGER NULL` | Per-user aggregate concurrent reservation cap across all modes (`NULL` inherits node default, `0` unlimited). Lowering limits never kills running tasks; queued tasks exceeding the lowered cap remain queued and are skipped until limits allow them to resume FIFO |
| `quota_bytes` | `BIGINT NULL` | Per-user storage quota; falls back to global `limits.storage_bytes` when `NULL` |
| `event_last_seq` | `BIGINT NOT NULL` | Default `0`. Highest allocated event sequence number for this user; strictly monotonic and never decreases |
| `event_min_seq` | `BIGINT NOT NULL` | Default `1`. Lower bound of currently retained event sequence numbers (equal to `max_purged_seq + 1`), enabling O(1) `gap` detection |
| `storage_settled_at` | `TEXT NOT NULL` | UTC timestamp of the last settled storage cost integration segment |
| `created_at` | `TEXT NOT NULL` | Creation timestamp |

#### (3) `api_keys` and Runtime `task_tokens` (Authentication Credentials)

- **`api_keys` (long-lived API Keys, hash-only storage)**:
  - `key_id TEXT PRIMARY KEY`, `user_id TEXT NOT NULL REFERENCES users(user_id)`, `key_prefix TEXT NOT NULL` (first 8 characters for operational identification), `key_sha256 TEXT NOT NULL UNIQUE`, `description TEXT`, `created_at TEXT NOT NULL`, `revoked_at TEXT NULL`.
  - Index: `idx_api_keys_user (user_id)`.
- **`task_tokens` (temporary `SEANCER_TOKEN` for server-side user programs)**:
  - `token_sha256 TEXT PRIMARY KEY`, `task_id TEXT NOT NULL UNIQUE REFERENCES tasks(task_id)`, `user_id TEXT NOT NULL REFERENCES users(user_id)`, `created_at TEXT NOT NULL`.
  - Scope is permanently marked `is_task_token = true` (prohibiting `POST /v1/purge`); the corresponding row is physically deleted immediately when the task enters a terminal state, and preserved across live restart adoption.

#### (4) `quotes` (Price Quotes)

| Column | Type | Constraints / Description |
|---|---|---|
| `quote_id` | `TEXT` | `PRIMARY KEY` (e.g., `quo_01...`) |
| `user_id` | `TEXT NOT NULL` | `REFERENCES users(user_id)` |
| `kind` | `TEXT NOT NULL` | Task kind name |
| `kind_version` | `TEXT NULL` | Kind version; `NULL` when the server declares no version for that kind |
| `mode` | `TEXT NOT NULL` | `'call' \| 'batch' \| 'service'` |
| `cpu` / `memory_mb` / `max_runtime_s` | `INTEGER NOT NULL` | Bound resource triple |
| `max_tasks` | `INTEGER NOT NULL` | Maximum task invocations allowed (`>= 1`) |
| `used_tasks` | `INTEGER NOT NULL` | Consumed invocations, default `0`, `CHECK (used_tasks >= 0 AND used_tasks <= max_tasks)` |
| `price_unit` | `TEXT NOT NULL` | Currency/accounting unit (e.g., `CNY`) |
| `compute_per_min` | `DOUBLE PRECISION NOT NULL` | Compute unit price per minute |
| `created_at` / `expires_at` | `TEXT NOT NULL` | Creation and expiration UTC timestamps |

- Index: `idx_quotes_user_expires (user_id, expires_at)`.

#### (5) `idempotency_records` (24-Hour Idempotency and Tombstone Records)

| Column | Type | Constraints / Description |
|---|---|---|
| `user_id` | `TEXT NOT NULL` | First column of composite primary key |
| `request_id` | `TEXT NOT NULL` | Second column of composite primary key, `PRIMARY KEY (user_id, request_id)` |
| `endpoint` | `TEXT NOT NULL` | `'tasks'` (single submission) or `'tasks_batch'` (batch submission) |
| `is_deleted` | `INTEGER NOT NULL` | Default `0`; set to `1` (tombstone state) when the associated single task or **any** subtask in the batch is deleted via `DELETE` or `POST /v1/purge` |
| `payload_sha256` | `TEXT NULL` | SHA-256 of the RFC 8785 canonical JSON request payload; may be set to `NULL` once tombstoned (`is_deleted = 1`) to free storage |
| `task_map_json` | `TEXT NOT NULL` | Stores `{"_": "tsk_..."}` for single submissions or `{"lvs": "tsk_...", "pex": "tsk_..."}` for batch submissions (retains original task IDs in tombstone state for `409 idempotency_deleted` error details) |
| `recorded_at` | `TEXT NOT NULL` | Timestamp of first accepted write; idempotency validity window is strictly `now < recorded_at + 24h` |
| `expires_at` | `TEXT NOT NULL` | `recorded_at + 24h` |

- Index: `idx_idempotency_expires (expires_at)`.

#### (6) `tasks` (Primary Task Table) and `task_deps` (`after` Dependency Edges)

| Column | Type | Constraints / Description |
|---|---|---|
| `task_id` | `TEXT` | `PRIMARY KEY` (e.g., `tsk_01...`, monotonic ULID) |
| `task_seq` | `BIGINT NOT NULL` | `UNIQUE`, globally monotonic increasing sequence number guaranteeing deterministic ordering for tasks created in the same millisecond during `GET /v1/tasks` reverse listing and `before=<id>` cursor pagination |
| `user_id` | `TEXT NOT NULL` | `REFERENCES users(user_id)` |
| `version` | `INTEGER NOT NULL` | Starts at `1`; **increments by `+1` exclusively on external protocol `state` transitions** |
| `kind` | `TEXT NOT NULL` | Task kind name |
| `kind_version` | `TEXT NULL` | Server's actual `version` for that kind at admission time; `NULL` if undeclared |
| `mode` | `TEXT NOT NULL` | `'call' \| 'batch' \| 'service'` |
| `state` | `TEXT NOT NULL` | Five external protocol states: `'queued' \| 'running' \| 'succeeded' \| 'failed' \| 'canceled'` |
| `dispatch_state` | `TEXT NOT NULL` | **Internal only** (never exposed externally): `'none'` (not in dispatch), `'dispatching'` (in dispatch critical section), `'dispatched'` (execution handle registered); reset to `'none'` upon entering a terminal state |
| `dispatch_id` | `TEXT NULL` | **Internal only**: unique identifier for the current dispatch attempt (`dsp_<ulid>`), used for launch wrapper identity verification and crash double-run prevention |
| `unsatisfied_deps` | `INTEGER NOT NULL` | Default `0`; number of `after` upstream tasks that have not yet `succeeded` (`0` indicates dependencies are satisfied and schedulable) |
| `message` | `TEXT NULL` | Short status message (e.g., `"Waiting for tsk_..."`, simulation progress) |
| `dir` | `TEXT NOT NULL` | `<kind>/<task_id>/` |
| `log` | `TEXT NULL` | Relative path of the primary log; `NULL` before produced |
| `inputs_json` | `TEXT NOT NULL` | Normalized inputs JSON object after `@<name>` rewriting (`"{}"` when omitted) |
| `params_json` | `TEXT NULL` | Parameters JSON (`NULL` when omitted) |
| `cpu` / `memory_mb` / `max_runtime_s` | `INTEGER NOT NULL` | Requested positive integer resources |
| `after_json` | `TEXT NOT NULL` | JSON array of task IDs after `@<name>` rewriting |
| `labels_json` | `TEXT NOT NULL` | Key-value JSON object after merging inherited `parent` labels (`"{}"` when omitted) |
| `parent_task_id` | `TEXT NULL` | `REFERENCES tasks(task_id)` (parent task ID; foreign references must be cleared or purged in topological order before physically deleting historical rows) |
| `quote_id` | `TEXT NOT NULL` | `REFERENCES quotes(quote_id)` (quote ID used) |
| `quote_snapshot_json` | `TEXT NOT NULL` | **Compact quote snapshot** JSON containing only `id`, `expires_at`, `max_tasks`, and `price` (protocol §4.4) |
| `quote_refunded` | `INTEGER NOT NULL` | Default `0`; set to `1` after refunding quote count on unstarted cancellation or `upstream_failed`, preventing double refunds |
| `created_at` | `TEXT NOT NULL` | Creation timestamp |
| `started_at` | `TEXT NULL` | Timestamp of **first** entry into `running` (retained and never cleared after transparent requeue back to `queued`) |
| `last_resumed_at` | `TEXT NULL` | Start timestamp of the most recent entry into `running` (`NULL` when not `running`) |
| `ended_at` | `TEXT NULL` | Terminal state timestamp; `NULL` when non-terminal |
| `acc_queued_s` / `acc_run_s` | `DOUBLE PRECISION NOT NULL` | Finalized queued seconds and cumulative run seconds (rounded to `queued_s` / `run_s` on external output) |
| `cost` | `DOUBLE PRECISION NOT NULL` | Cumulative compute cost |
| `cpu_s` / `peak_memory_mb` | `DOUBLE PRECISION / INTEGER NULL` | Actual CPU seconds and peak memory |
| `visible_output_bytes` | `BIGINT NOT NULL` | Total bytes of still-visible files in the task directory |
| `result_json` | `TEXT NULL` | Terminal result JSON object (`verdict`, `summary`, `outputs`, `error`, `receipt`); `NULL` when non-terminal |
| `backend_ref` | `TEXT NULL` | Execution backend job handle (local `<pid>:<pgid>:<start_ticks>` or LSF/Slurm Job ID) |
| `is_deleted` | `INTEGER NOT NULL` | Default `0`; set to `1` upon logical deletion via `DELETE /v1/tasks/{id}` or `POST /v1/purge` |

- Key indexes on `tasks`:
  - `idx_tasks_user_list (user_id, is_deleted, task_seq DESC)` (backs `GET /v1/tasks` filtering and pagination);
  - `idx_tasks_user_active (user_id, state) WHERE is_deleted = 0` (backs `max_active_tasks`, `service.max_per_user`, and live `GET /v1/usage` stats);
  - `idx_tasks_sched (state, unsatisfied_deps, dispatch_state, task_seq ASC) WHERE is_deleted = 0` (allows the scheduler to select only ready `batch` tasks matching `state = 'queued' AND unsatisfied_deps = 0 AND dispatch_state = 'none'`);
  - `idx_tasks_parent (parent_task_id) WHERE is_deleted = 0` (backs parent-child cascade cancellation);
  - `idx_tasks_call_gc (mode, ended_at) WHERE mode = 'call'` (backs `call` task expiration cleanup).
- **`task_deps` table**:
  - `task_id TEXT NOT NULL REFERENCES tasks(task_id)`, `after_task_id TEXT NOT NULL REFERENCES tasks(task_id)`, `satisfied INTEGER NOT NULL DEFAULT 0`;
  - `PRIMARY KEY (task_id, after_task_id)`, reverse index `idx_task_deps_upstream (after_task_id, satisfied)`.

#### (7) `pinned_blobs`, `data_files`, `pinned_inputs`, and `pinned_input_blobs` (Unified File and Input Pinning Tables)

- **`pinned_blobs` (underlying physical file / snapshot reference-count table)**:
  - `blob_id TEXT PRIMARY KEY`, `user_id TEXT NOT NULL REFERENCES users(user_id)`, `fs_inode_key TEXT NULL` (`<dev>:<ino>` identifier of the active underlying file; the row is removed or set to `NULL` once all underlying physical files are unlinked, preventing unique-key collisions when the OS recycles inode numbers), `size_bytes BIGINT NOT NULL`, `sha256 TEXT NULL`, `visible_refs INTEGER NOT NULL` (`0` or `1`, indicating whether visible in `data/` or an undeleted task directory; permanently `0` for independent snapshots of running `parent` inputs), `active_pin_count INTEGER NOT NULL` (total active pin references across non-terminal tasks, `>= 0`).
  - Partial unique index `idx_blobs_user_inode ON pinned_blobs(user_id, fs_inode_key) WHERE fs_inode_key IS NOT NULL`; orphan-pin accounting index `idx_blobs_orphan ON pinned_blobs(user_id) WHERE visible_refs = 0 AND active_pin_count > 0`.
- **`data_files` (visible files under `data/`)**:
  - `user_id TEXT NOT NULL REFERENCES users(user_id)`, `name TEXT NOT NULL`, `blob_id TEXT NOT NULL REFERENCES pinned_blobs(blob_id)`, `size_bytes BIGINT NOT NULL`, `sha256 TEXT NOT NULL`, `modified_at TEXT NOT NULL`;
  - `PRIMARY KEY (user_id, name)` (naturally supports `GET /v1/files?after=` pagination in lexicographical `name` order).
- **`pinned_inputs` (primary table for task input declarations and pin state)**:
  - `task_id TEXT NOT NULL REFERENCES tasks(task_id)`, `input_key TEXT NOT NULL`, `source_kind TEXT NOT NULL` (`'data' | 'task_succeeded' | 'task_parent' | 'task_after'`), `source_task_id TEXT NULL`, `source_path TEXT NOT NULL`, `entry_relpath TEXT NULL`, `is_archive INTEGER NOT NULL`, `pin_state TEXT NOT NULL` (`'pinned' | 'deferred' | 'missing' | 'released'`), `pinned_relpath TEXT NULL` (root-relative path under `_internal/pinned/<task_id>/`);
  - `PRIMARY KEY (task_id, input_key)`, upstream deferred-pin trigger index `idx_pinned_inputs_upstream (source_task_id, pin_state)`.
- **`pinned_input_blobs` (unified association detail table between inputs and underlying physical files)**:
  - **Both regular single-file inputs and directory inputs uniformly record their `pinned_blobs` associations through this table** (`rel_entry` is fixed to empty string `''` for single-file inputs, and the relative path of each regular file within the subdirectory for directory inputs):
  - `task_id TEXT NOT NULL`, `input_key TEXT NOT NULL`, `rel_entry TEXT NOT NULL`, `blob_id TEXT NOT NULL REFERENCES pinned_blobs(blob_id)`;
  - `PRIMARY KEY (task_id, input_key, rel_entry)`, `FOREIGN KEY (task_id, input_key) REFERENCES pinned_inputs(task_id, input_key)`, reverse index `idx_pinned_input_blobs_blob (blob_id)`. When releasing inputs upon task completion, scanning this table by `(task_id)` accurately decrements `pinned_blobs.active_pin_count` for all referenced blobs and transitions `pin_state` to `'released'`.

#### (8) `task_events` (Event Log Table)

| Column | Type | Constraints / Description |
|---|---|---|
| `user_id` | `TEXT NOT NULL` | `REFERENCES users(user_id)`, first column of composite primary key |
| `seq` | `BIGINT NOT NULL` | Second column of composite primary key (assigned from `users.event_last_seq + 1`), `PRIMARY KEY (user_id, seq)` |
| `time` | `TEXT NOT NULL` | Event UTC timestamp |
| `task_id` | `TEXT NULL` | Associated task ID (optional for custom events; no cascading foreign key so purging old tasks does not erase historical events) |
| `type` | `TEXT NOT NULL` | `'task.state'` or `'x.<custom_name>'` |
| `data_json` | `TEXT NOT NULL` | Event payload JSON (custom events ≤ 64 KiB) |

- Indexes: `idx_events_user_task_seq (user_id, task_id, seq)`, `idx_events_time (time)`.

#### (9) `storage_ledger` and `compute_ledger` (Segmented Cost Accounting Ledgers)

- **`storage_ledger` (segmented storage integration ledger)**:
  - `segment_id INTEGER PRIMARY KEY AUTOINCREMENT`, `user_id TEXT NOT NULL`, `start_at TEXT NOT NULL`, `end_at TEXT NOT NULL`, `used_bytes BIGINT NOT NULL`, `rate_per_gb_min DOUBLE PRECISION NOT NULL`, `cost DOUBLE PRECISION NOT NULL`;
  - Index: `idx_storage_ledger_user_time (user_id, end_at, start_at)`.
- **`compute_ledger` (retained compute cost ledger keyed by actual execution intervals)**:
  - `segment_id INTEGER PRIMARY KEY AUTOINCREMENT`, `task_id TEXT NOT NULL`, `user_id TEXT NOT NULL`, `seg_start_at TEXT NOT NULL`, `seg_end_at TEXT NOT NULL` (updated with heartbeats while running; sealed accurately upon transparent requeue pause or terminal transition), `run_s DOUBLE PRECISION NOT NULL`, `compute_per_min DOUBLE PRECISION NOT NULL`, `cost DOUBLE PRECISION NOT NULL`;
  - Indexes: `idx_compute_ledger_user_time (user_id, seg_end_at, seg_start_at)`, `idx_compute_ledger_task (task_id, seg_start_at)`.
  - **Design rationale**: (1) Retained independently of `tasks` lifecycle without a foreign key so `GET /v1/usage` preserves incurred compute costs even after `DELETE /v1/tasks/{id}` or `POST /v1/purge`; (2) when a task undergoes a transparent requeue (`running -> queued -> running`), each entry into `running` opens a distinct execution segment so prorating across a `?since=` boundary never misattributes intermediate queued pause time to compute cost.

#### (10) `pending_fs_ops` (Filesystem Mutation Crash-Recovery Log Table)

| Column | Type | Constraints / Description |
|---|---|---|
| `op_id` | `TEXT` | `PRIMARY KEY` (monotonic ULID, replayed in generation order) |
| `user_id` | `TEXT NOT NULL` | Owning user ID |
| `op_type` | `TEXT NOT NULL` | `'put_replace' \| 'delete_file' \| 'delete_task_dir' \| 'clear_task_outputs' \| 'commit_pin_stage'` |
| `payload_json` | `TEXT NOT NULL` | Staging path, backup hard-link path, target path, expected inode, and `blob_id` reclamation list required for idempotent replay |
| `created_at` | `TEXT NOT NULL` | Timestamp atomically committed alongside the corresponding business write transaction |

### 3.3 Critical Atomic Transaction Boundaries and Concurrency Control

#### Transaction 1: Serial Evaluation per `(user_id, request_id)`, RFC 8785 Digest Boundaries, and Concurrent `call` Replay

1. **In-process serial gating and highest-priority evaluation**: For `POST /v1/tasks` and `POST /v1/tasks/batch` carrying `request_id`, first acquire the sharded `(user_id, request_id)` gate lock (ahead of any slot reservation, quote, active task limit, quota, or input existence check; protocol §4.7) and query `idempotency_records`:
   - If a record exists but `now >= expires_at` (`recorded_at + 24h` has elapsed), delete the expired record in the subsequent admission write transaction and treat the request as brand new.
   - If a record exists and `now < expires_at`:
     1. **Tombstone takes absolute precedence**: Whenever `is_deleted == 1`, regardless of target endpoint or payload equality, immediately release the gate lock and return `409 conflict` (`error.reason = "idempotency_deleted"`, with `message` noting that the original task was deleted within the 24-hour idempotency window and including the original task ID(s) from `task_map_json`), **without comparing payloads and without ever creating a new task**.
     2. **Endpoint and RFC 8785 canonical payload digest check**: When `is_deleted == 0`, check both `record.endpoint == current_endpoint` and `record.payload_sha256 == current_payload_sha256`—**whether the endpoint differs or the payload differs, uniformly return `409 conflict` (`error.reason = "idempotency_payload_mismatch"`)**.
        - **RFC 8785 (JCS) canonicalization and numeric precision red line**: Deserializing request JSON must enforce **strict duplicate-key rejection** (duplicate keys within the same JSON object immediately return `400 bad_request`), preserve original explicit fields without injecting default values, and sort object keys by **UTF-16 code unit order**. Numbers are parsed from raw lexical tokens, rejecting `NaN`/`Infinity`, and **any integer part or significant digits outside the exact lossless IEEE 754 double-precision range (e.g., large integers with magnitude `> 2^53 - 1` or overly long decimals that cannot be round-tripped exactly) immediately return `400 bad_request`** (instructing callers to pass large integers or high-precision literals as strings, preventing distinct `params` from rounding via `float64` into the same digest and causing false idempotency hits).
     3. **Non-blocking replay on match**:
        - `batch`, `service`, or `POST /v1/tasks/batch`: read the latest task object(s), release the gate lock, and return `201`;
        - Synchronous `call` mode: if the original `call` task is already terminal, release the gate lock and immediately return `200` with the terminal object; if the original `call` task is still `running`, **first register an in-process completion subscription for `task_id` → immediately release the DB connection and `(user_id, request_id)` gate lock → re-check once via the read-only pool whether the task just entered a terminal state (if so, unsubscribe and return directly) → block on the completion notification and upon wakeup read and return `200` with the terminal task object** (never blocking while holding locks and never missing the terminal broadcast).
2. **No idempotency record on rejection**: If a new request that missed idempotency returns `4xx`, `503 busy`, or `507 storage_full` at any preflight, slot reservation, or admission transaction step, it must roll back and release any reserved in-memory slots **without writing to `idempotency_records`** (protocol §6).

#### Transaction 2: Out-of-Transaction Staging and Single-Transaction Admission for `POST /v1/tasks` and `POST /v1/tasks/batch`

For batch submissions, any error attributable to a specific subtask must populate `error.task = "<subtask_name>"`, while batch-level errors omit `error.task` (protocol §4.7, §6):

1. **Phase A: Synchronous out-of-transaction preflight, input staging, and immediate slot reservation**:
   - **Structure, mode, and `after` checks**: Request body ≤ 1 MiB; reject unknown non-`x-` top-level fields and duplicate keys. **Non-`batch` modes (`call` and `service`) must not include an `after` field (providing it immediately returns `400 bad_request`, protocol §4.1)**. Batch submissions additionally check: `tasks` is non-empty; subtask count `N <= limits.max_batch_submit` (exceeding returns batch-level `422 unsupported`); subtask names are non-empty, contain no `/`, and do not start with `@`; subtasks must not contain `request_id`, and `mode` must be omitted or `"batch"` (`400 bad_request`).
   - **ID pre-allocation, DAG topology, and reference resolution**: Pre-allocate monotonic `task_id` (`tsk_<ULID>`) and `task_seq`; resolve `@<name>` and topologically sort to detect cycles (cycles return batch-level `400 bad_request`); verify `parent` is not `@<name>` and does not overlap with `after` (`400 bad_request`); verify any in-batch upstream referenced via `@<name>/<path>` is **directly listed in that subtask's original `after`** (`400 bad_request`), rewriting it to `<upstream_kind>/<upstream_id>/<path>` (without rewriting `params`).
   - **Capabilities, `kind_version`, and parameter checks**: Verify `mode` and positive integer `resources` do not exceed `limits.<mode>` (`422 unsupported`); verify `kind` exists; **only when the request explicitly provides `kind_version`**, verify the server declares an exact matching `version` for that kind (mismatch or undeclared returns `422 unsupported`; when omitted in the request, do not reject on this basis, and record the server's actual `version` or `null` in `task.kind_version`); invoke adapter `Validate` to check `params` and input key names (`400 bad_request` or `422 unsupported`).
   - **Out-of-transaction input staging (`_internal/tmp/pin_<stage_id>/`)**:
     - For inputs from `data/` and external `succeeded` task directories: traverse the file or subdirectory (e.g., `psf/`, `svdb/`) outside the write transaction, record source `(blob_id / dev:ino, size_bytes)` manifests, and build hard-link trees under `_internal/tmp/pin_<stage_id>/<task_id>/<input_key>`;
     - For inputs from a still-running `parent` task directory: **never use hard links**; create an independent immutable snapshot outside the write transaction per §4.2 (reflink or full copy with before/after metadata consistency check; if concurrent modification by the parent program is detected, clean up the staging directory and return **`409 conflict`**);
     - For in-batch `@<name>/<path>` and non-terminal external `after` inputs: validate only that the relative path has no `..` traversal, and mark as `deferred`.
   - **Immediate slot reservation**: For `call` or `service`, atomically reserve `(cpu, memory_mb)` (and `service.max_per_user`) in the in-memory ledger; if insufficient, clean up the staging directory and return `503 busy`.

2. **Phase B: `BEGIN IMMEDIATE` short write transaction atomic checks and FK-ordered persistence**:
   - Re-verify `(user_id, request_id)` was not concurrently inserted;
   - Re-verify external `after` tasks belong to the current user and are not deleted (otherwise `400 bad_request`), and if already `failed`/`canceled` return `409 conflict` (`error.reason = "upstream_terminal"`); re-verify `parent` belongs to the current user and is still `queued`/`running` (`400 bad_request`), merging inherited parent labels;
   - Re-verify all `data/` and external `succeeded` task input sources staged in Phase A remain undeleted in the database with unchanged `blob_id`/`inode` (if concurrently deleted, return `400 bad_request`);
   - Re-verify `active_cnt + N <= limits.max_active_tasks` (exceeding returns `503 busy`); re-verify current `used_bytes < effective_quota_bytes` and, including total bytes `snapshot_bytes` of any newly created independent `parent` snapshots, `used_bytes + snapshot_bytes <= effective_quota_bytes` (exceeding returns `507 storage_full`; if `snapshot_bytes > 0`, first seal `storage_ledger` at the old `used_bytes`);
   - Aggregate by `quote_id` to validate ownership, expiration, and three-way agreement on `(kind, mode, resources)` and `kind_version`, atomically deducting `used_tasks + :dk <= max_tasks` (failure returns `409 quote_invalid`); insert an equivalent quote (`used_tasks = 1`) for tasks omitting `quote`;
   - **Write strictly in SQLite immediate foreign-key dependency order**:
     `1) quotes (equivalent quotes)` → `2) tasks` → `3) task_deps` → `4) pinned_blobs (new snapshots or incrementing active_pin_count)` → `5) pinned_inputs` → `6) pinned_input_blobs` → `7) idempotency_records` → `8) pending_fs_ops('commit_pin_stage')` → **`COMMIT`**.
   - **Phase C: Post-commit placement and rollback cleanup**: After `COMMIT` succeeds, atomically `rename` `_internal/tmp/pin_<stage_id>/<task_id>` to `_internal/pinned/<task_id>`, delete that `pending_fs_ops` row, and wake the scheduler. If any step in Phase B fails and rolls back, immediately release reserved in-memory slots and remove `_internal/tmp/pin_<stage_id>/` outside the transaction, guaranteeing **0 tasks created, 0 residual quotes, and 0 orphan files**.

#### Transaction 3: Conditional Cancel `cancel?if_version=` and Conditional Delete `DELETE?if_version=`

Acquire per-task lock `task_lock[task_id]` beforehand (and coordinate `user_fs_lock[user_id]` in lock order when deleting a task or clearing outputs):

- **Version check takes absolute precedence** (protocol §4.7): Query the current user's non-deleted task (missing returns `404 not_found`). If `?if_version=<n>` is provided (non-positive integer returns `400 bad_request`), **check `task.version == n` first**. If unequal, perform no further action (even ahead of `DELETE`'s terminal-state check) and immediately return `409 conflict` with the latest `"task"` object at top level (`error.reason = "version_mismatch"`):
  ```json
  {
    "error": {"code": "conflict", "reason": "version_mismatch", "message": "Task current version is 2, which does not match if_version=1"},
    "task": {"id": "tsk_…", "version": 2, "state": "running", "…": "…"}
  }
  ```
- **`DELETE /v1/tasks/{id}` (retain directory on disk until commit)**:
  - After version match (or when `?if_version` is omitted), if `task.state IN ('queued', 'running')`, return `409 conflict` (`error.reason = "not_terminal"`).
  - If already terminal: **never move or delete `home/<kind>/<task_id>/` on disk prior to transaction commit**. Inside a short write transaction, first settle `storage_ledger` up to `now` at the old `used_bytes`, mark the task `is_deleted = 1` and `visible_output_bytes = 0`, mark associated unexpired `idempotency_records` as `is_deleted = 1, payload_sha256 = NULL`, update associated `pinned_blobs.visible_refs = 0`, insert a `pending_fs_ops('delete_task_dir', {src: home/<kind>/<task_id>, dst: _internal/trash/del_<op_id>})` entry, and **`COMMIT`**.
  - **After `COMMIT` succeeds**: perform an O(1) `rename` moving the directory into `_internal/trash/del_<op_id>/`, `fsync` the parent directory, delete the `pending_fs_ops` row, hand off to `Janitor` for asynchronous recursive physical removal, and return `200 {"deleted": true}`.
- **`POST /v1/tasks/{id}/cancel` (slow stop outside write tx + final terminal accounting)**:
  - After version match, if the task is already terminal: **no side effects, no error, `version` does not increment**; return `200` with the current terminal object.
  - If the task is `queued` and `dispatch_state == 'none'` (never entered dispatch): inside a short write transaction, set `state = 'canceled'`, `version = version + 1`, `ended_at = now`, refund the quote (`used_tasks - 1, quote_refunded = 1`), release input pins via `pinned_input_blobs`, trigger child/downstream cascades, and return `200`.
  - If the task has entered `running` (or is in `dispatching`/`dispatched` on an external cluster backend):
    1) **Outside any SQLite write transaction** (holding `task_lock[task_id]`), invoke `Backend.Cancel` to stop the process group or withdraw the cluster job and await confirmation (if an external cluster backend cannot confirm whether execution started, return `500 internal` directly; see §5.3). After process exit, perform a **final output byte scan** on the task directory outside the transaction (see §4.4).
    2) Open a short write transaction: first seal `storage_ledger` at the old `used_bytes`, write the final `visible_output_bytes`, seal the active `compute_ledger` segment, update `state = 'canceled'`, `version = version + 1`, `dispatch_state = 'none'`, `ended_at = now` (refunding the quote only when an external cluster explicitly confirms it never started with `started_at IS NULL`; never refund if it ever started), release input references via `pinned_input_blobs`, write the `task.state` event (except `call`), advance cascades, commit, and return `200` with the updated task object.

#### Transaction 4: Out-of-Transaction Manifest Prep, Terminal Quota Recheck, and Atomic Unlock on Upstream `succeeded`

When upstream task $U$'s process exits normally and prepares to transition to a terminal state, three phases guarantee **neither blocking the single-writer connection nor exposing a window where $U$ is externally `succeeded` while downstream inputs are not yet pinned**:

1. **Phase A (out-of-transaction final scan and hard-link staging)**: $U$'s child process has fully exited while $U$ is still non-terminal in the database (external APIs cannot `DELETE` its files, so the directory is quiescent). Outside the write transaction, perform a full scan of `home/<U.dir>/` to compute exact final `visible_output_bytes`; simultaneously query `pinned_inputs WHERE source_task_id = :U AND pin_state = 'deferred'` via the read-only pool, pre-build hard-link trees for existing source paths under `_internal/tmp/defer_<op_id>/<downstream_id>/<input_key>`, and collect underlying `(dev:ino, size_bytes)` manifests.
2. **Phase B (`BEGIN IMMEDIATE` short write transaction final settlement and publication)**:
   - First settle `[storage_settled_at, now)` into `storage_ledger` at the pre-change `used_bytes`, then update $U$'s `visible_output_bytes` to the Phase A measured value and seal the `compute_ledger` execution segment.
   - **Terminal quota hard check (covering `<2s` short tasks)**: If the user's updated live `used_bytes > effective_quota_bytes`, **do not mark $U$ as `succeeded`**; instead override directly to `state = 'failed'` (`error = {"code": "limit_exceeded", "message": "Task output exceeded user storage quota", "retryable": false}`), release $U$'s own input references, trigger Transaction 5's `parent`/`after` failure cascades, and discard the Phase A staged hard-link directory after the transaction!
   - If quota is not exceeded: batch-insert `pinned_blobs` and `pinned_input_blobs` for downstream deferred inputs whose tasks are still `queued` (setting `pin_state = 'pinned'` if source exists, or `'missing'` if absent), release $U$'s own `pinned_input_blobs`, update $U$ to `state = 'succeeded'`, `version = version + 1`, `dispatch_state = 'none'`, `ended_at = now`, `result_json`, write $U$'s `task.state` event (except `call`), batch-mark `task_deps` as `satisfied = 1` and decrement downstream `unsatisfied_deps` (**checking only `U.state == 'succeeded'`, never `U.result.verdict`**), insert `pending_fs_ops('commit_pin_stage')`, and **`COMMIT`**.
3. **Phase C (post-transaction placement)**: Atomically `rename` each downstream directory under `_internal/tmp/defer_<op_id>/` to `_internal/pinned/<downstream_id>/...`, delete the `pending_fs_ops` row, and wake the scheduler.

#### Transaction 5: Failure/Cancellation Cascades (`upstream_failed` and `parent` Child Cancellation)

- **`after` downstream `upstream_failed` cascade**: Whenever any task enters `failed` or `canceled`, traverse `task_deps` breadth-first to collect all non-terminal (`queued` and `dispatch_state == 'none'`) direct or indirect downstream dependents. Within the same short write transaction, transition each to `state = 'failed'`, `version = version + 1`, `ended_at = now`, `result = {"verdict": "none", "summary": null, "outputs": {}, "error": {"code": "upstream_failed", "message": "Upstream dependency task tsk_… did not succeed", "retryable": false}}`, release pinned inputs via `pinned_input_blobs`, and write `task.state` events. **For every downstream task with `started_at IS NULL` and `quote_refunded == 0`, atomically refund 1 quote count** (protocol §2.3, §4.7).
- **`parent` child task level-by-level cascade cancellation**:
  - When a parent task enters `failed` (including program crash, or `batch`/`call` failing with `limit_exceeded` due to resource/runtime/storage quota exhaustion) or `canceled`, traverse the `parent_task_id` tree level by level to find all non-terminal descendant tasks: `queued` undispatched children are immediately withdrawn (`canceled`, quote refunded) in the current write transaction along with their `after` downstream cascades; `running` (or dispatching) children have `Backend.Cancel` force-kills triggered in parallel outside the write transaction, followed by final output scans and a short write transaction persisting `canceled` (no quote refund) and their downstream `upstream_failed` cascades.
  - **`service` normal expiration does not cascade**: When a `service` task reaches `max_runtime_s`, stop the process and run the final output scan outside the write transaction (when storage quota is not exceeded), then transition it to `state = 'succeeded'` (`version + 1`, `message = "Reached runtime limit"`), **without triggering** child cascade cancellation (protocol §4.3, §4.4).

#### Transaction 6: `POST /v1/purge` Batch Cleanup

1. **Temporary token hard block**: If the request credential originates from `task_tokens` (`SEANCER_TOKEN`), reject immediately with `401 unauthorized` (protocol §1.3, §4.8, §6).
2. **Strict parameter validation (closing the empty `labels: {}` guard edge case)**: The request body must explicitly provide both boolean `cancel` and array `delete` (elements restricted to `"outputs"`, `"tasks"`, `"data"`); omitting either returns `400 bad_request`. **Whenever the `labels` field is present in the request JSON (and non-`null`, including an empty object `{}`), `delete` must not contain `"data"`, otherwise immediately return `400 bad_request`** (protocol §4.10, preventing an empty object from bypassing the safeguard and wiping `data/`).
3. **Phase 1: Cancel first (slow stops outside write tx, cascades apply normally)**:
   - If `cancel == true`, identify all non-terminal (`queued`/`running`, including `service`) tasks owned by the current user whose labels contain all requested `labels` key-value pairs (matching all when `labels` is omitted or `{}`), along with descendants affected by parent-child cascades. Execute `Backend.Cancel` stops and final output scans outside the write transaction for any `running`/dispatching tasks, then commit `canceled` and `after` downstream `upstream_failed` in a short write transaction, accurately counting the total number of tasks transitioned to `canceled` as `canceled_tasks`.
4. **Phase 2: Logical deletion and `pending_fs_ops` logging (no disk moves before commit; independent `labels` matching)**:
   - Acquire `user_fs_lock[user_id]` and start a `BEGIN IMMEDIATE` short write transaction: first seal `storage_ledger` up to `now` at the pre-change `used_bytes`.
   - Select all tasks owned by the current user that are **already terminal**, `is_deleted == 0`, and whose **own `labels` independently match the requested `labels`** (**when non-empty `labels` is specified, child tasks that terminated due to Phase 1 parent-child cascade cancellation but overrode the parent's labels and thus do not match the requested `labels` are excluded from the deletion set, retaining their records and outputs**, protocol §4.10):
     - If `delete` includes `"tasks"`: sum matching tasks' `visible_output_bytes` into `deleted_bytes`, count `deleted_tasks`, set `is_deleted = 1, visible_output_bytes = 0`, mark associated unexpired idempotency records `is_deleted = 1, payload_sha256 = NULL`, update associated `pinned_blobs.visible_refs = 0`, and write `pending_fs_ops('delete_task_dir', ...)`.
     - If `delete` includes `"outputs"` but not `"tasks"`: sum matching tasks' `visible_output_bytes` into `deleted_bytes` (`deleted_tasks = 0`), retain task rows while resetting `visible_output_bytes = 0`, update `pinned_blobs.visible_refs = 0`, and write `pending_fs_ops('clear_task_outputs', ...)`.
   - If `delete` includes `"data"` (guaranteed that the request omitted `labels`): sum all `data_files.size_bytes` into `deleted_bytes`, clear `data_files`, set corresponding `pinned_blobs.visible_refs = 0`, and write `pending_fs_ops('delete_file', ...)` entries.
   - **`COMMIT` the transaction**.
5. **Phase 3: Post-commit fast rename and immediate return**: Under `user_fs_lock[user_id]`, execute the committed `pending_fs_ops` with O(1) `rename` into `_internal/trash/` (recreating empty task directories in place for `clear_task_outputs`), `fsync` parent directories, delete completed `pending_fs_ops` rows, release the user file lock, and immediately return `200 {"canceled_tasks", "deleted_tasks", "deleted_bytes"}`. Background `Janitor` performs recursive physical `unlink` asynchronously.

---

## 4. File Storage, Input Pinning, Shared Unpacking, and Quota Accounting

### 4.1 Disk Directory Layout and Path Mapping

Each user has an isolated directory subtree under the server's data root, **physically separating user-visible file space (`home/`) from server-internal management directories (`_internal/`)**:

```text
<data_root>/
├── instance_id                              # Read-only backup copy matching server_meta.instance_id
├── db/
│   └── seancer.sqlite3                      # Primary SQLite DB and -wal / -shm (synchronous = FULL)
└── users/
    └── <user_id>/
        ├── home/                            # User-visible file space (read-only mount source for SEANCER_HOME)
        │   ├── data/                        # Flat storage for uploaded files: home/data/<name>
        │   └── <kind>/
        │       └── <task_id>/               # Task working directory and outputs: home/<kind>/<task_id>/...
        └── _internal/                       # Server-internal directory, never exposed as a whole to task sandboxes or APIs
            ├── tmp/                         # Uncommitted staging area for streaming uploads, input pin staging, and atomic unpacking
            ├── stage/                       # Backup hard-link area for previous files before overwrite commit (paired with pending_fs_ops)
            ├── runs/                        # Local backend process startup identity registry (<dispatch_id>.json)
            ├── pinned/
            │   └── <task_id>/               # Committed pinned input tree for this task (hard links or independent snapshots)
            ├── unpacked/
            │   └── <archive_sha256>/        # Per-user read-only shared unpack cache directory
            └── trash/                       # Directories/files confirmed deleted in DB, awaiting background physical unlink
```

- **Unambiguous API-to-disk path mapping**:
  - `PUT /v1/files/{name}` mandates that `{name}` contains no `/` (protocol §3) and always maps to `home/data/<name>`.
  - Task kind names `kind` must match `^[a-z0-9][a-z0-9._-]{0,63}$` and **cannot be named `"data"`**; therefore task directory paths `<kind>/<task_id>/...` always contain `/`.
  - In `GET /v1/files/{path}` and `DELETE /v1/files/{path}`: if `{path}` contains no `/`, resolve to `home/data/<path>`; if `{path}` contains `/`, resolve to `home/<path>` (verifying that the leading `<kind>/<task_id>` belongs to the current user and is not logically deleted).
  - Inside a server-side user program's read-only `SEANCER_HOME` view, `data/` sits alongside each `<kind>/<task_id>/`: task outputs are accessed via `$SEANCER_HOME/<kind>/<task_id>/<relpath>`, and uploaded data via `$SEANCER_HOME/data/<name>`.
- **File listing, range download, and deletion endpoint specifics**:
  - `GET /v1/files` (querying `data_files`, always including `sha256`) and `GET /v1/files?dir=<dir>` (recursively scanning the specified task directory or subdirectory, with entry `path` formatted as `<kind>/<task_id>/<relpath>`, without requiring `sha256` computation for large output files) uniformly return up to `1000` entries per page in ascending lexicographical `path` order, supporting `?after=<last_path>` pagination.
  - `GET /v1/files/{path}` permits downloading regular files only (requesting a directory returns `400 bad_request`; nonexistent or another user's path returns `404 not_found`), with full HTTP `Range` support (including suffix ranges `bytes=-N` for tailing logs, returning `206 Partial Content`).
  - When `DELETE /v1/files/{path}` targets files inside a task directory whose owning task is still `queued` or `running`, it returns `409 conflict` (`error.reason = "not_terminal"`). Deletions likewise follow the `pending_fs_ops` crash-consistency protocol—committing DB intent and ledger settlement first, then executing `rename` into `_internal/trash/` (when `{path}` ends with `/` targeting a terminal task directory itself `<kind>/<task_id>/`, `clear_task_outputs` retains the empty directory and task record)—and return `200 {"deleted": true}`.

### 4.2 Crash-Consistent Atomic Uploads and Independent Snapshot Semantics for Running `parent`

#### (1) Crash-Consistent Commit Flow for `PUT /v1/files/{name}`

1. **Name sanitization**: Reject empty strings, names containing `/` or `\`, `.`, `..`, control characters, or lengths exceeding 255 bytes (`400 bad_request`).
2. **Out-of-transaction streaming write to temporary file**: Create `up_<op_id>.part` under `users/<user_id>/_internal/tmp/`, streaming the request body while computing `sha256` and enforcing live cutoffs:
   - `written > limits.max_upload_bytes` → abort, remove `.part`, return `422 unsupported`;
   - Estimated usage exceeds user's effective quota → abort, remove `.part`, return `507 storage_full`.
   Once the stream completes, `chmod 0444` on `.part` and `fsync` both the file and `_internal/tmp/`.
3. **Two-phase metadata commit preserving the old file**: Acquire `user_fs_lock[user_id]`:
   - If `home/data/<name>` already exists, first create a protective backup hard link at `_internal/stage/bak_<op_id>` and `fsync` (**leaving `home/data/<name>` untouched until SQLite commits**).
   - Start a `BEGIN IMMEDIATE` short write transaction: re-verify exact quota (when `old_blob.active_pin_count == 0`, net delta is `new_size - old_size`; when `old_blob.active_pin_count > 0`, the old file transitions to orphan-pinned state without freeing space, so net delta is `+new_size`; if quota is exceeded, roll back, remove `.part` and `bak_<op_id>`, and return `507 storage_full`), seal `storage_ledger` at old `used_bytes`, update `pinned_blobs` and `data_files`, write `pending_fs_ops(op_id, 'put_replace', {tmp, target, bak, old_blob_id})`, and **`COMMIT`**.
   - **After `COMMIT` succeeds**: perform POSIX atomic `rename(up_<op_id>.part, home/data/<name>)`, `fsync` the `home/data/` directory, unlink backup link `bak_<op_id>` (if `old_blob` has no active pins, the kernel immediately reclaims the old data blocks and the old `pinned_blobs` row is removed in DB), delete the `pending_fs_ops` row, and release `user_fs_lock[user_id]`. Return `201` if no prior record existed, or `200` on overwrite.
   - **Crash self-healing guarantee**: On a crash before `COMMIT`, `home/data/<name>` is completely intact and no `pending_fs_ops` record exists, so startup recovery simply discards leftover `.part` and `bak_*`. On a crash after `COMMIT` but before `rename` completes, startup recovery idempotently completes `rename` and removes `bak_*` from `pending_fs_ops`, keeping database and disk 100% consistent.

#### (2) Hard Links for Immutable Sources vs. Independent Immutable Snapshots for Running `parent` Inputs

The server strictly distinguishes pinning mechanisms according to source mutability:

- **Immutable sources (`data/` files and files/subdirectories in terminal `succeeded` task directories)**:
  - No user process is running in the source directory, and server overwrites/deletes only replace directory entries via `rename`/`unlink` without ever modifying an existing inode in place; therefore building hard-link trees outside the transaction provides zero-copy immutability.
- **Mutable sources (files or subdirectories inside a still-running `parent` task directory)**:
  - **Why hard links + `chmod 0444` are insufficient**: A running parent process may still hold an open writable file descriptor to that inode, or under the same OS UID in `basic` mode may `chmod` it back to writable and overwrite it in place (`O_TRUNC`); hard links cannot block mutation.
  - **Mandatory independent physical snapshot**: Every input originating from a running `parent` directory must be materialized outside the admission transaction under `_internal/tmp/pin_<stage_id>/` as an **independent read-only physical snapshot** completely decoupled from the parent task's original inode (files `0444`, directories `0555`, residing outside `home/` and unreachable by the parent process):
    1. **Single-file `parent` input**: First attempt filesystem copy-on-write cloning (`ioctl(FICLONE)`, achieving zero physical block copy with write-time divergence isolation on XFS/Btrfs). Where unsupported, fall back to a full streaming copy: `stat` the source beforehand to record `(ino, size, mtime_ns)`, stream-copy while computing `sha256` and calling `fsync`, then `stat` the source again afterward and verify `(ino, size, mtime_ns)` and actual copied bytes match identically. If source metadata changed or the file vanished during copy, conclude that the parent program is concurrently writing, clean up the staged snapshot, and reject the submission with **`409 conflict`** (instructing the parent program to flush/close or publish the file via atomic `rename` before submitting child tasks).
    2. **Directory `parent` input consistency boundary**: When passing an entire subdirectory to a child task, **the parent program must finish all writes and keep that subdirectory quiescent before calling the submission API (recommended: write into a temporary subdirectory, `fsync`, then atomically `rename` to the target directory name before submitting)**. The server snapshot flow first recursively scans the source subdirectory to build pre-manifest `M1` (recording each relative path's type, `ino`, `size`, and `mtime_ns`; escaping symlinks or special device files immediately return `400 bad_request`), executes `FICLONE` or full copy (computing `sha256`) per file, and immediately runs a second scan to produce post-manifest `M2`. The snapshot is accepted as stable only when **`M1 == M2` and every file's actual copied byte count equals `M1.size`**; otherwise clean up the staging directory and return **`409 conflict`**.
  - **Storage quota and billing for independent snapshots**: A `parent` independent snapshot is a new underlying storage object distinct from the original file in the parent directory. Inside the admission transaction, it is inserted into `pinned_blobs` as a new row with `visible_refs = 0, active_pin_count = k` (`k` being the number of subtasks in this submission referencing that snapshot, with `fs_inode_key` recording the snapshot file's own `<dev>:<ino>`) and linked in `pinned_input_blobs`. Consequently, its size is **counted in full as `orphan_pinned_bytes` toward the user's `used_bytes` storage quota and storage billing**. Once all child tasks referencing that snapshot reach terminal states, `active_pin_count` drops to zero, the snapshot file is physically deleted from `_internal/pinned/`, and quota/billing cease immediately.

### 4.3 Archive Unpacking Security and Per-User Shared Cache

When a task input file has extension `.tar`, `.tar.gz`, `.tgz`, or `.zip`, the server unpacks it during pre-launch preparation (`PrepareWorkspace`, outside any write transaction) keyed by the pinned archive's underlying `sha256` into `users/<user_id>/_internal/unpacked/<archive_sha256>/`:

- **Shared within user, isolated across users**: The unpack cache lives strictly inside the owning user's `_internal/unpacked/`. Multiple tasks of the same user referencing the same `sha256` archive coordinate via Singleflight to unpack once and share a single read-only directory; file trees are never shared across users.
- **Unpacking security hard lines** (violating any rule immediately aborts, removes the temporary unpack directory, and terminates the task as `failed` with `error.code = "invalid_input"`, `retryable = false`; protocol §4.1):
  1. **Path traversal blocking**: Reject any entry with an absolute path starting with `/`, `\`, or a drive prefix, as well as any entry containing `..` segments prior to normalization. After joining onto the temporary unpack root, every entry's lexical and physical path prefix must lie strictly inside that root.
  2. **Dangerous file type and escaping link blocking**: Reject character devices, block devices, FIFOs, and sockets; reject hard links and symlinks targeting outside the unpack root (for relative symlinks inside the archive, iteratively resolving `realpath` must still remain strictly inside the unpack root; if a requested `entry` path does not exist after unpacking or escapes the unpack root via symlinks, likewise fail with `invalid_input`).
  3. **Decompression bomb protection**: During streaming extraction, enforce per-archive maximum total unpacked bytes (`max_unpack_bytes`, default `20 GiB`), maximum file/directory entries (`max_unpack_files`, default `100,000`), and maximum directory nesting depth (default `64`); exceeding any limit aborts immediately with `invalid_input`.
- **Read-only lockdown and quota exemption**: After unpacking into `_internal/tmp/unpack_<ulid>/`, recursively set all files to `0444` and directories to `0555`, `fsync`, atomically `rename` to `_internal/unpacked/<archive_sha256>/`, and increment the in-memory active-task reference count for that cache directory. **Unpacked copies do not count toward the user's `used_bytes` storage quota and incur no storage cost** (protocol §4.1, §4.2).
- Specifying `{"file": "…", "entry": "…"}` on a non-archive file is rejected immediately during submission preflight with `400 bad_request`.

### 4.4 Logical Deletion, Physical Reclamation, and Terminal/Runtime Quota Accounting

The user's storage footprint maintained by the server satisfies the following exact identity at all times (protocol §2.4, §4.2, §4.10):

$$\text{used\_bytes} = \text{data\_bytes} + \text{tasks\_bytes} + \text{orphan\_pinned\_bytes}, \quad \text{orphan\_pinned\_bytes} \ge 0$$

- `data_bytes`: Sum of `size_bytes` across all currently visible files in `data_files`.
- `tasks_bytes`: Sum of `visible_output_bytes` across all non-deleted task directories in `tasks`.
- `orphan_pinned_bytes`: Sum of `size_bytes` for rows in `pinned_blobs` satisfying `visible_refs == 0 AND active_pin_count > 0` (covering old files overwritten or logically deleted via `DELETE` / `POST /v1/purge` that remain pinned by active tasks, plus independent snapshots of running `parent` inputs; multiple active tasks referencing the same `blob_id` are counted only once).
- **Definition of `purge.deleted_bytes`**: Fixed as the **total bytes of visible files logically deleted by this request from the user's visible space (`data/` and matching task directories)**. The subset with `active_pin_count == 0` is deducted immediately from `used_bytes` and stops accruing charges; the subset with `active_pin_count > 0` transfers from `data_bytes`/`tasks_bytes` into `orphan_pinned_bytes` and is deducted from `used_bytes` and physically removed only when the last referencing non-terminal task reaches a terminal state and releases its pin.
- **Dual safeguard: runtime periodic sweep + mandatory final terminal scan**:
  1. **Runtime periodic sweep**: A background storage inspector scans working directories of users with `running` tasks every `2s` (deduplicated by `(dev, ino)`). Before refreshing `visible_output_bytes`, it **first seals `storage_ledger` at the old `used_bytes`**. As soon as a user's live `used_bytes > effective_quota_bytes`, the offending running task(s) are terminated and marked `failed` (`code: "limit_exceeded"`, `retryable: false`).
  2. **Mandatory final settlement on every terminal state (eliminating the `<2s` short-task blind spot)**: For every task (including millisecond-scale `call` or short `batch` tasks, canceled tasks, and failed tasks), after the child process exits and before committing the terminal write transaction, **a complete final byte scan of its task directory must run outside the write transaction**: first seal the previous `storage_ledger` segment, then write the exact final `visible_output_bytes` and run the quota hard check (even a task that exited with code `0` is overridden to `limit_exceeded` failure if its final output pushes `used_bytes > effective_quota_bytes`), and finally release its own `pinned_input_blobs`. This ensures short tasks never slip past quota checks and never distort subsequent `DELETE` or `purge.deleted_bytes` figures.

---

## 5. Scheduler and Execution Backend (`Backend`) Abstraction

### 5.1 Unified `Backend` Interface Contract

The scheduler drives underlying execution environments through a unified `Backend` abstraction, decoupling the protocol state machine from host processes or cluster commands:

| Operation | Input | Output / Semantics |
|---|---|---|
| `TryAcquireImmediate(mode, user_id, resources)` | `call` or `service` request specification | Atomically checks and reserves in-memory capacity for immediate launch; returns `Busy` with no side effects if unavailable |
| `Start(dispatch_id, exec_spec)` | Unique `dispatch_id`, task ID, working directory, per-task mapped read-only input list, command & args, allowlisted env vars, resource caps | Starts the controlled wrapper or submits a cluster job, completing `dispatch_id` startup registration before user code actually runs, and returns `backend_ref` |
| `Poll / WatchEvents()` | Active tasks' `(dispatch_id, backend_ref)` | Continuously reports lifecycle events: `Started(started_at)`, `Requeued()` (only when transparent resume is supported), `Exited(exit_code, signal, oom_killed, usage)`, `BackendLost(err)` |
| `Cancel(task_id, dispatch_id, backend_ref, condition)` | `condition`: `Unconditional` or `OnlyIfUnstarted` (used for `?if_version=` withdrawal of queued tasks) | Executes outside SQLite write transactions and returns one of three outcomes: (1) `WithdrawnUnstarted` (confirmed withdrawn before any user code ran); (2) `StoppedAfterStart(started_at, usage)` (had already started prior to or at withdrawal and was stopped); (3) `Uncertain(err)` (backend unreachable, cannot determine whether execution began) |
| `VerifyIdentity(dispatch_id, backend_ref)` | Handle pending verification during restart recovery | Confirms whether the underlying process (`pid` + kernel process start clock ticks) or cluster job still corresponds to this `dispatch_id`, preventing wrong kills or state mismatches from PID reuse |
| `SampleUsage(dispatch_id, backend_ref)` | Running handle | Returns current snapshot of `cpu_s` and cumulative process-group physical resident memory RSS / `peak_memory_mb` |
| `Cleanup(dispatch_id, backend_ref)` | Terminated handle | Ensures all remaining child processes in the group are reaped and removes `_internal/runs/<dispatch_id>.json` and temporary cgroups |

### 5.2 MVP Local Process Backend (`LocalBackend`)

1. **Resource capacity model**:
   - Configuration declares total schedulable host capacity `(total_cpu, total_memory_mb)`, while memory tracks currently allocated totals `(alloc_cpu, alloc_memory_mb)`.
   - `start_now` snapshot in `POST /v1/quotes`: returns `true` when the user's non-terminal task count `< limits.max_active_tasks` (and for `service`, running `service` count `< limits.service.max_per_user`), free `(cpu, memory_mb)` can fit the request, and (for `batch`) no earlier ready queued task is currently waiting for resources; otherwise returns `false`.
2. **`call` and `service` immediate lane**: Bypasses the wait queue; invokes `TryAcquireImmediate` during Step 4 admission reservation to deduct capacity and check `service.max_per_user`, returning `503 busy` if insufficient.
3. **`batch` local fair queue and two-phase race-free dispatch**:
   - Scans only ready tasks satisfying `state == 'queued' AND unsatisfied_deps == 0 AND dispatch_state == 'none'`, dequeuing via "per-user Round-Robin + per-user FIFO by `task_seq`".
   - **Per-task lock serializing dispatch and conditional cancel (`cancel?if_version=1`)**: Both scheduler dispatch of task $T$ and API `cancel` handling for $T$ must hold `task_lock[T]`:
     - If `cancel?if_version=1` acquires `task_lock[T]` first: `dispatch_state == 'none'`, proving no process was ever spawned; a short transaction transitions the task to `canceled` (`version = 2, started_at = null`), refunds the quote, and returns `200`.
     - If the scheduler acquires `task_lock[T]` first: a short transaction sets `dispatch_state = 'dispatching', dispatch_id = 'dsp_...'` → unpacks outside the transaction and spawns the local launch wrapper child process → the wrapper starts in its own session (`setsid()`) with process group and resource limits, atomically writes and `fsync`s `{dispatch_id, task_id, pid, pgid, proc_start_ticks}` to `_internal/runs/<dispatch_id>.json`, and then blocks on an anonymous readiness pipe `ready_pipe` (with `O_CLOEXEC`) **without executing `execve` yet** → the server commits a short write transaction advancing the task to `state = 'running', version = 2, started_at = now, dispatch_state = 'dispatched', backend_ref = '<pid>:<pgid>:<proc_start_ticks>'` → the server writes a go-ahead byte to `ready_pipe` releasing the wrapper, which persists `released: true`, spawns and supervises the target program, and finally releases `task_lock[T]`.
     - Any `cancel?if_version=1` acquiring `task_lock[T]` immediately afterward observes `version == 2 != 1` and deterministically returns `409 conflict` (`reason: "version_mismatch"`) with the latest task object. If the server crashes before committing the `running` transaction, `ready_pipe` closes with the parent and yields 0-byte EOF, causing the wrapper child to self-terminate immediately without ever running user code!
4. **Linux platform isolation, exact `rlimit` semantics, and runtime/memory enforcement**:
   - Platform-specific syscalls (`Setsid`, `setrlimit`, `/proc` sampling, Mount Namespace) are isolated in `*_linux.go` files. All `rlimit` settings are **applied solely to the child process inside the launch wrapper right before `execve`**, never altering the `seancerd` daemon's own limits.
   - **Critical `RLIMIT_CPU` vs. `RLIMIT_AS` engineering boundary**:
     - `RLIMIT_CPU` caps cumulative user+kernel CPU seconds (set to `cpu * max_runtime_s + grace margin`), while wall-clock timeout `max_runtime_s` is monitored independently via the server's monotonic clock.
     - **`RLIMIT_AS` caps virtual address space rather than physical resident memory (RSS)**: The Go runtime (e.g., the built-in `echo` child process) and many modern tools map and reserve hundreds of MiB to several GiB of virtual address space metadata during startup even when actual physical RSS is only a few MiB. **Therefore, under the `basic` profile, `RLIMIT_AS` must never be set equal to a small `memory_mb` (such as `128 MiB`) for Go child processes and similar runtimes.** Under `basic`, `RLIMIT_AS` serves only as a loose runaway safety ceiling (or at least `max(4 GiB, 4 * memory_mb)` for known native tools), while a server monitor goroutine samples `/proc/<pid>/statm` across all child processes in the process group at high frequency (every `500ms–1s`) to track `peak_memory_mb` and actively kill the group if physical RSS exceeds `memory_mb`. **True kernel-enforced physical memory hard caps (`memory.max` + `memory.swap.max = 0`, synchronously enforced by the kernel OOM killer) are provided by `cgroups v2` under the enhanced `cgroup_bwrap` profile.**
   - **Distinguishing termination and timeouts**:
     - When a `batch` or `call` task exceeds `run_s > max_runtime_s`, triggers a cgroup OOM, or exceeds physical process-group RSS `> memory_mb`: send `SIGTERM` to `-pgid` outside the write transaction, escalate to `SIGKILL` after the grace period (default `5s`), reap the process, run the final directory scan, mark `failed` (`code: "limit_exceeded"`, `retryable: false`), and cascade-cancel children.
     - When a `service` task reaches cumulative `run_s >= max_runtime_s`: likewise stop the process group with `SIGTERM -> SIGKILL` and run the final directory scan; if storage quota is not exceeded, the task completes normally as **`succeeded`** (`message: "Reached runtime limit"`) and **does not cancel** its non-terminal child tasks (protocol §4.3, §4.4; however, if a `service` is terminated for exceeding `memory_mb` or exhausting storage quota, it still fails with `limit_exceeded` and cascade-cancels child tasks).

### 5.3 Future External Cluster Backend (LSF / Slurm) Integration Contract

1. **Two-phase persistent dispatch and `bsub`/`sbatch` decoupling**:
   - The HTTP admission transaction writes only `state = 'queued', dispatch_state = 'none'` and returns `201`.
   - The background dispatcher first persists `dispatch_state = 'dispatching', dispatch_id = 'dsp_<ulid>'` in a short transaction, then invokes `bsub`/`sbatch` outside the write transaction (embedding `dispatch_id` in the job name or environment tag, and having the cluster job wrapper script write and `fsync` the compute node hostname and actual start timestamp to shared storage `_internal/runs/<dispatch_id>.json` before running the user command). Upon obtaining the Job ID, it writes back `backend_ref` and `dispatch_state = 'dispatched'` (external `state` stays `'queued'` while pending in the cluster, and advances to `'running'`, `version + 1` once execution starts).
2. **Withdrawal races and honest status reporting (never falsifying `started_at: null`)**:
   - Upon receiving `POST /v1/tasks/{id}/cancel?if_version=<n>`, acquire `task_lock[id]` (if `bsub`/`sbatch` is in flight, wait for that external command to return or time out):
     - If `dispatch_state == 'none'`: withdraw directly in a short transaction to `canceled` (`started_at = null`), refund the quote, and return `200`.
     - If already `dispatching` or `dispatched`: invoke `bkill`/`scancel` outside the write transaction and cross-verify via cluster accounting (`bjobs -l`/`sacct`) AND shared storage `_internal/runs/<dispatch_id>.json`:
       1. Clearly confirmed withdrawn in `PEND`/`PENDING` without ever running the launch wrapper: update `state = 'canceled', dispatch_state = 'none', started_at = null`, refund the quote, and return `200`.
       2. Verification shows execution actually began prior to or at withdrawal (an actual start timestamp exists): the server **must honestly record the non-null `started_at` and incurred `run_s`/`cost`** and must never refund the quote (if state had already transitioned to `running` making `version != n`, return `409 version_mismatch` with the latest task object; otherwise return the canceled task object with non-null `started_at`), so the client remains on the original server and does not resubmit elsewhere (protocol §4.7, client §4.3).
       3. **`bsub` timed out with uncertain outcome during `dispatching`, cluster master is unreachable, or compute node is unreachable so the server cannot confirm whether execution started**: **strictly prohibit** re-dispatching and **strictly prohibit** returning `200` with `started_at: null`; if verification cannot complete within the request timeout budget, return **`500 internal`** directly (on receiving `500`, the client keeps tracking the original task and refrains from rerouting).
3. **Transparent requeue vs. non-recoverable preemption**: Only genuinely transparent, side-effect-free process freeze/resume may transition `running -> queued` (`version + 1`, sealing the previous `compute_ledger` segment while preserving the first `started_at`; on resume `version + 1` and open a new `compute_ledger` segment). Preemption kills or node crashes must always transition to `failed` (`code: "system_error"`, `retryable: true`).
4. **Minimal EDA license constraint hook**: `licenses` declared in a kind manifest are mapped by the cluster backend to LSF `rusage` / Slurm `-L` requests. Tasks with `mode == 'service'` are strictly forbidden from running kinds with license dependencies and have all `*_LICENSE_FILE` environment variables stripped (protocol §4.8).

---

## 6. Task Kind Adapter (`Kind`) Contract

### 6.1 Kind Manifest Declaration and Isolation Admission Gate

Each task kind consists of a structured manifest and an execution adapter, loaded and validated against security admission rules at server startup:

| Field | Externally Visible | Required | Description |
|---|---|---|---|
| `kind` | Yes | Yes | Kind identifier matching `^[a-z0-9][a-z0-9._-]{0,63}$` and not equal to `"data"` |
| `version` | Yes | No | Kind contract version string (e.g., `"1"`). Kinds intended to be interchangeable across servers should declare this explicitly; when undeclared, `GET /v1/kinds*` omits the field and admitted tasks permanently record `task.kind_version` as `null` (protocol §2.2, §4.4) |
| `title` | Yes | Yes | One-line summary |
| `description` | Yes | Yes | Detailed usage instructions for agents and users: input conventions, parameter semantics, and common error guidance |
| `modes` | Yes | Yes | Non-empty list of supported modes (subset of `["call", "batch", "service"]`, within the server's `info.limits` capabilities) |
| `default_resources` | Yes | No | Recommended default resources `{"cpu", "memory_mb", "max_runtime_s"}` |
| `inputs` / `outputs` | Yes | No | `{name: description}` mappings |
| `params` | Yes | No | Standard JSON Schema object recommended (allowing client `mcp.expose_kinds` to generate dedicated MCP tool parameter schemas directly; client §7), or plain text description |
| `examples` | Yes | No | List of directly submittable examples `[{title, task}]`; may be omitted in the `GET /v1/kinds` summary list and returned in full by `GET /v1/kinds/{kind}` |
| `required_resources` | Internal only | No | Required `info.resources` entries (e.g., requiring a specific `pdk` or `runtime` configured on this host) |
| `grant_task_token` | Internal only | No | Boolean, default `false`; when `true` for kinds executing arbitrary user programs (such as `py.run`), injects `SEANCER_TOKEN`/`SEANCER_URL`/`SEANCER_HOME` |
| `requires_sandbox` | Internal only | No | Boolean (automatically forced to `true` when `grant_task_token == true`). **Kinds with `requires_sandbox == true` require the server to run under `isolation = "cgroup_bwrap"` having passed startup kernel-isolation self-checks; under `basic` mode or when the host lacks Namespace / read-only mount support, the server forbids registering that kind (refusing to start if explicitly enabled in config)** |
| `licenses` | Internal only | No | Required EDA license feature list (when non-empty, automatically disallows `service` mode) |
| `catalog_exec` / `catalog_watch_env` | Internal only | No | Optional read-only command (e.g. `["python3", "./run.py", "--catalog"]`) and watched env var pointing to a site JSON file. Cached per kind by `(exists, mtime, size)`, refreshed in parallel on `GET /v1/kinds`, bounded to 2s and 256 KiB canonical JSON object, omitting `catalog` on errors |
| `live_task_read` | Internal only | No | Optional controlled read-only live-directory injection (`param`, `allowed_kinds`, `subpath`, optional `fallback_subpath`, `env`). Incompatible with `py.run` and `grant_task_token`. Re-verified at admission, commit, and launch (same user, not deleted, allowed kind, `running` or `succeeded`, directory-only no-symlink check), injecting `<env>` and `<env>_STATE` |

### 6.2 Lifecycle Hooks

1. **`Validate(mode, params, input_keys, host_resources)`** (shared across `POST /v1/quotes` and `POST /v1/tasks*`):
   - Strictly distinguishes two rejection semantics (protocol §2.3, §6): malformed `params` structure/types, missing required fields, or unknown `inputs` keys return **`400 bad_request`**; syntactically valid requests asking for an uninstalled PDK or unsupported tool option on this host return **`422 unsupported`**. Quoting does not check on-disk input file existence, and quote pricing is independent of `params`.
2. **`PrepareWorkspace(ctx)`** (executed outside write transactions, before child process launch):
   - **Minimal per-task input exposure**: The adapter receives only the **current task's own** pinned input path mapping—in the `cgroup_bwrap` enhanced sandbox, only this task's `_internal/pinned/<this_task_id>/<input_key>` or each referenced `_internal/unpacked/<sha256>/` is bind-mounted read-only at a dedicated in-sandbox input mount point (e.g., `/run/seancer/inputs/<input_key>`). **The `_internal/` directory as a whole is never mounted or exposed to any task.**
   - Writes lightweight launch config (e.g., `args.json`) into the writable task directory `home/<kind>/<task_id>/` without duplicating large inputs (avoiding double quota consumption), and returns the primary log relative path `log` to persist on the task object.
   - **Mode-specific handling of preparation failures**:
     - **`batch` mode** (currently `state = 'queued', version = 1`): if a deferred upstream output has `pin_state == 'missing'`, archive unpacking triggers `invalid_input`, or a host I/O error triggers `system_error`, since the task never entered `running`, transition directly via a short transaction from `queued` to `failed` (`version = 2`, `started_at = null`, `dispatch_state = 'none'`, `ended_at = now`; `invalid_input` does not refund the quote; write a `queued -> failed` `task.state` event).
     - **`call` and `service` modes**: synchronous preflight checks for input existence and invalid `entry` on non-archives already completed before admission persistence (failures directly return HTTP `400`/`422` **without creating a task or writing an idempotency record**). Once persisted through admission, the task starts at `state = 'running', version = 1, started_at != null`; any subsequent archive unpack violation (`invalid_input`) or environment setup error (`system_error`) in `PrepareWorkspace` **must transition as `running -> failed`** (`version = 2`, retaining the recorded non-null `started_at`, setting `ended_at = now`, releasing reserved slots and input pins; `service` emits a `running -> failed` event, while `call` emits no event and returns `200` with that terminal `failed` task object).
3. **`BuildCommand(ctx)`**: Returns the executable path, argument array, working directory (`home/<kind>/<task_id>/`), and allowlisted environment variables (strictly forbidding passthrough of sensitive host environment variables).
4. **`ExtractProgress(log_chunk)`** (optional during execution): Extracts concise progress from the primary log tail to update `tasks.message` (≤ 256 characters, control characters stripped), **without incrementing `tasks.version` and without emitting a `task.state` event** (protocol §4.4).
5. **`FinalizeResult(ctx, exit_info)`** (executed after process exit and final directory byte scan): Constructs the `result` object (`verdict` is forced to `"none"` on `failed`/`canceled`; `summary` is validated to serialize to **≤ 64 KiB** of UTF-8 JSON, turning into `run_failed` if exceeded; every item in `outputs` is verified to reside within this task's directory with no escaping symlinks; failures must populate `error = {"code", "message", "retryable"}`).

### 6.3 Built-In Mandatory Task Kind `echo` Implementation Specification

Protocol §7.1 mandates that every server ship with the built-in `echo` kind **fully supporting all three modes** (with no config option to trim modes; at startup the server verifies that `limits.call`, `limits.batch`, and `limits.service` are all enabled):

- **Fixed manifest declaration**:
  - `kind`: `"echo"`, `version`: `"1"`, `modes`: `["call", "batch", "service"]` (all three modes unconditionally);
  - `default_resources`: `{"cpu": 1, "memory_mb": 128, "max_runtime_s": 60}`;
  - `grant_task_token`: `false`, `requires_sandbox`: `false`, with no external tool or license dependencies.
- **Parameters and behavioral contract**:

  | `params` Field | Type & Default | Execution Behavior |
  |---|---|---|
  | `sleep_s` | Number `>= 0`, default `0` | Simulates runtime duration (seconds). Creates primary log `<dir>/echo.log`, writes startup and heartbeat lines, updates `message`, and responds immediately to cancel signals. If `sleep_s > resources.max_runtime_s`, naturally exercises backend timeout enforcement: `batch`/`call` fail with `limit_exceeded`, while `service` finishes normally as `succeeded` |
  | `fail` | Object or `null`, default `null` | Shaped as `{"code": "system_error", "message": "Simulated node failure", "retryable": true}` (`code` required string, `retryable` defaults to `false`, `message` optional). When set, transitions the task to `failed` after `sleep_s` elapses and populates `result.error` verbatim |
  | `verdict` | `"pass" \| "fail" \| "none"`, default `"none"` | Written verbatim to `result.verdict` on normal completion without `fail` (invalid enum values return `400 bad_request` in `Validate`) |
  | `summary` | Any JSON, default `null` | Written verbatim to `result.summary` on normal completion without `fail` (serialized size > 64 KiB returns `400 bad_request` in `Validate`) |
  | `write_bytes` | Integer `>= 0` (optional test helper) | Optional: writes the specified number of bytes to `<dir>/payload.bin` and registers it in `result.outputs.payload`, enabling automated testing of output downloads, `Range` reads, `@<name>/<path>` task-chain handoffs, and short-task / runtime quota `limit_exceeded` enforcement |

- When a task carries `inputs`, execution streams each pinned input (or unpacked `entry` file; for directories, aggregated in sorted relative-path order) and records its byte count and full **`sha256` digest** in `result.receipt.inputs_digest`, enabling exact byte-level verification of input pinning, independent snapshots, and archive unpacking without ever exposing host absolute paths.

---

## 7. Security and Execution Boundaries for Server-Side User Programs

Task kinds executing custom user code (such as `py.run`, with `grant_task_token = true` and `requires_sandbox = true` in their manifest) obey one unified security boundary across all three modes (protocol §1.3, §4.8):

### 7.1 `SEANCER_TOKEN` Issuance, Scope, and Immediate Revocation

- **Dynamic issuance**: Generated immediately before spawning the sandboxed child process when entering `running`, using a 256-bit cryptographically random token (e.g., `stk_<base62>`). `task_tokens` stores only its SHA-256 hash bound to `(user_id, task_id)`.
- **Permission scope**:
  - Grants the same file read/write, quoting, single/batch submission, task cancel/delete, and event read/write permissions as the task owner, subject to the user's `limits.max_active_tasks`, `service.max_per_user`, mode resource caps, and `storage_bytes` quota.
  - **Sole hard prohibition: calling `POST /v1/purge` is forbidden** (auth middleware detects credentials from `task_tokens` and immediately rejects with `401 unauthorized`).
- **No forced `parent` injection**: When accepting tasks submitted with `SEANCER_TOKEN`, the server does not automatically inject `parent`; when omitted, they are treated as independent tasks. User programs are encouraged to pass `SEANCER_TASK_ID` explicitly as `parent` to obtain cascade cancellation, label inheritance, and parent-directory snapshot passing (protocol §4.8).
- **Immediate revocation**: The instant this task enters any terminal state or is cleaned up during server restart recovery, the same state-transition transaction deletes its `task_tokens` row; any subsequent request bearing that token unconditionally returns `401 unauthorized`.

### 7.2 `SEANCER_URL` and Loopback Hijacking / SSRF Prevention

- `SEANCER_URL` **must come exclusively from static server configuration** (e.g., `http://127.0.0.1:8080` or a fixed internal cluster gateway address) and **must never** be constructed dynamically from external client `Host`, `X-Forwarded-Host`, or `Forwarded` headers, preventing attackers from tricking user programs into exfiltrating `SEANCER_TOKEN` to external hosts. The server protocol itself exposes no endpoints that fetch arbitrary remote URLs.

### 7.3 Kernel-Level Two-Step Read-Only Mount of `SEANCER_HOME` and Minimal Input Exposure

- **Physical directory separation**: `SEANCER_HOME` maps strictly to the **current task owner's** `users/<user_id>/home/` (containing `data/` and `<kind>/<task_id>/`). Other users' directories, `db/`, and the owner's `_internal/` all reside outside the `home/` subtree.
- **Correct Linux kernel-level read-only bind mounting**:
  - Note that on Linux, passing `MS_BIND | MS_RDONLY` in a single initial `mount(2)` call **does not make the bind mount read-only** (the mount remains read-write)! Therefore, the `cgroup_bwrap` enhanced sandbox must construct an isolated per-task Mount Namespace via one of the following two kernel-verified methods (and the server's startup self-check must actively attempt to create a file inside a read-only mount point and verify `EROFS` before passing):
    1. **`bubblewrap` wrapper**: Mount the owner's `home/` read-only via `--ro-bind <user_home> <sandbox_seancer_home>` (which internally performs the remount), then overlay-bind only **this task's own directory** read-write via `--bind <user_home>/<kind>/<this_task_id> <sandbox_seancer_home>/<kind>/<this_task_id>` and set it as the working directory (`--chdir`), individually `--ro-bind` **each pinned input path referenced by this task** (`_internal/pinned/<this_task_id>/<input_key>` or each referenced `_internal/unpacked/<sha256>`) to `/run/seancer/inputs/<input_key>`, mount a fresh private `/tmp` (`--tmpfs /tmp`) plus minimal read-only system tool/PDK paths, and **never mount `_internal/` as a whole into the sandbox**.
    2. **Native Namespace Helper two-step mount**: Inside an isolated Mount Namespace (`MS_PRIVATE`), strictly execute **two calls** for `SEANCER_HOME` and each per-task pinned input path—first `mount(src, dst, "", MS_BIND | MS_REC, "")`, immediately followed by `mount("", dst, "", MS_REMOUNT | MS_BIND | MS_RDONLY | MS_NOSUID | MS_NODEV, "")` (remounting any submounts read-only individually)—and finally bind-mount only this task's own working directory read-write.
  - Under this mechanism, monitoring programs (e.g., Appendix B.3) can still read live logs and waveforms being flushed by other running tasks of the same user via `$SEANCER_HOME/<kind>/<target_id>/<log>`, while the kernel VFS layer denies any write, delete, or `chmod` against `data/` or any other task directory.

### 7.4 Two-Tier Isolation Positioning and Capability Boundaries (`basic` vs. `cgroup_bwrap`)

| Isolation Dimension | `basic` Profile (Trusted Tasks & Single-Node Tests Only) | `cgroup_bwrap` Profile (Required for Production & Untrusted User Programs) |
|---|---|---|
| **Scope & Admission Red Line** | **Provides no security isolation for multi-user or untrusted code on the same host** (processes share the OS service UID and can theoretically signal each other, access UID-readable paths, or change permissions). **Suitable only for dev/CI functional testing or fully controlled fixed-CLI EDA wrappers; registering arbitrary user-code kinds like `py.run` under this profile is strictly forbidden** | **Mandatory admission profile for multi-user production and enabling `py.run`**. At startup, the server automatically verifies writable `cgroups v2` delegation and working `EROFS` enforcement under `bubblewrap`/two-step read-only mounts; refuses to enable user-program kinds if self-checks fail |
| **Filesystem & Input View** | Dedicated working directory `home/<kind>/<task_id>/`; `_internal/` lies outside `home/`; `data/` and terminal directories are `chmod` read-only (protects against accidental writes by trusted tools only, not a security sandbox) | Isolated Mount/PID/IPC Namespaces (`bubblewrap`): read-only rootfs, private `/tmp`, kernel-enforced read-only `SEANCER_HOME`, and **on-demand read-only mounts of only this task's own pinned inputs** (all of `_internal/` is completely invisible) |
| **CPU / Physical Memory / Runtime** | Independent process group (`setsid`) + monotonic timeout `SIGTERM → SIGKILL`; child wrapper sets `RLIMIT_CPU` and `RLIMIT_NOFILE`; periodic `/proc` sampling of process-group physical RSS kills on exceeding `memory_mb` (`RLIMIT_AS` set only as a loose safety ceiling to avoid breaking Go runtime virtual memory reservations) | Per-task Linux `cgroups v2` sub-cgroup: kernel-enforced physical memory hard limit `memory.max` + `memory.swap.max = 0`, `cpu.max`, with accurate `cpu_s` and peak memory read directly from `cpu.stat` / `memory.peak` |
| **Fork Bomb Protection** | `RLIMIT_NPROC` caps total processes/threads across the service UID | `cgroups v2` `pids.max` enforces an exact **per-task** hard cap on total processes/threads with zero cross-task interference |
| **EDA License & Network** | `service` mode forbids kinds with license dependencies and strips `*_LICENSE_FILE` env vars; relies on host firewall | Combined with Network Namespace (or eBPF/nftables rules): user-program sandboxes may connect only to internal `SEANCER_URL`, blocking arbitrary internet egress, lateral internal scanning, and `service` connections to FlexLM ports |

### 7.5 Deadlock Prevention Reminder for Optimizers / Parent Tasks

When running an iterative optimization driver in `batch` mode (a parent task that submits evaluation child tasks and blocks synchronously waiting for them to finish), the parent task continuously holds one `batch` execution slot and its `(cpu, memory_mb)`:

- **Deadlock risk**: If total schedulable host capacity (or a user's `limits.max_active_tasks`) becomes completely occupied by `batch` parent tasks blocking on child tasks, their submitted child evaluation tasks will remain in `queued` indefinitely until the parents hit `max_runtime_s`, fail with `limit_exceeded`, and cascade-cancel the children.
- **Engineering safeguards**: (1) Guide long-lived coordinating parent tasks in `py.run` documentation to request minimal resources (`cpu: 1, memory_mb: 512`) or use lightweight `service` mode for orchestration; (2) the local scheduler may enforce a configurable cap on the share of total node capacity held by running parent tasks with non-terminal children (e.g., ≤ 50%), preserving execution lanes for leaf tasks and emitting deadlock-warning logs when all slots block.

---

## 8. Quoting and Cost Accounting

### 8.1 Quote Issuance, Equivalent Quotes, and `max_tasks` Lifecycle

- **Pricing function**: `compute_per_min` depends solely on `(kind, mode, resources, projected_load)` and is independent of `params` and `inputs` (protocol §2.3):
  $$\text{compute\_per\_min} = \left(p_{\text{cpu}} \cdot \text{cpu} + p_{\text{mem}} \cdot \frac{\text{memory\_mb}}{1024}\right) \times m_{\text{kind}} \times m_{\text{load}}$$
- **Optional load-based tiers**: Each `[[price.tiers]]` entry defines finite positive `min_load` (unique across entries, sorted ascending on load) and `multiplier`. Quotes pick the highest threshold not exceeding the projected load ratio (default `1x` when below the first threshold or when no tiers are configured; e.g., `< 50%` => `1x`, `>= 50%` => `2x`, `>= 80%` => `4x`). Non-unit multipliers round `compute_per_min` to 6 decimal places; storage pricing is unchanged.
- **Projected load ratio**: Sampled before taking the SQLite writer or reserving the incoming task, taking the maximum across host 5-minute CPU load (`(load5 + added_cpu) / cpu_count`), host memory utilization (`(MemTotal - MemAvailable + added_mem) / MemTotal`), and scheduler CPU/memory reservations (`(used + added) / total`). Missing host metrics are ignored.
- **Explicit quotes, direct submits, and batches**: Explicit `POST /v1/quotes` projects `resources * max_tasks` and returns the applied `price_multiplier` when load tiers are enabled; direct single-task submissions project one task (independent of `implicit_max_tasks`); unquoted subtasks in `POST /v1/tasks/batch` project the full batch sum so all new quotes in that batch share one tier. Already-issued quotes keep their locked rate, and running tasks never reprice mid-run. `GET /v1/info` exposes `price.multiplier` as the zero-addition baseline multiplier.
- **Explicit quotes (`POST /v1/quotes`) vs. equivalent quotes on direct submission**: Explicit quotes are issued with `max_tasks = min(request.count ?? 1, config.quotes.max_tasks_per_quote)`. Direct submissions without `quote` generate a `quotes` row at current prices inside the admission transaction (`used_tasks = 1`). The task object's `quote` field always preserves the compact snapshot `{"id", "expires_at", "max_tasks", "price"}` (protocol §2.3, §4.4).
- **Deduction, rollback, and unstarted refund rules**: Successful admission increments `+k`; admission rollback automatically restores `0`. **Only when a task is confirmed never to have started (`started_at IS NULL` and not in an indeterminate crashed `dispatching` state), ends as `canceled` or `upstream_failed`, and has `quote_refunded == 0`**, is `used_tasks - 1` atomically refunded with `quote_refunded = 1`. Tasks that ever entered `running` (including transparently requeued back to `queued`), crashed indeterminately in the dispatch critical section, or failed at launch with `invalid_input` are never refunded.

### 8.2 Segmented Compute Cost, Storage Cost Integration, and Heartbeat Watermark

- **Compute cost accounted by actual execution intervals**:
  - Each time a task enters (or resumes after transparent requeue into) `running`, it records `last_resumed_at = now` and **opens a new execution interval row in `compute_ledger`** (`seg_start_at = now, seg_end_at = now, run_s = 0, cost = 0`).
  - During execution, a background heartbeat goroutine (every `10s`) updates `server_meta.last_heartbeat_at = now` and advances `seg_end_at`, `run_s`, and `cost` on active execution segments.
  - When a task transparently requeues (`running -> queued`) or enters any terminal state, the active `compute_ledger` segment is sealed at the exact timestamp and its duration is accumulated into `tasks.acc_run_s` (no active `compute_ledger` segment exists during queuing or transparent requeue pauses, so pause periods never accrue compute charges; protocol §4.2, §4.4).
- **Settle-before-mutate account-level storage cost integration**:
  - **Iron rule: Every code path that changes a user's `used_bytes` or changes the global `storage_per_gb_min` rate (including uploads, deletes, terminal final scans, `2s` runtime storage sweeps updating `visible_output_bytes`, `purge`, orphan pinned-blob release, and restart recovery settlement) must first integrate `[users.storage_settled_at, T_event)` at the old `used_bytes` and old rate into a `storage_ledger` segment and advance `storage_settled_at = T_event` BEFORE mutating `used_bytes`**:
    $$\Delta \text{cost}_{\text{storage}} = \text{storage\_per\_gb\_min} \times \frac{\text{old\_used\_bytes}}{1024^3} \times \frac{T_{\text{event}} - \text{storage\_settled\_at}}{60\text{s}}$$
  - A background meter additionally settles non-zero storage users with no space changes every `60s`, bounding the unsettled tail span.

### 8.3 `GET /v1/usage` and `?since=` Query Implementation

- Start timestamp `T_since`: defaults to the start of the current accounting cycle (UTC first day of the calendar month `YYYY-MM-01T00:00:00Z`) when omitted; when `?since=<RFC3339>` is provided, validate format (invalid returns `400 bad_request`; `T_since > now` returns `0` cost).
- `storage` cost: sum all `storage_ledger` segments with `end_at > T_since` (linearly prorating any straddling initial segment with `start_at < T_since < end_at` by time fraction), plus the live unsettled tail over `[max(T_since, storage_settled_at), now)` at current `used_bytes`.
- `compute` cost: sum all **actual execution segments** in `compute_ledger` with `seg_end_at > T_since` (linearly prorating any straddling initial segment with `seg_start_at < T_since < seg_end_at` by time fraction within that segment, plus the unflushed tail from last heartbeat `seg_end_at` to `now` for currently running tasks). Because no `compute_ledger` segment exists during queued pauses, transparently requeued tasks never miscount pause time under any `?since=` query.

---

### 8.4 Per-Node Overdraftable Compute Wallet

Enabled when both `[budget].cap` and `[budget].refill_period_s` are positive (requiring `refill_amount > 0`; minimum configured monetary precision `0.000001`). By default each user tracks an independent refill clock starting full at creation; when optional `refill_anchor` (whole-second RFC3339, e.g., `"2026-01-01T00:00:00+08:00"`) is configured, all users align to whole-period boundaries from that wall-clock anchor (such as daily midnight refill). When budgets are first enabled on an existing database, startup recovery finishes before uninitialized wallets are seeded.

- Reads, admin adjustments, and terminal settlements advance only complete elapsed periods. Automatic refills stop at `cap`; balances already above `cap` (from admin top-ups) advance the period boundary without clawing back excess credit. Reads evaluate lazily without writing, whereas adjustments and terminal settlements persist the updated boundary.
- Available balance equals posted balance (after elapsed refills) minus the live compute cost of all active running segments. Periodic heartbeats update `compute_ledger` only; wallets are debited once per closed segment inside the terminal transaction (or at `last_heartbeat_at` during crash recovery). Storage costs remain tracked independently.
- When available balance is non-positive (`balance <= 0`), new quotes and submissions return `503 busy` (idempotent replays remain allowed) and queued/newly-unblocked `after` tasks pause before dispatch while running tasks continue uninterrupted. Both queue scanning and claim transactions check balance, and the existing 2-second patrol automatically wakes scheduling after periodic refills or out-of-process admin top-ups.

### 8.5 Entry-Gateway Unified Cluster Wallet

Set `[server] cluster_wallet = true` explicitly on both the entry gateway and every managed worker (disabled by default). The entry node configures at least one enabled `[[relays]]` entry and a valid `[budget]` with `[gateway]` disabled; managed workers enable `[gateway]` only and omit all `[budget]` and enabled `[[relays]]` settings. Every node must share the same `price.unit` while compute unit rates may differ per node. Compute charges aggregate by matching `username` (the entry node may also run local tasks), whereas storage quotas, active-task limits, and per-user concurrency caps remain enforced per node.

- The entry node polls each active relay independently every 2 seconds (3-second HTTP timeout) via `POST /v1/_gateway/sync`. On managed workers this internal endpoint requires a dedicated `X-Seancer-Gateway-Key` match, rejects user/task/relay headers, and never follows redirects. Initial handshakes and worker instance replacements import identity and cumulative meters first before installing the gate; forwarded per-request budget headers (`X-Seancer-Gateway-Budget`) refresh individual user baselines immediately without extending the poll TTL.
- On first startup in managed mode, recovery finishes before `cluster_meter` activates (avoiding back-billing of historical tasks). Thereafter every terminal settlement transaction (including crash recovery) increments `cluster_meter.closed_u` in micro-units (`1e-6`). The entry node applies each instance's `closed_u - posted_u` delta and live `running_u` snapshot atomically in `cluster_costs` within a single `WriteTx`: duplicate polls never double-charge, meter regressions reject the entire sample, instance replacements or removed relays retain posted progress while clearing stale `running_u`, and unknown entry usernames are skipped without auto-creating entry accounts.
- Unified available balance includes local running segments plus the latest reported `running_u` across active workers; workers additionally subtract their own local `closed_u + running_u` delta relative to the synced baseline so locally unlocked `after` chains pause immediately upon exhausting credits. Because cross-node sync is asynchronous, concurrent submissions across nodes may temporarily overdraft until synced. Missing sync, >10s staleness, unit mismatches, unknown users, or disabled users pause new compute admission and queued dispatch while running tasks finish and idempotent replays succeed; scheduling resumes automatically once sync recovers.
- Proxied `GET /v1/usage` requests to a healthy managed worker return the worker's local `storage`/`cost`/`tasks` with `budget` populated from the entry's unified wallet, setting `budget.shared = true` and `budget.wallet_id` to the entry gateway's `instance_id` on both entry and workers. Wallet administration (`user credit` / `user budget`) runs only on the entry node (`set` accounts for the latest synced remote `running_u`), and `admin user show` reports `stale_relays` whenever any enabled relay has not synced within 10 seconds.

## 9. Server Restart, Failure Recovery, and Background Cleanup

### Live configuration and maintenance

Run these commands with the service account and its environment. Install the updated unit and run `systemctl daemon-reload` once to enable `ExecReload`.

```sh
seancerd admin check --config /etc/seancer/server.toml
systemctl reload seancerd
journalctl -u seancerd -n 20
```

`check` validates the file and kind manifests and prints JSON with the kind names and resource count. It opens no database, takes no service lock and runs no sandbox probe or catalog command. The service handles SIGHUP asynchronously. Check the journal for acceptance or rejection. On failure it keeps serving the old configuration and registry. Restore the on-disk files too, since admin commands and the next startup read them.

Reload can replace the node name, resources, manifest directories and manifests, limits, retention, quotes, prices and tiers, active budget amounts and period, relay list, gateway key and user creation policy. Backend capacity, kill grace and PID limits are also reloadable. Reservations survive a capacity cut and new work waits for room. Existing quotes keep their rates. Storage settles at the old rate before the new rate takes effect. Changed wallet sources restart their polling, and unchanged sources keep running.

Restart for any other `server` setting, `price.unit`, budget activation or `refill_anchor`, `gateway.enabled`, backend type, isolation, cgroup root or bwrap path, or `kinds.enable_builtin_py_run`. Reload rejects a missing or changed kind version while jobs using it remain queued. After a capacity cut, jobs too large for the node stay queued without blocking smaller jobs.

SIGHUP can rotate inline gateway keys or switch to another variable already in the daemon environment. Restart the service to pick up changed values in a systemd `EnvironmentFile`.

```sh
seancerd admin --config /etc/seancer/server.toml drain on --reason "planned upgrade"
seancerd admin --config /etc/seancer/server.toml status
# Wait for active_tasks=0, upgrade, restart and verify the node.
seancerd admin --config /etc/seancer/server.toml drain off
```

Drain takes effect immediately and survives restarts via `server_meta` keys `draining` and `drain_reason`. Use at most 256 characters without control characters in the public reason. Already accepted jobs continue, including queued jobs. Long-lived services may need explicit cancellation. A draining gateway still forwards requests to workers.

### Restarting with active jobs

The [service template](../deploy/seancerd.service) sets `LimitCORE=0` in `[Service]` so the daemon and newly launched tools inherit a zero core file limit. Check retention separately if the kernel pipes dumps to a host collector. This setting does not affect the [Spectre waveform checks](../adapters/sim.spectre/README.md).

Install `KillMode=process` with `Delegate=yes` and run `systemctl daemon-reload` before a rolling upgrade. This stops only the daemon. Task shims stay in their own sessions and, with cgroup isolation, in sibling task groups. An intentional service stop also leaves tasks running. Use drain and wait for zero active tasks when a full stop is required.

For live restarts with `cgroup_bwrap`, choose one layout in the service template.

- On systemd 254 or newer, set `DelegateSubgroup=daemon` with `Delegate=yes` and leave `backend.cgroup_root` empty. The daemon starts in the leaf and uses its delegated parent for task groups.
- On older systems (including systemd 249 and 252), enable the template's `Slice=seancer.slice` and privileged `ExecStartPre=+` lines and set `backend.cgroup_root = "/sys/fs/cgroup/seancer.slice/tasks"`. Use a dedicated slice for this service only. The pre-start command enables controllers in the sibling task subtree and grants the service account migration rights via the common ancestor's `cgroup.procs`. Keep the service cgroup itself a leaf. Reserve `seancer-*` under the task root for this daemon. Recovery removes abandoned task groups there.

With an empty root and no `DelegateSubgroup`, drain fully before restarting. Live task groups can prevent systemd from starting the new daemon in the service root (status `219/CGROUP`). Drain before changing layouts and run `systemctl daemon-reload` after updating the unit.

Keep the same service account, data root, database, host and isolation settings. Replace the binary atomically. On SIGTERM or SIGINT the daemon closes HTTP, lets launches finish, detaches monitors and records a final heartbeat. The new daemon adopts surviving jobs before admitting more work. Allow a short retry window for HTTP and relays (often 1–2 seconds, longer during recovery). Retry uncertain submissions with the original request ID and body. Drain before the first upgrade from an older release without shims.

### 9.1 Startup Recovery Order (Replay FS Log First, Then Verify Tasks and Clean Trash)

Upon startup and **before binding the external HTTP listening port**, the server executes crash recovery strictly in the following **5 sequential steps**:

1. **Instance identity verification**: Read `server_meta.instance_id` (if empty on initial boot, generate a UUIDv4 and write + `fsync` both the database and read-only `<data_root>/instance_id`; if both exist and disagree, refuse to start with an error). Read the pre-shutdown liveness watermark `T_hb = server_meta.last_heartbeat_at` and record current boot time `T_boot = now`.
2. **Replay unfinished `pending_fs_ops` FIRST**:
   - Iterate all committed-but-uncleaned file intents in `pending_fs_ops` ordered by `op_id ASC`, idempotently completing each:
     - `put_replace`: if the `.part` temporary file still exists, atomically `rename` it to `home/data/<name>` and `fsync`; if the `bak_<op_id>` protective hard link still exists, `unlink` it (and remove the old `pinned_blobs` row if it has no active pins);
     - `delete_file`: verify the target path's current `(dev, ino)` still matches the recorded inode to be deleted, and if so move it into `_internal/trash/`;
     - `delete_task_dir` / `clear_task_outputs`: if the original task directory still exists, move it into `_internal/trash/` (and recreate an empty task directory in place for `clear_task_outputs`);
     - `commit_pin_stage`: if staged `_internal/tmp/pin_*` or `defer_*` still exists, atomically `rename` it to `_internal/pinned/<task_id>/...`.
   - Delete each `pending_fs_ops` row once its replay and `fsync` complete. **No cleanup of `_internal/tmp/`, `_internal/stage/`, or `_internal/trash/` may run before this entire step finishes!**
3. Remove abandoned staging and temporary files. Preserve the registration, receipt, input pins and tokens until each dispatch has been classified.
4. Settle storage through boot time. Reconcile local tasks using `_internal/runs/<dispatch_id>.json`, the saved backend reference and the optional `<dispatch_id>.exit.json` receipt.
     - A matching receipt records completion time, exit status, timeout and usage. Settle the existing compute segment at the recorded finish time bounded by task start and recovery time. Finalize adapter outputs, release inputs and tokens and resolve dependencies. Compute duration ends at the actual completion time. The local wallet posts the charge during recovery, using the refill policy at settlement. Event retention also uses the insertion time.
     - A released shim with matching task ID, dispatch ID, PID, process group and start ticks keeps its open compute segment, token, unpacked input leases and capacity reservation. Resume monitoring against the original deadline. A smaller configured capacity can temporarily leave no free slots.
     - Interrupt incomplete dispatches and missing or legacy shims with retryable `system_error`. Charge through the last heartbeat bounded by start and boot time. Never resubmit uncertain work. Host reboots cannot preserve running processes. Undispatched queued jobs remain queued.
     - **`ClusterBackend` mode**: Reconcile `(dispatch_id, backend_ref)` against LSF/Slurm and shared storage `_internal/runs/<dispatch_id>.json`—re-adopt jobs still queued/running in the cluster; run final output scans and finalize terminal states/cascades for jobs that finished during downtime; mark `call` tasks, cluster-lost jobs, and jobs stuck in `dispatching` without definitive unstarted proof as `failed` with `system_error` (`retryable: true`, no quote refund).
5. **Start background cleanup and heartbeat**: Verify per-user `used_bytes` component consistency, enqueue residual `_internal/trash/` directories for asynchronous `Janitor` reclamation, write a fresh `server_meta.last_heartbeat_at = now`, start the heartbeat and run isolation profile self-checks, and only once everything passes bind and open external HTTP listening.

### 9.2 Periodic Background Cleanup (`Janitor`) and Foreign-Key / Inode Cleanup Ordering

The background janitor runs at low priority using small-batch short transactions, executing all physical file removals outside SQLite write transactions:

| Cleanup Target | Trigger Condition | Action and Foreign-Key / Consistency Order |
|---|---|---|
| **Physical reclamation of logical deletes & blob retirement** | `_internal/trash/` is non-empty | Recursively `unlink`/`rmdir` outside write transactions; once physical directories are completely removed, use a short transaction to delete `pinned_blobs` rows satisfying `visible_refs == 0 AND active_pin_count == 0` whose physical files are all gone (releasing `fs_inode_key` completely to avoid future OS inode reuse conflicts) |
| **Expired idempotency records & tombstones** | `now >= idempotency_records.expires_at` (`recorded_at + 24h`) | Batch-delete both active idempotency records and tombstones that have reached 24 hours (protocol §4.7) |
| **Expired `call` tasks** | `mode == 'call'`, terminal, and `now >= ended_at + retention.call_s` (`retention.call_s` strictly enforced **`>= 86400s`**) | First settle storage ledger and move directory into `_internal/trash/` via `pending_fs_ops('delete_task_dir')`; when physically deleting the task row, **strictly follow reverse FK order**: remove `task_tokens`, `pinned_input_blobs`, `pinned_inputs`, unreferenced `task_deps`, clear `parent_task_id` on historical terminal child tasks referencing this `call` (or defer until those children are purged together), and finally delete the `tasks` row (`compute_ledger` has no FK and is retained independently; protocol §1.1) |
| **Expired quotes** | `now >= quotes.expires_at + 1h` and no remaining `tasks` FK references | Batch-delete expired quotes unreferenced by `tasks` rows (quotes still referenced by undeleted historical task rows retain their minimal row until those tasks are purged; historical task reads always use `tasks.quote_snapshot_json`) |
| **Aged events & `min_seq` advancement** | `now >= task_events.time + retention.events_s` or per-user retained event count exceeds cap | Within a per-user short transaction, delete old events with `seq <= max_del_seq` and atomically update `users.event_min_seq = max(event_min_seq, max_del_seq + 1)`; thereafter `GET /v1/events?after=A` satisfying **`A + 1 < event_min_seq`** returns `gap: true` in O(1) (protocol §5) |
| **Runtime orphan upload temp files** | `.part` files in `_internal/tmp/` not held by any active upload goroutine and older than max upload duration (e.g., `6h`) | Verify not referenced in any `pending_fs_ops` entry, then physically delete |
| **Shared unpack cache eviction** | `_internal/unpacked/<sha256>/` has active task refcount `0` and total cache exceeds cap or idle TTL | Atomically `rename` into `_internal/trash/` in LRU order, followed by asynchronous physical deletion |

---

## 10. Operations Configuration and Minimal Admin Interface

### 10.1 Server Configuration File Example (TOML)

```toml
[server]
name = "Hangzhou Cluster A"
listen = "127.0.0.1:8080"                    # External listen address (prod: bind loopback/LAN only behind TLS proxy)
internal_url = "http://127.0.0.1:8080"       # Static SEANCER_URL injected into user programs; never derived from Host header
data_root = "/var/lib/seancer"
db_path = "/var/lib/seancer/db/seancer.sqlite3"
db_synchronous = "FULL"                      # Default FULL (power-loss durability for idempotency/state); NORMAL for test only
billing_cycle = "monthly_utc"                # Default cost accounting cycle for GET /v1/usage

# Optional per-user periodic-refill compute wallet (disabled by default)
# [budget]
# cap = 100.0
# refill_amount = 100.0
# refill_period_s = 86400
# refill_anchor = "2026-01-01T00:00:00+08:00"  # Optional whole-second RFC3339 wall-clock anchor

[price]
unit = "CNY"
storage_per_gb_min = 0.00004                 # Storage unit price per GiB per minute
cpu_per_core_min = 0.08                      # Base compute unit price: per core per minute
memory_per_gb_min = 0.005                    # Base compute unit price: per GiB memory per minute

# Optional: uncomment to enable projected-load tiered compute multipliers
# [[price.tiers]]
# min_load = 0.5
# multiplier = 2.0
# [[price.tiers]]
# min_load = 0.8
# multiplier = 4.0

[quotes]
ttl_s = 600                                  # Quote validity window: 10 minutes
max_tasks_per_quote = 200                    # Maximum task invocations allowed per quote
implicit_max_tasks = 20                      # Max invocations on equivalent quotes generated for direct submissions

[limits]
max_user_cpu = 0                             # Per-user aggregate concurrent CPU cap across all modes (0 = unlimited)
max_user_memory_mb = 0                       # Per-user aggregate concurrent memory cap in MiB across all modes (0 = unlimited)
max_active_tasks = 2000                      # Maximum non-terminal tasks per user
max_batch_submit = 100                       # Maximum subtasks per POST /v1/tasks/batch
storage_bytes = 1099511627776                # Default per-user storage quota (1 TiB)
max_upload_bytes = 10737418240               # Maximum single-file upload size (10 GiB)
max_wait_s = 60                              # Maximum ?wait=N long-poll duration (seconds)

[limits.call]
cpu = 4
memory_mb = 8192
max_runtime_s = 60

[limits.batch]
cpu = 64
memory_mb = 262144
max_runtime_s = 604800

[limits.service]
cpu = 1
memory_mb = 2048
max_runtime_s = 604800
max_per_user = 8

[backend]
type = "local"                               # "local" | "lsf" | "slurm"
total_cpu = 64
total_memory_mb = 262144
# "basic": trusted fixed adapters and single-node testing only (disallows py.run and arbitrary user-program kinds)
# "cgroup_bwrap": recommended for production; enables cgroups v2 physical memory/PID hard limits and bubblewrap two-step RO sandbox
isolation = "cgroup_bwrap"
kill_grace_s = 5

[retention]
call_s = 86400                               # Retention duration for call tasks; strictly required >= 86400 (24h)
events_s = 604800                            # Event retention duration (7d)
max_events_per_user = 200000
unpacked_cache_max_bytes = 107374182400      # Total shared unpack cache cap (100 GiB)
max_unpack_bytes = 21474836480               # Max unpacked total size per archive (20 GiB)
max_unpack_files = 100000                    # Max entry count per archive

[[resources]]
type = "pdk"
name = "pdk28"
version = "1.3"

[[resources]]
type = "runtime"
name = "python-eda"
version = "1"

[kinds]
enable_builtin_echo = true                   # Mandatory per protocol across all three modes; server refuses to start if false
manifest_dirs = ["/etc/seancer/kinds.d"]     # Directories for loading external task kind manifests and adapters
```

#### Nginx TLS 1.3 + SNI + mTLS Reverse Proxy

See [deploy/nginx.example.conf](../deploy/nginx.example.conf) for a production-oriented TLS 1.3 + mTLS reverse proxy skeleton. Bind `seancerd` to `127.0.0.1:18480` and keep loopback `server.internal_url` in sync (e.g., `http://127.0.0.1:18480`). Place the template inside Nginx's `http {}` block on a dedicated listener, replacing the example hostname, certificate chain, private key, client CA, and CRL path. The default virtual host rejects handshakes whose SNI does not match (`ssl_reject_handshake on`), while the protected virtual host enforces TLS 1.3 and `ssl_verify_client on`; bare-IP clients pass the matching hostname via `server_name`. The template rate-limits per `$ssl_client_serial`, blocks `/v1/_gateway/` and `/`, forwards only public API headers (dropping all `X-Seancer-Gateway-*`), and disables request/response buffering, upstream retries, early data, and TLS session resumption. Keep internal cluster wallet sync on a controlled private network, and run `nginx -t` and reload after rotating certificates or updating the CRL.

### 10.2 `instance_id` Persistence and Migration Warnings

- `instance_id` is randomly generated when the server initializes its database for the first time and written to both `server_meta` (`meta_key = 'instance_id'`) and `<data_root>/instance_id` (with directory `fsync`); every subsequent restart reads it unchanged and returns it in `GET /v1/info`.
- **Operational migration iron rules**:
  - **Smooth migration / scaling of the same server**: When moving an existing server to a new host or storage array while reusing the same URL, **migrate both the original SQLite database and the user file directories intact (preserving the original `instance_id`)**. Losing `instance_id` causes the server to generate a new UUID, whereupon all previously connected clients will detect `instance_changed` and automatically disable that server (client §2.1).
  - **Clean rebuild as a brand-new server**: When the database and task history have been wiped and rebuilt (prior task handles, files, and 24-hour idempotency records no longer exist), **never** manually copy the old `instance_id` to impersonate the prior instance. Let the new instance generate a fresh `instance_id` so clients explicitly notice the state reset and confirm via `seancer servers --accept <name>`.

### 10.3 Admin CLI

The v1 protocol adds no HTTP endpoints for account or key management. All administrative operations execute via local subcommands built into the server binary accessing the database directly (SQLite WAL mode supports safe concurrent read/write alongside a running server):

| Admin Command Example | Functionality and Security Constraints |
|---|---|
| `seancerd admin user create <username> [--quota 1TiB]` | Creates an isolated user and initializes the `users/<user_id>/home/data/` and `_internal/` directory trees |
| `seancerd admin user disable <username>` / `enable <username>` | Immediately disables or re-enables a user (when disabled, all long-lived Keys and active `SEANCER_TOKEN` credentials return `401`; optional `--cancel-tasks` simultaneously stops non-terminal tasks) |
| `seancerd admin key create <username> [--desc "workstation-1"]` | Generates a high-entropy API Key; **plaintext is printed once to terminal stdout**, while the database persists only the 8-character prefix and SHA-256 hash |
| `seancerd admin key revoke <key_id_or_prefix>` / `key list <username>` | Revokes or lists a user's API Keys (never echoes plaintext) |
| `seancerd admin user credit <username> <add\|sub\|set> <amount>` | Adds to, subtracts from, or sets real-time available compute credit while preserving the refill period anchor |
| `seancerd admin user budget <username> [--cap N] [--refill-amount N] [--period-s N]` | Settles elapsed periods under the old policy, then updates specified budget fields (`default` inherits node config) |
| `seancerd admin user show <username>` | Outputs JSON with raw per-user overrides and effective limits/wallet values |
| `seancerd admin user limits <username> [--cpu N] [--memory-mb N]` | Updates only specified concurrent cap dimensions (`0` = unlimited, `default` = inherit node config) |
| `seancerd admin quota set <username> <size \| default>` | Adjusts a single user's storage quota (seals prior storage ledger first; immediately applies to subsequent uploads, submissions, and runtime/terminal quota checks, and is reflected in that user's `GET /v1/info` and `GET /v1/usage`) |
| `seancerd admin status` | Outputs `instance_id`, database WAL and `pending_fs_ops` status, isolation profile self-check results, physical free disk space, current queued/running task breakdown, and background `trash` reclamation queue depth |

### 10.4 Structured Logging and Baseline Observability Metrics

- **Structured logging**: Emits single-line JSON structured logs to stderr or a configured log file by default, uniformly containing `time` (RFC 3339 UTC), `level`, `component` (`http`/`scheduler`/`backend`/`storage`/`janitor`), `user`, `task_id`, `dispatch_id`, `request_id`, `method`, `path`, `status`, `error_code`, and `latency_ms`. **Log redaction red line**: Strictly prohibit logging `Authorization` headers, plaintext API Keys, plaintext `SEANCER_TOKEN` values, or unredacted sensitive large fields inside task `params`.
- **Core observability metrics** (exposed via admin CLI `status --json` or an optional localhost-only internal management `/metrics` endpoint, never mounted under the `/v1` protocol path):
  - Scheduling & capacity: current `queued` task counts (distinguishing "waiting on `after`", "ready undispatched `none`", and "in dispatch critical section `dispatching`"), `running` task counts per mode, allocated vs. total `cpu` and `memory_mb`, and head-of-queue wait duration;
  - Storage & cleanup: physical free space on the data volume, aggregate per-user `used_bytes` / `orphan_pinned_bytes` / `_internal/unpacked` cache bytes, and `pending_fs_ops` / `_internal/trash` backlog counts;
  - API health: request rates and latency quantiles across all 18 core endpoints (distinguishing regular requests from `?wait=` long-poll requests), HTTP `4xx`/`503`/`507`/`500` counts, and task `system_error` rates.
