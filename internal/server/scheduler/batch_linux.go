package scheduler

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func batchDecodeError(err error) error {
	var child *proto.BatchChildError
	if errors.As(err, &child) {
		return childError(child.Task, reject(proto.BadRequest, err.Error()))
	}
	return reject(proto.BadRequest, err.Error())
}

func childError(name string, err error) error {
	var e *Rejection
	switch {
	case errors.As(err, &e):
	case errors.Is(err, storage.Invalid):
		e = &Rejection{proto.RequestError{Code: proto.BadRequest, Message: err.Error()}}
	case errors.Is(err, storage.Unstable):
		e = &Rejection{proto.RequestError{Code: proto.Conflict, Message: err.Error()}}
	default:
		return err
	}
	e.Task = name
	return e
}

type batchItem struct {
	name, id string
	req      proto.TaskRequest
	deps     map[string]bool
	quote    proto.QuoteSnapshot
}

// Visit dependencies first so IDs, sequence numbers and creation events
// follow the same deterministic order, independent of JSON map ordering.
func (a *Admission) planBatch(tasks map[string]proto.TaskRequest) ([]batchItem, error) {
	ids := map[string]string{}
	var items []batchItem
	var visit func(string) error
	visit = func(name string) error {
		if id, seen := ids[name]; seen {
			if id == "" {
				return reject(proto.BadRequest, "dependency cycle")
			}
			return nil
		}
		ids[name] = ""
		r := tasks[name]
		if err := a.validate(&r, false); err != nil {
			return childError(name, err)
		}
		bad := func(msg string) error { return childError(name, reject(proto.BadRequest, msg)) }
		if r.Parent != nil && strings.HasPrefix(*r.Parent, "@") {
			return bad("parent must be external")
		}
		original := r.After
		r.After = slices.Clone(original)
		for i, up := range r.After {
			if !strings.HasPrefix(up, "@") {
				continue
			}
			if _, ok := tasks[up[1:]]; !ok {
				return bad("unknown batch dependency")
			}
			if err := visit(up[1:]); err != nil {
				return err
			}
			r.After[i] = ids[up[1:]]
		}
		for key, ref := range r.Inputs {
			if !strings.HasPrefix(ref.File, "@") {
				continue
			}
			up, path, ok := strings.Cut(ref.File, "/")
			if !ok || !slices.Contains(original, up) {
				return bad("batch input requires a direct dependency")
			}
			ref.File = tasks[up[1:]].Kind + "/" + ids[up[1:]] + "/" + path
			r.Inputs[key] = ref
		}
		id, err := idgen.Task()
		if err != nil {
			return err
		}
		ids[name] = id
		items = append(items, batchItem{name: name, id: id, req: r})
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(tasks)) {
		if err := visit(name); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func (a *Admission) Batch(ctx context.Context, uid string, raw []byte) (proto.BatchTaskResponse, error) {
	var out proto.BatchTaskResponse
	rid, count, err := proto.BatchEnvelope(raw)
	if err != nil {
		return out, batchDecodeError(err)
	}
	sum, err := proto.PayloadSHA256(raw)
	if err != nil {
		return out, reject(proto.BadRequest, err.Error())
	}
	hash := hex.EncodeToString(sum[:])
	k := requestKey{uid, rid}
	defer a.gates.lock(k)()
	ids, err := a.lookup(ctx, k, hash, "tasks_batch")
	if err != nil {
		return out, err
	}
	if ids == nil {
		a.settings.RLock()
		defer a.settings.RUnlock()
		if err := checkDrain(ctx, a.db.ReadDB()); err != nil {
			return out, err
		}
		if int64(count) > a.c.Limits.Submit {
			return out, reject(proto.Unsupported, "max_batch_submit exceeded")
		}
		var r proto.BatchTaskRequest
		if err = proto.DecodeRequest(raw, &r); err != nil {
			return out, batchDecodeError(err)
		}
		items, err := a.planBatch(r.Tasks)
		if err != nil {
			return out, err
		}
		limits, err := a.userLimits(ctx, uid)
		if err != nil {
			return out, err
		}
		ids = map[string]string{}
		local := map[string]bool{}
		for _, v := range items {
			if err = checkLimits(limits, v.req.Resources); err != nil {
				return out, childError(v.name, err)
			}
			ids[v.name] = v.id
			local[v.id] = true
		}
		if err = a.db.ReadTx(ctx, func(tx *sql.Tx) error {
			if err := a.checkCredit(tx, uid, store.Now()); err != nil {
				return err
			}
			for _, v := range items {
				if _, _, err := a.relations(tx, uid, v.req, local); err != nil {
					return childError(v.name, err)
				}
			}
			return nil
		}); err != nil {
			return out, err
		}
		p, err := a.files.BeginBatch(ctx, uid)
		if err != nil {
			return out, err
		}
		defer p.Close()
		for _, v := range items {
			if err = p.AddTask(ctx, v.id, v.req, local); err != nil {
				return out, childError(v.name, err)
			}
		}
		if err = p.Seal(); err != nil {
			return out, err
		}
		if err = a.commitBatch(ctx, p, k, hash, ids, local, items); err != nil {
			return out, err
		}
		ctx = context.WithoutCancel(ctx)
		defer a.changed(uid)
	}
	out.Tasks = make(map[string]proto.Task, len(ids))
	err = a.db.ReadTx(ctx, func(tx *sql.Tx) error {
		for name, id := range ids {
			t, err := scanTask(tx.QueryRow(taskSelect+" WHERE user_id=? AND task_id=? AND is_deleted=0", uid, id))
			if errors.Is(err, sql.ErrNoRows) {
				return conflict(proto.IdempotencyDeleted, "original task deleted: "+id)
			}
			if err != nil {
				return err
			}
			out.Tasks[name] = t
		}
		return nil
	})
	return out, err
}

func (a *Admission) commitBatch(ctx context.Context, p *storage.PinStage, k requestKey, hash string, ids map[string]string, local map[string]bool, items []batchItem) error {
	uid := k.uid
	var now time.Time
	// Share one pre-transaction sample across all implicit quotes.
	mult := 1.0
	if len(a.c.Price.Tiers) > 0 {
		var cpu, memory float64
		implicit := false
		for i := range items {
			r := &items[i].req
			cpu += float64(r.Resources.CPU)
			memory += float64(r.Resources.MemoryMB)
			implicit = implicit || r.Quote == ""
		}
		if implicit {
			mult = a.projectedMultiplier(cpu, memory)
		}
	}
	return p.CommitWithEvents(ctx, func(tx *sql.Tx) error {
		now = store.Now()
		if err := checkDrain(ctx, tx); err != nil {
			return err
		}
		for i := range items {
			v := &items[i]
			deps, labels, err := a.relations(tx, uid, v.req, local)
			if err != nil {
				return childError(v.name, err)
			}
			v.deps = deps
			v.req.Labels = labels
		}
		if err := a.capacity(tx, uid, int64(len(items)), p.SnapshotBytes, now); err != nil {
			return err
		}
		if err := a.batchQuotes(tx, uid, items, now, mult); err != nil {
			return err
		}
		seq, err := reserveSeq(tx, int64(len(items)))
		if err != nil {
			return err
		}
		for i, v := range items {
			if err := insertTask(tx, uid, v.id, seq+int64(i), v.req, v.quote, now, v.deps, nil); err != nil {
				return err
			}
		}
		for _, v := range items {
			if err := insertDeps(tx, v.id, v.deps); err != nil {
				return err
			}
		}
		if err := p.Bind(tx); err != nil {
			return err
		}
		return recordSubmission(tx, k, "tasks_batch", hash, ids, now)
	}, func(tx *sql.Tx) error {
		for _, v := range items {
			if err := stateEvent(tx, uid, v.id, store.Stamp(now), nil, proto.Queued); err != nil {
				return err
			}
		}
		return nil
	})
}

func (a *Admission) batchQuotes(tx *sql.Tx, uid string, items []batchItem, now time.Time, mult float64) error {
	groups := map[string][]int{}
	for i, v := range items {
		if v.req.Quote == "" {
			q, err := a.consume(tx, uid, v.req, 1, now, mult)
			if err != nil {
				return err
			}
			items[i].quote = q
		} else {
			groups[v.req.Quote] = append(groups[v.req.Quote], i)
		}
	}
	for _, group := range groups {
		first := items[group[0]]
		for _, i := range group[1:] {
			r := items[i].req
			if r.Kind != first.req.Kind || r.Resources != first.req.Resources {
				// Compare with the actual quote before blaming either child.
				var matches bool
				f := first.req
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM quotes WHERE quote_id=? AND user_id=? AND kind=? AND cpu=? AND memory_mb=? AND max_runtime_s=?)`, f.Quote, uid, f.Kind, f.Resources.CPU, f.Resources.MemoryMB, f.Resources.MaxRuntimeS).Scan(&matches); err != nil {
					return err
				}
				name := first.name
				if matches {
					name = items[i].name
				}
				return childError(name, reject(proto.QuoteInvalid, "incompatible shared quote"))
			}
		}
		q, err := a.consume(tx, uid, first.req, int64(len(group)), now, mult)
		if err != nil {
			if len(group) == 1 {
				return childError(first.name, err)
			}
			return err
		}
		for _, i := range group {
			items[i].quote = q
		}
	}
	return nil
}
