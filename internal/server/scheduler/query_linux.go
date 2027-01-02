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

func (a *Admission) List(ctx context.Context, uid string, r proto.ListTasksRequest) (proto.ListTasksResponse, error) {
	out := proto.ListTasksResponse{Items: []proto.Task{}}
	err := a.db.ReadTx(ctx, func(tx *sql.Tx) error {
		q := taskSelect + " WHERE user_id=? AND is_deleted=0"
		args := []any{uid}
		if r.Before != "" {
			var seq int64
			err := tx.QueryRow("SELECT task_seq FROM tasks WHERE user_id=? AND task_id=?", uid, r.Before).Scan(&seq)
			if errors.Is(err, sql.ErrNoRows) {
				return reject(proto.BadRequest, "unknown before cursor")
			}
			if err != nil {
				return err
			}
			q += " AND task_seq<?"
			args = append(args, seq)
		}
		for field, value := range map[string]string{"state": string(r.State), "mode": string(r.Mode), "kind": r.Kind, "parent_task_id": r.Parent} {
			if value != "" {
				q += " AND " + field + "=?"
				args = append(args, value)
			}
		}
		for k, v := range r.Labels {
			q += " AND EXISTS (SELECT 1 FROM json_each(labels_json) WHERE key=? AND value=?)"
			args = append(args, k, v)
		}
		b, err := a.db.Wallet(tx, uid, store.Now())
		if err != nil {
			return err
		}
		rows, err := tx.Query(q+" ORDER BY task_seq DESC LIMIT ?", append(args, r.Limit+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Items) == r.Limit {
				out.Truncated = true
				break
			}
			t, err := scanWithCredit(rows, b)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, t)
		}
		return rows.Err()
	})
	return out, err
}

// Subscribe before each snapshot. No transaction survives the read callback.
func (a *Admission) wait(ctx context.Context, uid string, seconds int64, read func() (bool, error)) error {
	if seconds == 0 {
		_, err := read()
		return err
	}
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	for {
		ch, unsubscribe := a.changes.Subscribe(uid)
		done, err := read()
		if done || err != nil {
			unsubscribe()
			return err
		}
		select {
		case <-ctx.Done():
			unsubscribe()
			return ctx.Err()
		case <-timer.C:
			unsubscribe()
			_, err = read()
			return err
		case <-ch:
			unsubscribe()
		}
	}
}
func (a *Admission) Get(ctx context.Context, uid string, r proto.GetTaskRequest) (t proto.Task, err error) {
	err = a.wait(ctx, uid, r.WaitS, func() (bool, error) {
		var e error
		if !a.db.Managed && !a.db.CurrentBudget().Enabled() {
			t, e = a.read(ctx, uid, r.ID)
		} else {
			e = a.db.ReadTx(ctx, func(tx *sql.Tx) error {
				b, err := a.db.Wallet(tx, uid, store.Now())
				if err != nil {
					return err
				}
				t, err = scanWithCredit(tx.QueryRow(taskSelect+" WHERE user_id=? AND task_id=? AND is_deleted=0", uid, r.ID), b)
				return err
			})
		}
		return t.State != proto.Queued && (r.Until == "started" || t.State != proto.Running), e
	})
	return
}
func checkTask(tx *sql.Tx, uid, id string) error {
	if id == "" {
		return nil
	}
	var found int
	return tx.QueryRow("SELECT 1 FROM tasks WHERE user_id=? AND task_id=? AND is_deleted=0", uid, id).Scan(&found)
}
func (a *Admission) Events(ctx context.Context, uid string, r proto.EventsRequest) (out proto.EventsResponse, err error) {
	err = a.wait(ctx, uid, r.WaitS, func() (bool, error) {
		out = proto.EventsResponse{Items: []proto.Event{}}
		e := a.db.ReadTx(ctx, func(tx *sql.Tx) error {
			if err := checkTask(tx, uid, r.Task); err != nil {
				return err
			}
			var first int64
			if err := tx.QueryRow("SELECT event_min_seq,event_last_seq FROM users WHERE user_id=?", uid).Scan(&first, &out.LastSeq); err != nil {
				return err
			}
			if r.After == nil {
				return nil
			}
			out.Gap = *r.After < first-1
			rows, err := tx.Query(`SELECT seq,time,coalesce(task_id,''),type,data_json FROM task_events WHERE user_id=? AND seq>? AND (?='' OR task_id=?) ORDER BY seq`, uid, *r.After, r.Task, r.Task)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var v proto.Event
				var stamp, data string
				if err = rows.Scan(&v.Seq, &stamp, &v.Task, &v.Type, &data); err != nil {
					return err
				}
				if v.Time, err = time.Parse(time.RFC3339Nano, stamp); err != nil {
					return err
				}
				v.Data = json.RawMessage(data)
				out.Items = append(out.Items, v)
			}
			return rows.Err()
		})
		return r.After == nil || out.Gap || len(out.Items) > 0, e
	})
	return
}
func (a *Admission) Publish(ctx context.Context, uid string, raw []byte) (proto.Event, error) {
	var r proto.PublishEventRequest
	var v proto.Event
	if err := decode(raw, &r); err != nil {
		return v, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(r.Extensions) > 0 || fields["task"] != nil && r.Task == "" {
		return v, reject(proto.BadRequest, "unexpected event field or empty task")
	}
	data, err := json.Marshal(r.Data)
	if err != nil || len(data) > proto.MaxEventDataBytes {
		return v, reject(proto.BadRequest, "event data exceeds 64 KiB")
	}
	v.Type, v.Task, v.Data = r.Type, r.Task, data
	err = a.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkTask(tx, uid, v.Task); err != nil {
			return err
		}
		v.Time = store.Now()
		var err error
		v.Seq, err = appendEvent(tx, uid, v.Task, store.Stamp(v.Time), v.Type, v.Data)
		return err
	})
	if err == nil {
		a.changes.Notify(uid)
	}
	return v, err
}

func appendEvent(tx *sql.Tx, uid, id, stamp, kind string, data []byte) (int64, error) {
	var seq int64
	if err := tx.QueryRow("UPDATE users SET event_last_seq=event_last_seq+1 WHERE user_id=? RETURNING event_last_seq", uid).Scan(&seq); err != nil {
		return 0, err
	}
	_, err := tx.Exec(`INSERT INTO task_events(user_id,seq,time,task_id,type,data_json) VALUES(?,?,?,nullif(?,''),?,?)`, uid, seq, stamp, id, kind, string(data))
	return seq, err
}
