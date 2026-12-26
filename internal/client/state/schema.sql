-- All timestamps are Unix nanoseconds.
CREATE TABLE IF NOT EXISTS tracked_tasks (
    handle TEXT PRIMARY KEY, run_id TEXT NOT NULL REFERENCES runs(run_id),
    spec_json BLOB NOT NULL, superseded_by TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS dependencies (
    upstream TEXT NOT NULL, downstream TEXT NOT NULL REFERENCES tracked_tasks(handle),
    PRIMARY KEY(upstream,downstream)
);
CREATE TABLE IF NOT EXISTS retry_specs (
    root_handle TEXT PRIMARY KEY REFERENCES retry_leases(root_handle), spec_json BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS servers (
    server_name TEXT PRIMARY KEY, url TEXT NOT NULL, instance_id TEXT NOT NULL,
    user_name TEXT NOT NULL, updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS runs (
    run_id TEXT PRIMARY KEY,
    lease_owner TEXT NOT NULL, lease_expires_at INTEGER NOT NULL, lease_epoch INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending', server_name TEXT NOT NULL DEFAULT '',
    instance_id TEXT NOT NULL DEFAULT '', user_name TEXT NOT NULL DEFAULT '', request_id TEXT NOT NULL DEFAULT '',
    endpoint TEXT NOT NULL DEFAULT '' CHECK(endpoint IN ('','tasks','tasks_batch')),
    body_json BLOB, first_sent_at INTEGER, updated_at INTEGER NOT NULL,
    spec_json BLOB, handle_json BLOB, task_version INTEGER NOT NULL DEFAULT 0,
    explain_json BLOB, superseded_by TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS retry_leases (
    root_handle TEXT PRIMARY KEY,
    lease_owner TEXT NOT NULL, lease_expires_at INTEGER NOT NULL, lease_epoch INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending', server_name TEXT NOT NULL DEFAULT '',
    instance_id TEXT NOT NULL DEFAULT '', user_name TEXT NOT NULL DEFAULT '', request_id TEXT NOT NULL DEFAULT '',
    endpoint TEXT NOT NULL DEFAULT '' CHECK(endpoint IN ('','tasks','tasks_batch')),
    body_json BLOB, first_sent_at INTEGER, updated_at INTEGER NOT NULL,
    new_handle TEXT NOT NULL DEFAULT '', attempt INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS run_inputs (
    run_id TEXT NOT NULL REFERENCES runs(run_id), root_handle TEXT NOT NULL,
    name TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('data','task_output','after_future')),
    source TEXT NOT NULL CHECK(source<>''), sha256 TEXT NOT NULL,
    CHECK(kind!='data' OR length(sha256)=64), CHECK(kind!='after_future' OR sha256=''),
    PRIMARY KEY(run_id,root_handle,name)
);
CREATE TABLE IF NOT EXISTS affinities (
    affinity_key TEXT PRIMARY KEY, server_name TEXT NOT NULL, instance_id TEXT NOT NULL, expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS server_stats (
    instance_id TEXT NOT NULL, kind TEXT NOT NULL, runs INTEGER NOT NULL,
    runtime_ns INTEGER NOT NULL, system_errors INTEGER NOT NULL, PRIMARY KEY(instance_id,kind)
);
CREATE TABLE IF NOT EXISTS quotes_cache (
    instance_id TEXT NOT NULL, user_name TEXT NOT NULL, quote_id TEXT NOT NULL,
    quote_json BLOB NOT NULL, expires_at INTEGER NOT NULL, remaining INTEGER NOT NULL CHECK(remaining>=0),
    PRIMARY KEY(instance_id,user_name,quote_id)
);
CREATE TABLE IF NOT EXISTS digest_cache (
    path TEXT NOT NULL, size_bytes INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, sha256 TEXT NOT NULL,
    PRIMARY KEY(path,size_bytes,mtime_ns)
);
CREATE TABLE IF NOT EXISTS uploads (
    instance_id TEXT NOT NULL, user_name TEXT NOT NULL, remote_path TEXT NOT NULL, sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL, uploaded_at INTEGER NOT NULL, last_used_at INTEGER NOT NULL,
    PRIMARY KEY(instance_id,user_name,remote_path,sha256)
);
CREATE TABLE IF NOT EXISTS event_subs (
    instance_id TEXT NOT NULL, user_name TEXT NOT NULL, sub_name TEXT NOT NULL,
    cursor_seq INTEGER NOT NULL, filter_json TEXT NOT NULL,
    PRIMARY KEY(instance_id,user_name,sub_name)
);

CREATE TABLE IF NOT EXISTS discovered_relays (
    gateway TEXT NOT NULL, gateway_instance TEXT NOT NULL,
    relay_name TEXT NOT NULL, alias TEXT NOT NULL, url TEXT NOT NULL,
    updated_at INTEGER NOT NULL, PRIMARY KEY(gateway,relay_name)
);
