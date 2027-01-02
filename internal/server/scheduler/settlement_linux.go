package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

type terminal struct {
	result          proto.Result
	canceled        bool
	expectedVersion int64
	message         string
	stop            backend.Stop
	stoppedAt       time.Time
	receipt         bool
}

func (a *Admission) finish(ctx context.Context, uid string, t proto.Task, end terminal) error {
	success := !end.canceled && end.result.Error == nil
	p, err := a.files.PrepareTerminal(ctx, uid, t.ID, success)

	if err != nil && success {
		end.result = failure(proto.SystemError, "input staging failed")
		p, err = a.files.PrepareTerminal(ctx, uid, t.ID, false)
	}
	if err != nil {
		return err
	}
	defer p.Close()
	size, err := p.OutputBytes(ctx, t.Dir)
	if err != nil {
		size = 0
		if !end.canceled {
			end.result = failure(proto.SystemError, "output settlement failed")
		}
	}
	return a.settle(ctx, p, uid, t.ID, t.Mode, size, end)
}

func failure(code proto.TaskErrorCode, msg string) proto.Result {
	return proto.Result{Verdict: proto.None, Error: &proto.TaskError{Code: code, Message: msg, Retryable: code == proto.SystemError}}
}

// CommitRelease bills the old occupancy and publishes all dependency changes
// with the terminal state. Backend operations never run inside this callback.
func (a *Admission) settle(ctx context.Context, p *storage.PinStage, uid, id string, mode proto.Mode, size int64, end terminal) error {
	var stops []string
	err := p.CommitRelease(ctx, id, func(tx *sql.Tx) error {
		now := store.Now()
		stamp := store.Stamp(now)
		state, err := a.writeTerminal(tx, uid, id, mode, size, end, now)
		if err != nil {
			return err
		}
		if state != proto.Succeeded {
			if err = p.Discard(tx); err != nil {
				return err
			}
			return cascade(tx, p, uid, []string{id}, stamp, &stops)
		}
		if err = p.Bind(tx); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE task_deps SET satisfied=1 WHERE after_task_id=? AND satisfied=0`, id); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE tasks SET unsatisfied_deps=(SELECT count(*) FROM task_deps WHERE task_id=tasks.task_id AND satisfied=0),
 message=(SELECT 'waiting for '||after_task_id FROM task_deps WHERE task_id=tasks.task_id AND satisfied=0 LIMIT 1)
 WHERE state='queued' AND task_id IN (SELECT task_id FROM task_deps WHERE after_task_id=?)`, id)
		return err
	})
	// A committed terminal result is replayable even if physical cleanup
	// needs retrying. The namespace lock fences file access until recovery.
	if p.Committed() {
		a.free(id)
		a.changed(uid)
		a.Calls.Notify(id)
		if a.backend == nil {
			return nil
		}
		for _, child := range stops {
			a.work.Go(func() { a.cancelChild(uid, child) })
		}
		return nil
	}
	return err
}

