package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func (a *Admission) Purge(ctx context.Context, uid string, raw []byte) (proto.PurgeResponse, error) {
	var r proto.PurgeRequest
	var out proto.PurgeResponse
	if err := decode(raw, &r); err != nil {
		return out, err
	}
	labels := "{}"
	if r.Labels != nil {
		b, err := json.Marshal(r.Labels)
		if err != nil {
			return out, err
		}
		labels = string(b)
	}
	if r.Cancel {
		n, err := a.stopGroup(ctx, uid, labels, "")
		if err != nil {
			return out, err
		}
		out.CanceledTasks = n
	}
	if len(r.Delete) > 0 {
		if err := a.files.Purge(ctx, uid, labels, r.Delete, &out); err != nil {
			return out, err
		}
		if out.DeletedTasks > 0 {
			a.changes.Notify(uid)
		}
	}
	return out, nil
}

// A quota stop has one failed root. A purge cancels all matching roots.
// Follow both edge types to find affected tasks, but only pre-stop roots
// and parent children. The remaining after edges fail in cascade.
func (a *Admission) cancelTargets(ctx context.Context, uid, labels, quotaRoot string) ([]string, error) {
	rows, err := a.db.ReadDB().QueryContext(ctx, `WITH RECURSIVE active AS
 (SELECT task_id,parent_task_id,labels_json FROM tasks WHERE user_id=? AND is_deleted=0 AND state IN ('queued','running')),
 roots(id) AS (SELECT task_id FROM active WHERE CASE WHEN ?='' THEN `+storage.MatchLabels+` ELSE task_id=? END),
 affected(id) AS (SELECT id FROM roots
 UNION SELECT task_id FROM active JOIN affected ON parent_task_id=affected.id
 UNION SELECT d.task_id FROM task_deps d JOIN affected ON d.after_task_id=affected.id JOIN active a ON d.task_id=a.task_id WHERE d.satisfied=0)
 SELECT task_id FROM active WHERE task_id IN roots OR parent_task_id IN affected ORDER BY task_id`, uid, quotaRoot, labels, quotaRoot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (a *Admission) stopGroup(ctx context.Context, uid, labels, quotaRoot string) (int64, error) {
	for {
		ids, err := a.cancelTargets(ctx, uid, labels, quotaRoot)
		if err != nil || len(ids) == 0 {
			return 0, err
		}
		retry, err := a.cancelGroup(ctx, uid, labels, quotaRoot, ids)
		if !retry {
			n := len(ids)
			if quotaRoot != "" {
				n--
			}
			return int64(n), err
		}
	}
}

// Lock in task ID order, then freeze the namespace. Retry if a task ended
// or a child was admitted while waiting. No process is stopped on retry.
func (a *Admission) cancelGroup(ctx context.Context, uid, labels, quotaRoot string, ids []string) (bool, error) {
	for _, id := range ids {
		defer a.tasks.lock(requestKey{uid, id})()
	}
	p, err := a.files.PrepareTerminal(ctx, uid, "", false)
	if err != nil {
		return false, err
	}
	defer p.Close()
	current, err := a.cancelTargets(ctx, uid, labels, quotaRoot)
	if err != nil {
		return false, err
	}
	if !slices.Equal(ids, current) {
		return true, nil
	}
	if quotaRoot != "" {
		excess, _, err := a.excess(ctx, uid)
		if err != nil || excess <= 0 {
			return false, err
		}
	}
	type target struct {
		task proto.Task
		end  terminal
		size int64
	}
	group := make([]target, len(ids))
	ctx = context.WithoutCancel(ctx)
	for i, id := range ids {
		v := &group[i]
		v.task, err = a.read(ctx, uid, id)
		if err != nil {
			return false, err
		}
		v.end, err = a.stopTask(ctx, uid, v.task, 0)
		if err != nil {
			return false, err
		}
		if id == quotaRoot {
			v.end.canceled = false
			v.end.result = failure(proto.LimitExceeded, "storage quota exceeded")
		}
		v.size, err = p.OutputBytes(ctx, v.task.Dir)
		if err != nil {
			return false, err
		}
	}
	var stops []string
	err = p.Commit(ctx, func(tx *sql.Tx) error {
		now := store.Now()
		if _, err := a.db.Settle(tx, uid, now); err != nil {
			return err
		}
		// Explicit cancellation wins over an after edge between two targets.
		for _, v := range group {
			if _, err := a.writeTerminal(tx, uid, v.task.ID, v.task.Mode, v.size, v.end, now); err != nil {
				return err
			}
			if err := p.Release(tx, v.task.ID); err != nil {
				return err
			}
		}
		return cascade(tx, p, uid, ids, store.Stamp(now), &stops)
	})
	if p.Committed() {
		for _, id := range ids {
			a.free(id)
			a.Calls.Notify(id)
		}
		a.changed(uid)
		for _, id := range stops {
			a.work.Go(func() { a.cancelChild(uid, id) })
		}
	}
	return false, err
}
