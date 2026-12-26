package scheduler

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func (a *Admission) Cache() *storage.Cache { return a.cache }

// Recover runs before Start. Stop all writers before scanning any outputs.
// A dispatched child is itself interrupted, never a refundable queued child.
func (a *Admission) Recover(ctx context.Context, b *backend.LocalBackend, boot, hb time.Time) error {
	rows, err := a.db.ReadDB().QueryContext(ctx, `SELECT user_id,task_id,mode,dir,coalesce(dispatch_id,''),coalesce(backend_ref,''),
 state='running' OR dispatch_state!='none' FROM tasks WHERE is_deleted=0 AND state IN ('queued','running') ORDER BY task_seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type interrupted struct {
		uid string
		t   proto.Task
	}
	var pending []interrupted
	for rows.Next() {
		var item interrupted
		var h backend.Handle
		var fail bool
		if err = rows.Scan(&item.uid, &item.t.ID, &item.t.Mode, &item.t.Dir, &h.DispatchID, &h.Ref, &fail); err != nil {
			return err
		}
		if h.DispatchID != "" || h.Ref != "" {
			h.TaskID = item.t.ID
			h.RunFile = filepath.Join(a.files.UserRoot(item.uid), "_internal/runs", h.DispatchID+".json")
			if err = b.Reap(h); err != nil {
				return err
			}
		}
		if fail {
			pending = append(pending, item)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, item := range pending {
		if err = a.interrupt(ctx, item.uid, item.t, boot, hb); err != nil {
			return err
		}
	}
	return nil
}

func (a *Admission) interrupt(ctx context.Context, uid string, t proto.Task, boot, hb time.Time) error {
	p, err := a.files.PrepareTerminal(ctx, uid, t.ID, false)
	if err != nil {
		return err
	}
	defer p.Close()
	size, err := p.OutputBytes(ctx, t.Dir)
	if err != nil {
		return err
	}
	end := terminal{stoppedAt: hb, result: failure(proto.SystemError, "服务端重启导致运行或派发中的任务中断")}
	// SettleBoot already closed the old occupancy at this exact timestamp.
	return p.Commit(ctx, func(tx *sql.Tx) error {
		if _, err := a.writeTerminal(tx, uid, t.ID, t.Mode, size, end, boot); err != nil {
			return err
		}
		if err := p.Release(tx, t.ID); err != nil {
			return err
		}
		var dispatched []string
		return cascade(tx, p, uid, []string{t.ID}, store.Stamp(boot), &dispatched)
	})
}
