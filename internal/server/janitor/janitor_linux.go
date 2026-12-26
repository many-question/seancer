// Package janitor coordinates exclusive boot recovery and periodic retention.
package janitor

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

type Janitor struct {
	db                *store.Store
	files             *storage.Files
	admission         *scheduler.Admission
	config            config.Config
	Interval, PartAge time.Duration
}

func New(c config.Config, db *store.Store, f *storage.Files, a *scheduler.Admission) *Janitor {
	return &Janitor{db: db, files: f, admission: a, config: c, Interval: time.Minute, PartAge: 6 * time.Hour}
}

// Recover must finish before starting any background writers or binding HTTP.
func (j *Janitor) Recover(ctx context.Context, b *backend.LocalBackend) error {
	if err := j.files.Identity(); err != nil {
		return err
	}
	var stamp string
	if err := j.db.ReadDB().QueryRowContext(ctx, "SELECT meta_value FROM server_meta WHERE meta_key='last_heartbeat_at'").Scan(&stamp); err != nil {
		return err
	}
	heartbeat, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return err
	}
	boot := store.Now()
	if err = j.files.Recover(ctx); err != nil {
		return err
	}
	if err = j.db.SettleBoot(ctx, boot); err != nil {
		return err
	}
	if err = j.admission.Recover(ctx, b, boot, heartbeat); err != nil {
		return err
	}
	// Interrupted tasks revoke their tokens in writeTerminal. Sweep any
	// unrelated stale rows only after those transitions have committed.
	if err = j.exec(ctx, "DELETE FROM task_tokens"); err != nil {
		return err
	}
	return j.files.RecoverRuntime(j.admission.Cache())
}

func (j *Janitor) Run(ctx context.Context) {
	ticker := time.NewTicker(j.Interval)
	defer ticker.Stop()
	for {
		if err := j.RunOnce(ctx); err != nil && ctx.Err() == nil {
			log.Printf("janitor: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (j *Janitor) exec(ctx context.Context, q string, args ...any) error {
	return j.db.WriteTx(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err })
}

func (j *Janitor) RunOnce(ctx context.Context) error {
	now := store.Now()
	rows, err := j.db.ReadDB().QueryContext(ctx, "SELECT user_id FROM users")
	if err != nil {
		return err
	}
	defer rows.Close()
	var users []string
	for rows.Next() {
		var uid string
		if err = rows.Scan(&uid); err != nil {
			return err
		}
		users = append(users, uid)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	r := j.config.Retention
	var result error
	for _, uid := range users {
		if err = ctx.Err(); err != nil {
			return err
		}
		result = errors.Join(result, j.files.Sweep(ctx, uid, now.Add(-j.PartAge)), j.events(ctx, uid, now))
	}
	return errors.Join(result,
		j.exec(ctx, `DELETE FROM idempotency_records WHERE rowid IN
 (SELECT rowid FROM idempotency_records WHERE expires_at<=? LIMIT 256)`, store.Stamp(now)),
		j.calls(ctx, store.Stamp(now.Add(-time.Duration(r.Call)*time.Second))),
		j.exec(ctx, `DELETE FROM quotes WHERE quote_id IN (SELECT quote_id FROM quotes WHERE expires_at<=?
 AND NOT EXISTS(SELECT 1 FROM tasks WHERE tasks.quote_id=quotes.quote_id) LIMIT 256)`, store.Stamp(now.Add(-time.Hour))),
		j.admission.Cache().EvictLRU(r.Cache))
}

func (j *Janitor) events(ctx context.Context, uid string, now time.Time) error {
	r := j.config.Retention
	// Determine the prefix on a read connection. New events only append
	// higher sequence numbers. Advance the watermark with each short delete.
	var last sql.NullInt64
	if err := j.db.ReadDB().QueryRowContext(ctx, `SELECT max(seq) FROM task_events WHERE user_id=? AND
 (time<=? OR seq<=(SELECT event_last_seq-? FROM users WHERE user_id=?))`, uid, store.Stamp(now.Add(-time.Duration(r.Events)*time.Second)), r.MaxEvents, uid).Scan(&last); err != nil || !last.Valid {
		return err
	}
	for {
		var through int64
		err := j.db.WriteTx(ctx, func(tx *sql.Tx) error {
			if err := tx.QueryRow(`SELECT min(event_min_seq+255,?) FROM users WHERE user_id=?`, last.Int64, uid).Scan(&through); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM task_events WHERE user_id=? AND seq<=?", uid, through); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE users SET event_min_seq=max(event_min_seq,?) WHERE user_id=?", through+1, uid)
			return err
		})
		if err != nil || through >= last.Int64 {
			return err
		}
	}
}

// Skip retained dependents before selecting the batch to avoid starvation.
func (j *Janitor) calls(ctx context.Context, cutoff string) error {
	rows, err := j.db.ReadDB().QueryContext(ctx, `SELECT user_id,task_id,dir,is_deleted FROM tasks t
 WHERE mode='call' AND state IN ('succeeded','failed','canceled') AND ended_at<=?
 AND NOT EXISTS(SELECT 1 FROM tasks c WHERE c.parent_task_id=t.task_id AND (c.is_deleted=0 OR c.state IN ('queued','running')))
 AND NOT EXISTS(SELECT 1 FROM task_deps d JOIN tasks c ON c.task_id=d.task_id WHERE d.after_task_id=t.task_id AND c.is_deleted=0)
 AND NOT EXISTS(SELECT 1 FROM pending_fs_ops p WHERE p.user_id=t.user_id)
 ORDER BY ended_at LIMIT 64`, cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	type call struct {
		uid, id, dir string
		deleted      bool
	}
	var calls []call
	for rows.Next() {
		var c call
		if err = rows.Scan(&c.uid, &c.id, &c.dir, &c.deleted); err != nil {
			return err
		}
		calls = append(calls, c)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var result error
	for _, c := range calls {
		if !c.deleted {
			if err = j.files.DeleteTask(ctx, c.uid, c.dir); err != nil {
				result = errors.Join(result, err)
				continue
			}
		}
		result = errors.Join(result, j.db.WriteTx(ctx, func(tx *sql.Tx) error {
			// A successful call could have acquired an after edge before
			// DeleteTask hid it. Recheck before removing any references.
			var referenced bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_deps d JOIN tasks c ON c.task_id=d.task_id
 WHERE d.after_task_id=? AND c.is_deleted=0)`, c.id).Scan(&referenced); err != nil || referenced {
				return err
			}
			for _, q := range []string{
				"DELETE FROM task_tokens WHERE task_id=?1",
				"DELETE FROM pinned_input_blobs WHERE task_id=?1",
				"DELETE FROM pinned_inputs WHERE task_id=?1",
				"DELETE FROM task_deps WHERE task_id=?1 OR after_task_id=?1",
				"UPDATE tasks SET parent_task_id=NULL WHERE parent_task_id=?1 AND is_deleted=1 AND state IN ('succeeded','failed','canceled')",
				"DELETE FROM tasks WHERE task_id=?1 AND is_deleted=1",
			} {
				if _, err := tx.Exec(q, c.id); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	return result
}
