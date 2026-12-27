package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

func (a *Admission) lookup(ctx context.Context, k requestKey, hash, want string) (map[string]string, error) {
	if k.id == "" {
		return nil, nil
	}
	var endpoint, ids string
	var deleted bool
	var digest sql.NullString
	err := a.db.ReadDB().QueryRowContext(ctx, `SELECT endpoint,is_deleted,payload_sha256,task_map_json FROM idempotency_records
 WHERE user_id=? AND request_id=? AND expires_at>?`, k.uid, k.id, store.Stamp(store.Now())).Scan(&endpoint, &deleted, &digest, &ids)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if deleted {
		return nil, conflict(proto.IdempotencyDeleted, "original task deleted: "+ids)
	}
	if endpoint != want || digest.String != hash {
		return nil, conflict(proto.IdempotencyPayloadMismatch, "request_id already used with another payload or endpoint")
	}
	var m map[string]string
	if err = json.Unmarshal([]byte(ids), &m); err != nil {
		return nil, err
	}
	if len(m) == 0 || want == "tasks" && m["_"] == "" {
		return nil, errors.New("missing idempotency task ID")
	}
	return m, nil
}

// Both endpoints share the same (user, request_id) key. Only expired
// entries may be replaced, even if another writer bypassed the gate.
func recordSubmission(tx *sql.Tx, k requestKey, endpoint, hash string, ids map[string]string, now time.Time) error {
	if k.id == "" {
		return nil
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM idempotency_records WHERE user_id=? AND request_id=? AND expires_at<=?", k.uid, k.id, store.Stamp(now)); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO idempotency_records(user_id,request_id,endpoint,payload_sha256,task_map_json,recorded_at,expires_at)
 VALUES(?,?,?,?,?,?,?)`, k.uid, k.id, endpoint, hash, string(data), store.Stamp(now), store.Stamp(now.Add(24*time.Hour)))
	return err
}

func (a *Admission) read(ctx context.Context, uid, id string) (proto.Task, error) {
	return scanTask(a.db.ReadDB().QueryRowContext(ctx, taskSelect+" WHERE user_id=? AND task_id=? AND is_deleted=0", uid, id))
}

type taskRow interface{ Scan(...any) error }

func scanTask(row taskRow) (proto.Task, error) { return scanWithCredit(row, nil) }
func scanWithCredit(row taskRow, b *proto.BudgetUsage) (proto.Task, error) {
	var unsatisfied int64
	var t proto.Task
	var inputs, after, labels, quote, created string
	var params, result, started, resumed, ended *string
	var queued, run float64
	err := row.Scan(
		&t.ID, &t.Version, &t.Kind, &t.KindVersion, &t.Mode, &t.State, &t.Message, &t.Dir, &t.Log, &inputs, &params, &t.Resources.CPU, &t.Resources.MemoryMB, &t.Resources.MaxRuntimeS,
		&after, &labels, &t.Parent, &created, &started, &resumed, &ended, &quote, &queued, &run, &t.Usage.Cost, &t.Usage.CPUS, &t.Usage.PeakMemoryMB, &result, &unsatisfied)
	if err != nil {
		return t, err
	}
	for _, v := range []struct {
		data *string
		out  any
	}{{&inputs, &t.Inputs}, {&after, &t.After}, {&labels, &t.Labels}, {&quote, &t.Quote}, {result, &t.Result}} {
		if v.data != nil {
			if err = json.Unmarshal([]byte(*v.data), v.out); err != nil {
				return t, err
			}
		}
	}
	if params != nil {
		t.Params = json.RawMessage(*params)
	}
	t.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return t, err
	}
	var last *time.Time
	for _, v := range []struct {
		data *string
		out  **time.Time
	}{{started, &t.StartedAt}, {ended, &t.EndedAt}, {resumed, &last}} {
		if v.data != nil {
			stamp, e := time.Parse(time.RFC3339Nano, *v.data)
			if e != nil {
				return t, e
			}
			*v.out = &stamp
		}
	}
	now := store.Now()
	if t.State == proto.Queued {
		if unsatisfied == 0 && b != nil && !b.CanSubmit {
			t.Message = new(creditMessage(b))
		}
		queued = max(0, now.Sub(t.CreatedAt).Seconds()-run)
	}
	if t.State == proto.Running && last != nil {
		elapsed := max(0, now.Sub(*last).Seconds())
		run += elapsed
		t.Usage.Cost += elapsed * t.Quote.Price.ComputePerMin / 60
	}
	t.Usage.RunS = int64(run)
	t.Usage.QueuedS = int64(queued)
	return t, nil
}

func (a *Admission) replay(ctx context.Context, uid, id string, unlock func()) (proto.Task, error) {
	t, err := a.read(ctx, uid, id)
	if err != nil || t.Mode != proto.Call || t.State != proto.Running {
		return t, err
	}
	ch, cancel := a.Calls.Subscribe(id)
	defer cancel()
	unlock()
	t, err = a.read(ctx, uid, id)
	if err != nil || t.State != proto.Running {
		return t, err
	}
	select {
	case <-ctx.Done():
		return proto.Task{}, ctx.Err()
	case <-ch:
		t, err = a.read(ctx, uid, id)
		if err == nil && t.State == proto.Running {
			return proto.Task{}, errors.New("call completion was not persisted")
		}
		return t, err
	}
}

const taskSelect = `SELECT task_id,version,kind,kind_version,mode,state,message,dir,log,inputs_json,params_json,
 cpu,memory_mb,max_runtime_s,after_json,labels_json,parent_task_id,created_at,started_at,last_resumed_at,ended_at,quote_snapshot_json,
 acc_queued_s,acc_run_s,cost,cpu_s,peak_memory_mb,result_json,unsatisfied_deps FROM tasks`
