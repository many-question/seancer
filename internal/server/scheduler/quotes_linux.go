package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

type Rejection struct{ proto.RequestError }

func (e *Rejection) Error() string { return e.Message }
func reject(code proto.ErrorCode, msg string) error {
	return &Rejection{proto.RequestError{Code: code, Message: msg}}
}
func conflict(reason proto.ConflictReason, msg string) error {
	return &Rejection{proto.RequestError{Code: proto.Conflict, Message: msg, Reason: reason}}
}

func (a *Admission) validate(r *proto.TaskRequest, quote bool) error {
	if r.Mode == "" {
		r.Mode = proto.Batch
	}
	v, e := a.registry.Validate(*r, a.c.Resources, quote)
	if e != nil {
		return &Rejection{*e}
	}
	r.KindVersion = v
	if b := a.c.Backend; b.Type == "local" && (r.Resources.CPU > b.CPU || r.Resources.MemoryMB > b.Memory) {
		return reject(proto.Unsupported, "resources exceed local capacity")
	}
	l := a.c.Limits.Batch
	switch r.Mode {
	case proto.Service:
		l = a.c.Limits.Service.Resource
	case proto.Call:
		l = a.c.Limits.Call
	}
	if r.Resources.CPU > l.CPU || r.Resources.MemoryMB > l.MemoryMB || r.Resources.MaxRuntimeS > l.MaxRuntimeS {
		return reject(proto.Unsupported, "resources exceed "+string(r.Mode)+" limits")
	}
	return nil
}
func decode(raw []byte, v any) error {
	err := proto.DecodeRequest(raw, v)
	if err != nil {
		return reject(proto.BadRequest, err.Error())
	}
	return nil
}

const activeSQL = `SELECT count(*) FROM tasks WHERE user_id=? AND state IN ('queued','running') AND is_deleted=0`

func (a *Admission) Quote(ctx context.Context, uid string, raw []byte) (proto.Quote, error) {
	var r proto.QuoteRequest
	var q proto.Quote
	if err := decode(raw, &r); err != nil {
		return q, err
	}
	if err := a.validate(&r.TaskRequest, true); err != nil {
		return q, err
	}
	count := int64(1)
	if r.Count != nil {
		count = min(*r.Count, a.c.Quotes.Max)
	}
	q.Kind, q.KindVersion, q.Mode, q.Resources = r.Kind, r.KindVersion, r.Mode, r.Resources
	q.StartNow = a.Ledger.CanStartNow(uid, r.Mode, r.Resources)
	err := a.db.WriteTx(ctx, func(tx *sql.Tx) error {
		var n int64
		if err := tx.QueryRow(activeSQL, uid).Scan(&n); err != nil {
			return err
		}
		q.StartNow = q.StartNow && n < a.c.Limits.Active
		if q.StartNow && r.Mode == proto.Batch {
			if err := tx.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM tasks WHERE " + readySQL + ")").Scan(&q.StartNow); err != nil {
				return err
			}
		}
		var err error
		q.QuoteSnapshot, err = a.issue(tx, uid, r.TaskRequest, count, 0, store.Now())
		return err
	})
	return q, err
}

func (a *Admission) issue(tx *sql.Tx, uid string, r proto.TaskRequest, count, used int64, now time.Time) (proto.QuoteSnapshot, error) {
	var q proto.QuoteSnapshot
	id, err := idgen.Quote()
	if err != nil {
		return q, err
	}
	q.ID = id
	q.MaxTasks = count
	q.ExpiresAt = now.Add(time.Duration(a.c.Quotes.TTL) * time.Second)
	p := a.c.Price
	q.Price = proto.ComputePrice{Unit: p.Unit, ComputePerMin: p.CPU*float64(r.Resources.CPU) + p.Memory*float64(r.Resources.MemoryMB)/1024}
	_, err = tx.Exec(`INSERT INTO quotes(quote_id,user_id,kind,kind_version,mode,cpu,memory_mb,max_runtime_s,max_tasks,used_tasks,price_unit,compute_per_min,created_at,expires_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, uid, r.Kind, r.KindVersion, r.Mode, r.Resources.CPU, r.Resources.MemoryMB, r.Resources.MaxRuntimeS, count, used, q.Price.Unit, q.Price.ComputePerMin, store.Stamp(now), store.Stamp(q.ExpiresAt))
	return q, err
}
func (a *Admission) consume(tx *sql.Tx, uid string, r proto.TaskRequest, count int64, now time.Time) (proto.QuoteSnapshot, error) {
	if r.Quote == "" {
		return a.issue(tx, uid, r, a.c.Quotes.Implicit, 1, now)
	}
	q := proto.QuoteSnapshot{ID: r.Quote}
	var expiry string
	err := tx.QueryRow(`UPDATE quotes SET used_tasks=used_tasks+? WHERE quote_id=? AND user_id=? AND expires_at>? AND used_tasks<=max_tasks-?
 AND kind=? AND kind_version IS ? AND mode=? AND cpu=? AND memory_mb=? AND max_runtime_s=?
 RETURNING expires_at,max_tasks,price_unit,compute_per_min`, count, r.Quote, uid, store.Stamp(now), count, r.Kind, r.KindVersion, r.Mode, r.Resources.CPU, r.Resources.MemoryMB, r.Resources.MaxRuntimeS).Scan(&expiry, &q.MaxTasks, &q.Price.Unit, &q.Price.ComputePerMin)
	if errors.Is(err, sql.ErrNoRows) {
		return q, reject(proto.QuoteInvalid, "quote unavailable, expired, exhausted or incompatible with task")
	}
	if err == nil {
		q.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiry)
	}
	return q, err
}