func (a *Admission) writeTerminal(tx *sql.Tx, uid, id string, mode proto.Mode, size int64, end terminal, now time.Time) (proto.State, error) {
	stamp := store.Stamp(now)
	var from proto.State
	var resumed, started *string
	var refund bool
	if err := tx.QueryRow(`UPDATE tasks SET visible_output_bytes=? WHERE task_id=? AND user_id=? AND state IN ('queued','running') AND (?=0 OR version=?)
 RETURNING state,last_resumed_at,started_at,quote_refunded=0 AND started_at IS NULL`, size, id, uid, end.expectedVersion, end.expectedVersion).Scan(&from, &resumed, &started, &refund); err != nil {
		return "", err
	}
	state, result := proto.Succeeded, end.result
	if end.canceled {
		state = proto.Canceled
		result = proto.Result{Verdict: proto.None}
	} else if result.Error == nil {
		usage, err := a.db.Occupancy(tx, uid)
		if err != nil {
			return "", err
		}
		if usage.UsedBytes > usage.QuotaBytes {
			result = failure(proto.LimitExceeded, "任务输出超出用户存储配额")
		}
	}
	if result.Error != nil {
		state = proto.Failed
		result.Verdict = proto.None
		result.Summary = nil
	} else if result.Verdict == "" {
		result.Verdict = proto.None
	}
	data, err := json.Marshal(result)
	if err != nil {
		return "", err
	}
	if started == nil && end.stop.Outcome == backend.StoppedAfterStart {
		if end.stop.StartedAt.IsZero() {
			return "", errors.New("backend omitted start time")
		}
		at := store.Stamp(end.stop.StartedAt)
		started, resumed = &at, &at
		if _, err = tx.Exec(`INSERT INTO compute_ledger(task_id,user_id,seg_start_at,seg_end_at,run_s,compute_per_min,cost)
 SELECT task_id,user_id,?,?,0,json_extract(quote_snapshot_json,'$.price.compute_per_min'),0 FROM tasks WHERE task_id=?`, at, at, id); err != nil {
			return "", err
		}
	}
	var run, cost float64
	if resumed != nil {
		start, err := time.Parse(time.RFC3339Nano, *resumed)
		if err != nil {
			return "", err
		}
		until := now
		if !end.stoppedAt.IsZero() && end.stoppedAt.Before(now) {
			until = end.stoppedAt
			if until.Before(start) {
				until = start
			}
			if until.After(now) {
				until = now
			}
		}
		if end.receipt {
			stamp = store.Stamp(until)
		}
		run = max(0, until.Sub(start).Seconds())
		if err = tx.QueryRow(`UPDATE compute_ledger SET seg_end_at=?,run_s=?,cost=?*compute_per_min/60
 WHERE task_id=? AND seg_start_at=? RETURNING cost`, store.Stamp(until), run, run, id, *resumed).Scan(&cost); err != nil {
			return "", err
		}
		if err = a.db.PostComputeCost(tx, uid, cost, now); err != nil {
			return "", err
		}
	}
	refund = refund && started == nil && end.canceled
	if refund {
		if _, err = tx.Exec("UPDATE quotes SET used_tasks=used_tasks-1 WHERE quote_id=(SELECT quote_id FROM tasks WHERE task_id=?)", id); err != nil {
			return "", err
		}
	}
	u := end.stop.Usage
	if _, err = tx.Exec(`UPDATE tasks SET state=?,version=version+1,result_json=?,ended_at=?,started_at=?,last_resumed_at=NULL,
 message=nullif(?,''),dispatch_state='none',quote_refunded=quote_refunded OR ?,
 acc_queued_s=CASE WHEN state='queued' THEN max(0,(julianday(coalesce(?,?))-julianday(created_at))*86400-acc_run_s) ELSE acc_queued_s END,
 acc_run_s=acc_run_s+?,cost=cost+?,cpu_s=max(coalesce(cpu_s,0),?),peak_memory_mb=max(coalesce(peak_memory_mb,0),?) WHERE task_id=?`,
		state, string(data), stamp, started, end.message, refund, started, stamp, run, cost, u.CPUSeconds, u.PeakMB, id); err != nil {
		return "", err
	}
	if _, err = tx.Exec("DELETE FROM task_tokens WHERE task_id=?", id); err != nil {
		return "", err
	}
	if mode != proto.Call {
		if err = stateEvent(tx, uid, id, store.Stamp(now), from, state); err != nil {
			return "", err
		}
	}
	return state, nil
}
func stateEvent(tx *sql.Tx, uid, id, stamp string, from any, to proto.State) error {
	data, err := json.Marshal(map[string]any{"from": from, "to": to})
	if err != nil {
		return err
	}
	_, err = appendEvent(tx, uid, id, stamp, "task.state", data)
	return err
}

// Only undispatched children can be settled without stopping a backend.
func cascade(tx *sql.Tx, p *storage.PinStage, uid string, roots []string, stamp string, stops *[]string) error {
	type node struct {
		id       string
		terminal bool
	}
	var queue []node
	visited := map[string]bool{}
	for _, root := range roots {
		queue = append(queue, node{root, true})
		visited[root] = true
	}
	for len(queue) > 0 {
		up := queue[0]
		queue = queue[1:]
		rows, err := tx.Query(`SELECT task_id,parent_task_id IS ?,quote_id,started_at IS NULL AND quote_refunded=0,
 state='queued' AND dispatch_state='none'
 FROM tasks WHERE user_id=? AND is_deleted=0 AND state IN ('queued','running')
 AND (parent_task_id=? OR (? AND task_id IN (SELECT task_id FROM task_deps WHERE after_task_id=?)))`, up.id, uid, up.id, up.terminal, up.id)
		if err != nil {
			return err
		}
		type child struct {
			id, quote             string
			parent, refund, ready bool
		}
		var children []child
		for rows.Next() {
			var c child
			if err = rows.Scan(&c.id, &c.parent, &c.quote, &c.refund, &c.ready); err != nil {
				rows.Close()
				return err
			}
			if !visited[c.id] && (c.ready || c.parent) {
				visited[c.id] = true
				children = append(children, c)
			}
		}
		if err = rows.Err(); err != nil {
			return err
		}
		for _, c := range children {
			queue = append(queue, node{c.id, c.ready})
			if !c.ready {
				*stops = append(*stops, c.id)
				continue
			}
			state := proto.Failed
			result := proto.Result{Verdict: proto.None, Error: &proto.TaskError{Code: proto.UpstreamFailed, Message: "依赖的上游任务 " + up.id + " 未成功完成"}}
			if c.parent {

				state = proto.Canceled
				result.Error = nil
			}
			data, err := json.Marshal(result)
			if err != nil {
				return err
			}
			if c.refund {
				if _, err = tx.Exec("UPDATE quotes SET used_tasks=used_tasks-1 WHERE quote_id=?", c.quote); err != nil {
					return err
				}
			}
			if _, err = tx.Exec(`UPDATE tasks SET state=?,version=version+1,ended_at=?,message=NULL,result_json=?,
 acc_queued_s=max(0,(julianday(?)-julianday(created_at))*86400-acc_run_s),
 quote_refunded=quote_refunded OR ? WHERE task_id=?`, state, stamp, string(data), stamp, c.refund, c.id); err != nil {
				return err
			}
			if _, err = tx.Exec("DELETE FROM task_tokens WHERE task_id=?", c.id); err != nil {
				return err
			}
			if err = p.Release(tx, c.id); err != nil {
				return err
			}
			if err = stateEvent(tx, uid, c.id, stamp, proto.Queued, state); err != nil {
				return err
			}
		}
	}
	return nil
}
