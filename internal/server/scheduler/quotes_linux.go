package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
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

func (a *Admission) userLimits(ctx context.Context, uid string) (store.UserLimits, error) {
	return a.db.UserLimits(ctx, uid, store.UserLimits{CPU: a.c.Limits.MaxUserCPU, MemoryMB: a.c.Limits.MaxUserMemoryMB})
}
func checkLimits(l store.UserLimits, r proto.Resources) error {
	if l.CPU > 0 && r.CPU > l.CPU || l.MemoryMB > 0 && r.MemoryMB > l.MemoryMB {
		return reject(proto.Unsupported, "resources exceed user limits")
	}
	return nil
}

func creditMessage(b *proto.BudgetUsage) string {
	if b.NextRefillAt.IsZero() {
		return "waiting for compute credit: gateway sync unavailable"
	}
	return fmt.Sprintf("waiting for compute credit: balance %.6f %s, next refill %.6f at %s", b.Balance, b.Unit, b.RefillAmount, store.Stamp(b.NextRefillAt))
}
func (a *Admission) checkCredit(tx *sql.Tx, uid string, now time.Time) error {
	b, err := a.db.Wallet(tx, uid, now)
	if err != nil {
		return err
	}
	if b != nil && !b.CanSubmit {
		return reject(proto.Busy, creditMessage(b))
	}
	return nil
}

const activeSQL = `SELECT count(*) FROM tasks WHERE user_id=? AND state IN ('queued','running') AND is_deleted=0`

func checkDrain(ctx context.Context, q store.DrainReader) error {
	d, err := store.ReadDrain(ctx, q)
	if err != nil || !d.Draining {
		return err
	}
	msg := "server is draining"
	if d.Reason != "" {
		msg += ": " + d.Reason
	}
	return reject(proto.Busy, msg)
}

func (a *Admission) Quote(ctx context.Context, uid string, raw []byte) (proto.Quote, error) {
	var r proto.QuoteRequest
	var q proto.Quote
	a.settings.RLock()
	defer a.settings.RUnlock()
	if err := checkDrain(ctx, a.db.ReadDB()); err != nil {
		return q, err
	}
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
	limits, err := a.userLimits(ctx, uid)
	if err != nil {
		return q, err
	}
	if err = checkLimits(limits, r.Resources); err != nil {
		return q, err
	}
	q.StartNow = a.Ledger.CanStartNow(uid, r.Mode, r.Resources, limits)
	if a.db.Managed || a.db.CurrentBudget().Enabled() || q.StartNow && r.Mode == proto.Batch {
		if err = a.db.ReadTx(ctx, func(tx *sql.Tx) error {
			if err := a.checkCredit(tx, uid, store.Now()); err != nil {
				return err
			}
			if q.StartNow && r.Mode == proto.Batch {
				head, err := a.readyHead(tx, "", func(u string, res proto.Resources, l store.UserLimits) bool {
					return u == uid || a.Ledger.CanStartNow(u, proto.Batch, res, l)
				})
				q.StartNow = head == ""
				return err
			}
			return nil
		}); err != nil {
			return q, err
		}
	}
	mult := a.projectedMultiplier(float64(r.Resources.CPU)*float64(count), float64(r.Resources.MemoryMB)*float64(count))
	if len(a.c.Price.Tiers) > 0 {
		q.PriceMultiplier = mult
	}
	err = a.db.WriteTx(ctx, func(tx *sql.Tx) error {
		now := store.Now()
		if err := checkDrain(ctx, tx); err != nil {
			return err
		}
		if err := a.checkCredit(tx, uid, now); err != nil {
			return err
		}
		var n int64
		if err := tx.QueryRow(activeSQL, uid).Scan(&n); err != nil {
			return err
		}
		q.StartNow = q.StartNow && n < a.c.Limits.Active
		var err error
		q.QuoteSnapshot, err = a.issue(tx, uid, r.TaskRequest, count, 0, now, mult)
		return err
	})
	return q, err
}

