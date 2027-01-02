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

type survivor struct {
	uid     string
	t       proto.Task
	h       backend.Handle
	spec    backend.AttachSpec
	backend *backend.LocalBackend
	drop    func()
	cancel  bool
}

// Classify dispatches before starting the queue or janitor. Never submit the
// same task again, including an interrupted registration handshake.
func (a *Admission) Recover(ctx context.Context, b *backend.LocalBackend, boot, hb time.Time) error {
	rows, err := a.db.ReadDB().QueryContext(ctx, `SELECT user_id,task_id,coalesce(dispatch_id,''),coalesce(backend_ref,'')
 FROM tasks WHERE is_deleted=0 AND (state='running' OR (state='queued' AND dispatch_state!='none')) ORDER BY task_seq`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []survivor
	for rows.Next() {
		var v survivor
		if err = rows.Scan(&v.uid, &v.h.TaskID, &v.h.DispatchID, &v.h.Ref); err != nil {
			return err
		}
		items = append(items, v)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	active := map[string]bool{}
	for _, v := range items {
		t, err := a.read(ctx, v.uid, v.h.TaskID)
		if err != nil {
			return err
		}
		h := v.h
		root := a.files.UserRoot(v.uid)
		if h.DispatchID != "" {
			h.RunFile = filepath.Join(root, "_internal/runs", h.DispatchID+".json")
		}
		if t.State == proto.Running && t.StartedAt != nil && h.RunFile != "" && h.Ref != "" {
			spec := backend.AttachSpec{Dir: filepath.Join(root, "home", t.Dir), Kind: t.Kind, StartedAt: *t.StartedAt}
			if t.Usage.CPUS != nil {
				spec.Usage.CPUSeconds = *t.Usage.CPUS
			}
			if t.Usage.PeakMemoryMB != nil {
				spec.Usage.PeakMB = *t.Usage.PeakMemoryMB
			}
			// If the process disappears during the identity check, read the
			// receipt afterwards. Publication always precedes shim exit.
			live := b.LiveShim(h)
			if exit, ok := b.Completed(h, spec); ok {
				end := completion(t, exit, boot, false, false, false)
				if err = a.finish(ctx, v.uid, t, end); err != nil {
					return err
				}
				if err = b.Cleanup(h); err != nil {
					return err
				}
				continue
			}
			if live {
				_, drop, e := a.cache.Inputs(ctx, v.uid, t)
				if e != nil {
					drop()
					return e
				}
				a.slots.Store(t.ID, a.Ledger.ReserveReattached(v.uid, t.Mode, t.Resources))
				v.t, v.h, v.spec, v.backend, v.drop = t, h, spec, b, drop
				if t.Parent != nil {
					if err = a.db.ReadDB().QueryRowContext(ctx, "SELECT state IN ('failed','canceled') FROM tasks WHERE task_id=?", *t.Parent).Scan(&v.cancel); err != nil {
						return err
					}
				}
				active[h.DispatchID] = true
				a.survivors = append(a.survivors, v)
				continue
			}
		}
		if h.RunFile != "" || h.Ref != "" {
			if err = b.Reap(h); err != nil {
				return err
			}
		}
		if err = a.interrupt(ctx, v.uid, t, boot, hb); err != nil {
			return err
		}
	}
	return b.SweepGroups(active)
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
