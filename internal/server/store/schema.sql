CREATE TABLE IF NOT EXISTS server_meta (
 meta_key TEXT PRIMARY KEY, meta_value TEXT NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS users (
 user_id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE,
 disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1)),
 quota_bytes INTEGER CHECK(quota_bytes>0),
 credit_balance REAL,
 credit_settled_at TEXT,
 credit_cap REAL CHECK(credit_cap > 0),
 credit_refill_amount REAL CHECK(credit_refill_amount > 0),
 credit_refill_period_s INTEGER CHECK(credit_refill_period_s > 0),
 max_cpu INTEGER CHECK(max_cpu >= 0),
 max_memory_mb INTEGER CHECK(max_memory_mb >= 0),
 event_last_seq INTEGER NOT NULL DEFAULT 0, event_min_seq INTEGER NOT NULL DEFAULT 1,
 storage_settled_at TEXT NOT NULL, created_at TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS api_keys (
 key_id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(user_id),
 key_prefix TEXT NOT NULL, key_sha256 TEXT NOT NULL UNIQUE, description TEXT,
 created_at TEXT NOT NULL, revoked_at TEXT
) STRICT;
CREATE INDEX IF NOT EXISTS idx_api_keys_user ON api_keys(user_id);

CREATE TABLE IF NOT EXISTS quotes (
 quote_id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(user_id),
 kind TEXT NOT NULL, kind_version TEXT, mode TEXT NOT NULL CHECK(mode IN ('call','batch','service')),
 cpu INTEGER NOT NULL CHECK(cpu>0), memory_mb INTEGER NOT NULL CHECK(memory_mb>0),
 max_runtime_s INTEGER NOT NULL CHECK(max_runtime_s>0),
 max_tasks INTEGER NOT NULL CHECK(max_tasks>=1),
 used_tasks INTEGER NOT NULL DEFAULT 0 CHECK(used_tasks BETWEEN 0 AND max_tasks),
 price_unit TEXT NOT NULL, compute_per_min REAL NOT NULL,
 created_at TEXT NOT NULL, expires_at TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_quotes_user_expires ON quotes(user_id,expires_at);

CREATE TABLE IF NOT EXISTS idempotency_records (
 user_id TEXT NOT NULL REFERENCES users(user_id), request_id TEXT NOT NULL,
 endpoint TEXT NOT NULL CHECK(endpoint IN ('tasks','tasks_batch')),
 is_deleted INTEGER NOT NULL DEFAULT 0 CHECK(is_deleted IN (0,1)),
 payload_sha256 TEXT, task_map_json TEXT NOT NULL, recorded_at TEXT NOT NULL,
 expires_at TEXT NOT NULL, PRIMARY KEY(user_id,request_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_idempotency_expires ON idempotency_records(expires_at);

CREATE TABLE IF NOT EXISTS tasks (
 task_id TEXT PRIMARY KEY, task_seq INTEGER NOT NULL UNIQUE,
 user_id TEXT NOT NULL REFERENCES users(user_id), version INTEGER NOT NULL DEFAULT 1,
 kind TEXT NOT NULL, kind_version TEXT, mode TEXT NOT NULL CHECK(mode IN ('call','batch','service')),
 state TEXT NOT NULL CHECK(state IN ('queued','running','succeeded','failed','canceled')),
 dispatch_state TEXT NOT NULL DEFAULT 'none' CHECK(dispatch_state IN ('none','dispatching','dispatched')),
 dispatch_id TEXT, unsatisfied_deps INTEGER NOT NULL DEFAULT 0,
 message TEXT, dir TEXT NOT NULL, log TEXT, inputs_json TEXT NOT NULL DEFAULT '{}', params_json TEXT,
 cpu INTEGER NOT NULL CHECK(cpu>0), memory_mb INTEGER NOT NULL CHECK(memory_mb>0),
 max_runtime_s INTEGER NOT NULL CHECK(max_runtime_s>0),
 after_json TEXT NOT NULL DEFAULT '[]', labels_json TEXT NOT NULL DEFAULT '{}',
 parent_task_id TEXT REFERENCES tasks(task_id), quote_id TEXT NOT NULL REFERENCES quotes(quote_id),
 quote_snapshot_json TEXT NOT NULL, quote_refunded INTEGER NOT NULL DEFAULT 0 CHECK(quote_refunded IN (0,1)),
 created_at TEXT NOT NULL, started_at TEXT, last_resumed_at TEXT, ended_at TEXT,
 acc_queued_s REAL NOT NULL DEFAULT 0, acc_run_s REAL NOT NULL DEFAULT 0, cost REAL NOT NULL DEFAULT 0,
 cpu_s REAL, peak_memory_mb INTEGER,
 visible_output_bytes INTEGER NOT NULL DEFAULT 0 CHECK(visible_output_bytes>=0),
 result_json TEXT, backend_ref TEXT, is_deleted INTEGER NOT NULL DEFAULT 0 CHECK(is_deleted IN (0,1))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_tasks_user_list ON tasks(user_id,is_deleted,task_seq DESC);
CREATE INDEX IF NOT EXISTS idx_tasks_user_active ON tasks(user_id,state) WHERE is_deleted=0;
CREATE INDEX IF NOT EXISTS idx_tasks_sched ON tasks(state,unsatisfied_deps,dispatch_state,task_seq ASC) WHERE is_deleted=0;
CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_task_id) WHERE is_deleted=0;
CREATE INDEX IF NOT EXISTS idx_tasks_call_gc ON tasks(mode,ended_at) WHERE mode='call';
CREATE TABLE IF NOT EXISTS task_deps (
 task_id TEXT NOT NULL REFERENCES tasks(task_id), after_task_id TEXT NOT NULL REFERENCES tasks(task_id),
 satisfied INTEGER NOT NULL DEFAULT 0 CHECK(satisfied IN (0,1)), PRIMARY KEY(task_id,after_task_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_task_deps_upstream ON task_deps(after_task_id,satisfied);
CREATE TABLE IF NOT EXISTS task_tokens (
 token_sha256 TEXT PRIMARY KEY, task_id TEXT NOT NULL UNIQUE REFERENCES tasks(task_id),
 user_id TEXT NOT NULL REFERENCES users(user_id), created_at TEXT NOT NULL, expires_at TEXT, revoked_at TEXT
) STRICT;

CREATE TABLE IF NOT EXISTS pinned_blobs (
 blob_id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(user_id), fs_inode_key TEXT,
 size_bytes INTEGER NOT NULL CHECK(size_bytes>=0), sha256 TEXT,
 visible_refs INTEGER NOT NULL CHECK(visible_refs IN (0,1)),
 active_pin_count INTEGER NOT NULL DEFAULT 0 CHECK(active_pin_count>=0)
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_blobs_user_inode ON pinned_blobs(user_id,fs_inode_key) WHERE fs_inode_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_blobs_orphan ON pinned_blobs(user_id) WHERE visible_refs=0 AND active_pin_count>0;
CREATE TABLE IF NOT EXISTS data_files (
 user_id TEXT NOT NULL REFERENCES users(user_id), name TEXT NOT NULL,
 blob_id TEXT NOT NULL REFERENCES pinned_blobs(blob_id), size_bytes INTEGER NOT NULL CHECK(size_bytes>=0),
 sha256 TEXT NOT NULL, modified_at TEXT NOT NULL, PRIMARY KEY(user_id,name)
) STRICT;
CREATE TABLE IF NOT EXISTS pinned_inputs (
 task_id TEXT NOT NULL REFERENCES tasks(task_id), input_key TEXT NOT NULL,
 source_kind TEXT NOT NULL CHECK(source_kind IN ('data','task_succeeded','task_parent','task_after')),
 source_task_id TEXT, source_path TEXT NOT NULL, entry_relpath TEXT,
 is_archive INTEGER NOT NULL CHECK(is_archive IN (0,1)),
 pin_state TEXT NOT NULL CHECK(pin_state IN ('pinned','deferred','missing','released')),
 pinned_relpath TEXT, PRIMARY KEY(task_id,input_key)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_pinned_inputs_upstream ON pinned_inputs(source_task_id,pin_state);
CREATE TABLE IF NOT EXISTS pinned_input_blobs (
 task_id TEXT NOT NULL, input_key TEXT NOT NULL, rel_entry TEXT NOT NULL,
 blob_id TEXT NOT NULL REFERENCES pinned_blobs(blob_id), PRIMARY KEY(task_id,input_key,rel_entry),
 FOREIGN KEY(task_id,input_key) REFERENCES pinned_inputs(task_id,input_key)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_pinned_input_blobs_blob ON pinned_input_blobs(blob_id);

CREATE TABLE IF NOT EXISTS task_events (
 user_id TEXT NOT NULL REFERENCES users(user_id), seq INTEGER NOT NULL, time TEXT NOT NULL,
 task_id TEXT, type TEXT NOT NULL, data_json TEXT NOT NULL, PRIMARY KEY(user_id,seq)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_events_user_task_seq ON task_events(user_id,task_id,seq);
CREATE INDEX IF NOT EXISTS idx_events_time ON task_events(time);

CREATE TABLE IF NOT EXISTS storage_ledger (
 segment_id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT NOT NULL,
 start_at TEXT NOT NULL, end_at TEXT NOT NULL, used_bytes INTEGER NOT NULL,
 rate_per_gb_min REAL NOT NULL, cost REAL NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_storage_ledger_user_time ON storage_ledger(user_id,end_at,start_at);
-- Historical charges must survive task removal.
CREATE TABLE IF NOT EXISTS compute_ledger (
 segment_id INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, user_id TEXT NOT NULL,
 seg_start_at TEXT NOT NULL, seg_end_at TEXT NOT NULL, run_s REAL NOT NULL,
 compute_per_min REAL NOT NULL, cost REAL NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_compute_ledger_user_time ON compute_ledger(user_id,seg_end_at,seg_start_at);
CREATE INDEX IF NOT EXISTS idx_compute_ledger_task ON compute_ledger(task_id,seg_start_at);

CREATE TABLE IF NOT EXISTS pending_fs_ops (
 op_id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(user_id),
 op_type TEXT NOT NULL CHECK(op_type IN ('put_replace','delete_file','delete_task_dir','clear_task_outputs','commit_pin_stage')),
 payload_json TEXT NOT NULL, created_at TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_pending_user ON pending_fs_ops(user_id,op_id);

CREATE TABLE IF NOT EXISTS cluster_meter (
 user_id TEXT PRIMARY KEY REFERENCES users(user_id),
 closed_u INTEGER NOT NULL DEFAULT 0 CHECK(closed_u>=0)
) STRICT;
CREATE TABLE IF NOT EXISTS cluster_sources (
 instance_id TEXT PRIMARY KEY, relay_name TEXT UNIQUE, unit TEXT NOT NULL, synced_at TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS cluster_costs (
 instance_id TEXT NOT NULL REFERENCES cluster_sources(instance_id), user_id TEXT NOT NULL REFERENCES users(user_id),
 posted_u INTEGER NOT NULL DEFAULT 0, running_u INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(instance_id,user_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_cluster_costs_user ON cluster_costs(user_id);