func (a *Admission) issue(tx *sql.Tx, uid string, r proto.TaskRequest, count, used int64, now time.Time, mult float64) (proto.QuoteSnapshot, error) {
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
	if mult != 1 {
		q.Price.ComputePerMin = math.Round(q.Price.ComputePerMin*mult*1e6) / 1e6
	}
	_, err = tx.Exec(`INSERT INTO quotes(quote_id,user_id,kind,kind_version,mode,cpu,memory_mb,max_runtime_s,max_tasks,used_tasks,price_unit,compute_per_min,created_at,expires_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, uid, r.Kind, r.KindVersion, r.Mode, r.Resources.CPU, r.Resources.MemoryMB, r.Resources.MaxRuntimeS, count, used, q.Price.Unit, q.Price.ComputePerMin, store.Stamp(now), store.Stamp(q.ExpiresAt))
	return q, err
}
func (a *Admission) consume(tx *sql.Tx, uid string, r proto.TaskRequest, count int64, now time.Time, mult float64) (proto.QuoteSnapshot, error) {
	if r.Quote == "" {
		return a.issue(tx, uid, r, a.c.Quotes.Implicit, 1, now, mult)
	}
	q := proto.QuoteSnapshot{ID: r.Quote}
	var expiry string
	err := tx.QueryRow(`UPDATE quotes SET used_tasks=used_tasks+? WHERE quote_id=? AND user_id=? AND expires_at>? AND used_tasks<=max_tasks-?
 AND price_unit=? AND kind=? AND kind_version IS ? AND mode=? AND cpu=? AND memory_mb=? AND max_runtime_s=?
 RETURNING expires_at,max_tasks,price_unit,compute_per_min`, count, r.Quote, uid, store.Stamp(now), count, a.c.Price.Unit, r.Kind, r.KindVersion, r.Mode, r.Resources.CPU, r.Resources.MemoryMB, r.Resources.MaxRuntimeS).Scan(&expiry, &q.MaxTasks, &q.Price.Unit, &q.Price.ComputePerMin)
	if errors.Is(err, sql.ErrNoRows) {
		return q, reject(proto.QuoteInvalid, "quote unavailable, expired, exhausted or incompatible with task")
	}
	if err == nil {
		q.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiry)
	}
	return q, err
}

func (a *Admission) Info(ctx context.Context, u store.User) (proto.Info, error) {
	a.settings.RLock()
	defer a.settings.RUnlock()
	info := a.c.Info(a.db.InstanceID, u.Name, u.Quota)
	limits, err := a.userLimits(ctx, u.ID)
	if err != nil {
		return info, err
	}
	capacity, available := a.Ledger.snapshot(u.ID, limits)
	if limits.CPU > 0 || limits.MemoryMB > 0 {
		info.UserCapacity = &available
		info.Limits.MaxUserCPU, info.Limits.MaxUserMemoryMB = limits.CPU, limits.MemoryMB
		for _, v := range []*proto.Resources{info.Limits.Call, info.Limits.Batch, &info.Limits.Service.Resources} {
			if limits.CPU > 0 {
				v.CPU = min(v.CPU, limits.CPU)
			}
			if limits.MemoryMB > 0 {
				v.MemoryMB = min(v.MemoryMB, limits.MemoryMB)
			}
		}
	}
	info.Capacity = new(publicCapacity(capacity))
	if len(a.c.Price.Tiers) > 0 {
		host := a.SampleHostMetrics()
		info.HostLoad = host.Load
		info.Price.Multiplier = a.priceMultiplierFor(capacity, host)
	} else {
		info.HostLoad = HostLoad()
	}
	d, err := store.ReadDrain(ctx, a.db.ReadDB())
	info.Draining, info.DrainReason = d.Draining, d.Reason
	return info, err
}
