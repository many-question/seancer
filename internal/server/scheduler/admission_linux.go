package scheduler

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

// StartService takes ownership of the reservation until terminal settlement.
// Call returns a terminal result. Neither method runs under an admission lock.
type ImmediateExecutor interface {
	Call(context.Context, proto.Task) proto.Result
	StartService(context.Context, proto.Task, *Reservation)
}

type Admission struct {
	settings       sync.RWMutex
	c              config.Config
	db             *store.Store
	files          *storage.Files
	registry       *kinds.Registry
	executor       ImmediateExecutor
	Ledger         *Ledger
	Calls          CallNotifier
	gates          gates
	tasks          gates
	changes        CallNotifier
	work           sync.WaitGroup
	wake           chan struct{}
	stop           chan struct{}
	detaching      atomic.Bool
	survivors      []survivor
	backend        backend.Backend
	cache          *storage.Cache
	slots          sync.Map
	pending        sync.Map // task ID -> terminal awaiting settlement
	SampleInterval time.Duration
	SampleHost     func() HostMetrics
	QuotaInterval  time.Duration
}

func New(c config.Config, db *store.Store, f *storage.Files, r *kinds.Registry, e ImmediateExecutor) *Admission {
	db.Configure(c)
	cache := f.NewCache(storage.UnpackLimits{Bytes: c.Retention.Unpack, Files: c.Retention.Files})
	return &Admission{c: c, db: db, files: f, registry: r, executor: e, Ledger: NewLedger(c), cache: cache}
}

func (a *Admission) Config() config.Config {
	a.settings.RLock()
	defer a.settings.RUnlock()
	return a.c
}

// Reload publishes the validated registry and HTTP routes together with the
// admission policy. Existing calls wait outside this critical section.
func (a *Admission) Reload(ctx context.Context, c config.Config, r *kinds.Registry, publish func()) error {
	a.settings.Lock()
	defer a.settings.Unlock()
	if err := a.c.Reloadable(c); err != nil {
		return err
	}
	if err := a.checkQueuedKinds(ctx, r); err != nil {
		return err
	}
	if err := a.db.Reload(ctx, c); err != nil {
		return err
	}
	a.Ledger.resize(c)
	a.files.SetUploadLimit(c.Limits.Upload)
	a.cache.SetLimits(storage.UnpackLimits{Bytes: c.Retention.Unpack, Files: c.Retention.Files})
	if b, ok := a.backend.(*backend.LocalBackend); ok {
		b.SetLimits(time.Duration(c.Backend.Grace)*time.Second, c.Backend.PidsMax)
	}
	a.c, a.registry = c, r
	publish()
	a.signal()
	return nil
}

func (a *Admission) Submit(ctx context.Context, uid string, raw []byte) (proto.Task, error) {
	var t proto.Task
	rid, err := proto.SubmissionID(raw)
	if err != nil {
		return t, reject(proto.BadRequest, err.Error())
	}
	sum, err := proto.PayloadSHA256(raw)
	if err != nil {
		return t, reject(proto.BadRequest, err.Error())
	}
	hash := hex.EncodeToString(sum[:])
	k := requestKey{uid, rid}
	unlock := a.gates.lock(k)
	defer unlock()
	old, err := a.lookup(ctx, k, hash, "tasks")
	if err != nil {
		return t, err
	}
	if old != nil {
		return a.replay(ctx, uid, old["_"], unlock)
	}

	a.settings.RLock()
	releaseConfig := sync.OnceFunc(a.settings.RUnlock)
	defer releaseConfig()
	if err = checkDrain(ctx, a.db.ReadDB()); err != nil {
		return t, err
	}
	var r proto.TaskRequest
	if err = decode(raw, &r); err != nil {
		return t, err
	}
	if err = a.validate(&r, false); err != nil {
		return t, err
	}

	if err = a.db.ReadTx(ctx, func(tx *sql.Tx) error {
		if err := a.checkCredit(tx, uid, store.Now()); err != nil {
			return err
		}
		_, _, err := a.relations(tx, uid, r, nil)
		return err
	}); err != nil {
		return t, err
	}
	id, err := idgen.Task()
	if err != nil {
		return t, err
	}
	release := a.tasks.lock(requestKey{uid, id})
	defer func() { release() }()
	slot, err := a.admit(ctx, uid, id, hash, r)
	releaseConfig()
	if err != nil {
		return t, err
	}
	unlock()
	// Acceptance survives a client disconnect.
	client := ctx
	ctx = context.WithoutCancel(ctx)
	t, err = a.read(ctx, uid, id)
	if err != nil {
		if slot != nil {
			slot.Release()
		}
		return t, err
	}
	if t.State == proto.Failed {
		return t, nil
	}
	a.changed(uid)
	if a.backend != nil {
		if slot != nil {
			a.slots.Store(id, slot)
			handoff := release
			a.work.Go(func() { a.launch(ctx, uid, t, handoff) })
			// Transfer the lock to launch until the worker is released.
			release = func() {}
			if t.Mode == proto.Call {
				return a.replay(client, uid, id, unlock)
			}
		}
		return t, nil
	}
	switch r.Mode {
	case proto.Service:
		a.executor.StartService(ctx, t, slot)
	case proto.Call:
		defer slot.Release()
		defer a.Calls.Notify(id)
		result := a.executor.Call(ctx, t)
		if err = a.finish(ctx, uid, t, terminal{result: result}); err != nil {
			return proto.Task{}, err
		}
		return a.read(ctx, uid, id)
	}
	return t, nil
}

func (a *Admission) relations(tx *sql.Tx, uid string, r proto.TaskRequest, local map[string]bool) (map[string]bool, map[string]string, error) {
	m, _ := a.registry.Lookup(r.Kind)
	if _, _, err := liveTarget(tx, uid, m.LiveTaskRead, r.Params); err != nil {
		return nil, nil, err
	}
	deps := map[string]bool{}
	labels := map[string]string{}
	ids := slices.Clone(r.After)
	if r.Parent != nil {
		if slices.Contains(ids, *r.Parent) {
			return nil, nil, reject(proto.BadRequest, "parent must not appear in after")
		}
		ids = append(ids, *r.Parent)
	}
	for _, id := range ids {
		if _, dup := deps[id]; dup || id == "" || strings.HasPrefix(id, "@") {
			return nil, nil, reject(proto.BadRequest, "invalid or duplicate task reference")
		}
		if local[id] {
			deps[id] = false
			continue
		}
		var raw string
		var state proto.State
		err := tx.QueryRow("SELECT state,labels_json FROM tasks WHERE user_id=? AND task_id=? AND is_deleted=0", uid, id).Scan(&state, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, reject(proto.BadRequest, "unknown task "+id)
		}
		if err != nil {
			return nil, nil, err
		}
		if r.Parent != nil && id == *r.Parent {
			if state != proto.Running && state != proto.Queued {
				return nil, nil, reject(proto.BadRequest, "parent must be active")
			}
			if err = json.Unmarshal([]byte(raw), &labels); err != nil {
				return nil, nil, err
			}
		} else {
			if state == proto.Failed || state == proto.Canceled {
				return nil, nil, conflict(proto.UpstreamTerminal, "upstream "+id+" is "+string(state))
			}
			deps[id] = state == proto.Succeeded
		}
	}
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, r.Labels)
	return deps, labels, nil
}

func (a *Admission) admit(ctx context.Context, uid, id, hash string, r proto.TaskRequest) (*Reservation, error) {
	limits, err := a.userLimits(ctx, uid)
	if err != nil {
		return nil, err
	}
	if err = checkLimits(limits, r.Resources); err != nil {
		return nil, err
	}
	p, err := a.files.PreparePins(ctx, uid, id, r)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	// Price before reserving this task's own resources and before the SQLite writer.
	mult := 1.0
	if r.Quote == "" {
		mult = a.projectedMultiplier(float64(r.Resources.CPU), float64(r.Resources.MemoryMB))
	}
	var slot *Reservation
	var dispatch *string
	if r.Mode != proto.Batch {
		d, err := idgen.Dispatch()
		if err != nil {
			return nil, err
		}
		dispatch = &d
		slot = a.Ledger.Reserve(uid, r.Mode, r.Resources, limits)
		if slot == nil {
			return nil, reject(proto.Busy, "insufficient capacity or service slots")
		}
	}
	err = p.Commit(ctx, func(tx *sql.Tx) error {
		now := store.Now()
		if err := checkDrain(ctx, tx); err != nil {
			return err
		}
		deps, labels, err := a.relations(tx, uid, r, nil)
		if err != nil {
			return err
		}
		if err = p.Check(tx); err != nil {
			return err
		}
		if err = a.capacity(tx, uid, 1, p.SnapshotBytes, now); err != nil {
			return err
		}
		q, err := a.consume(tx, uid, r, 1, now, mult)
		if err != nil {
			return err
		}
		r.Labels = labels
		seq, err := reserveSeq(tx, 1)
		if err != nil {
			return err
		}
		if err = insertTask(tx, uid, id, seq, r, q, now, deps, dispatch); err != nil {
			return err
		}
		if err = insertDeps(tx, id, deps); err != nil {
			return err
		}
		if err = p.Bind(tx); err != nil {
			return err
		}
		if err = recordSubmission(tx, requestKey{uid, r.RequestID}, "tasks", hash, map[string]string{"_": id}, now); err != nil {
			return err
		}
		if r.Mode != proto.Call {
			state := proto.Queued
			if r.Mode == proto.Service {
				state = proto.Running
			}
			return stateEvent(tx, uid, id, store.Stamp(now), nil, state)
		}
		return err
	})
	if err != nil && slot != nil {
		slot.Release()
		if p.Committed() {
			// No executor has received the task. Supersede the publication
			// intent before dropping the namespace lock or request gate.
			ctx = context.WithoutCancel(ctx)
			err = a.settle(ctx, p, uid, id, r.Mode, 0, terminal{result: failure(proto.SystemError, "input publication failed")})
			return nil, err
		}
	}
	return slot, err
}

func (a *Admission) capacity(tx *sql.Tx, uid string, n, snapshot int64, now time.Time) error {
	var err error
	if err = a.checkCredit(tx, uid, now); err != nil {
		return err
	}
	var active int64
	if err = tx.QueryRow(activeSQL, uid).Scan(&active); err != nil {
		return err
	}
	if n > a.c.Limits.Active-active {
		return reject(proto.Busy, "max_active_tasks reached")
	}
	var b proto.StorageUsage
	if snapshot > 0 {
		b, err = a.db.Settle(tx, uid, now)
	} else {
		b, err = a.db.Occupancy(tx, uid)
	}
	if err != nil {
		return err
	}
	if b.UsedBytes >= b.QuotaBytes || snapshot > b.QuotaBytes-b.UsedBytes {
		return reject(proto.StorageFull, "storage quota full or snapshot exceeds remaining quota")
	}
	return nil
}

// Reserve a contiguous range in the admission transaction. Keep the
// high-water mark even when historical task rows are pruned.
func reserveSeq(tx *sql.Tx, n int64) (int64, error) {
	var last int64
	err := tx.QueryRow(`INSERT INTO server_meta(meta_key,meta_value)
 VALUES('task_seq',(SELECT coalesce(max(task_seq),0)+? FROM tasks))
 ON CONFLICT(meta_key) DO UPDATE SET meta_value=meta_value+? RETURNING meta_value`, n, n).Scan(&last)
	return last - n + 1, err
}

func insertTask(tx *sql.Tx, uid, id string, seq int64, r proto.TaskRequest, q proto.QuoteSnapshot, now time.Time, deps map[string]bool, dispatch *string) error {
	state, phase := proto.Queued, "none"
	var started, message *string
	stamp := store.Stamp(now)
	if dispatch != nil {
		state, phase, started = proto.Running, "dispatching", &stamp
	}
	waiting := 0
	for _, up := range r.After {
		if !deps[up] {
			waiting++
			if message == nil {
				m := "waiting for " + up
				message = &m
			}
		}
	}
	if r.Inputs == nil {
		r.Inputs = map[string]proto.InputRef{}
	}
	if r.After == nil {
		r.After = []string{}
	}
	inputs, err := json.Marshal(r.Inputs)
	if err != nil {
		return err
	}
	labels, err := json.Marshal(r.Labels)
	if err != nil {
		return err
	}
	after, err := json.Marshal(r.After)
	if err != nil {
		return err
	}
	quote, err := json.Marshal(q)
	if err != nil {
		return err
	}
	var params *string
	if len(r.Params) > 0 {
		v := string(r.Params)
		params = &v
	}
	_, err = tx.Exec(`INSERT INTO tasks(task_id,task_seq,user_id,kind,kind_version,mode,state,dispatch_state,dispatch_id,unsatisfied_deps,message,dir,
 inputs_json,params_json,cpu,memory_mb,max_runtime_s,after_json,labels_json,parent_task_id,quote_id,quote_snapshot_json,created_at,started_at,last_resumed_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, seq, uid, r.Kind, r.KindVersion, r.Mode, state, phase, dispatch, waiting, message, r.Kind+"/"+id+"/", string(inputs), params, r.Resources.CPU, r.Resources.MemoryMB, r.Resources.MaxRuntimeS, string(after), string(labels), r.Parent, q.ID, string(quote), stamp, started, started)
	if err != nil {
		return err
	}
	if started != nil {
		_, err = tx.Exec(`INSERT INTO compute_ledger(task_id,user_id,seg_start_at,seg_end_at,run_s,compute_per_min,cost) VALUES(?,?,?,?,0,?,0)`, id, uid, stamp, stamp, q.Price.ComputePerMin)
	}
	return err
}

func insertDeps(tx *sql.Tx, id string, deps map[string]bool) error {
	for up, satisfied := range deps {
		if _, err := tx.Exec("INSERT INTO task_deps(task_id,after_task_id,satisfied) VALUES(?,?,?)", id, up, satisfied); err != nil {
			return err
		}
	}
	return nil
}

func sameVersion(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// Called under settings.Lock so no new submission can slip past validation.
func (a *Admission) checkQueuedKinds(ctx context.Context, r *kinds.Registry) error {
	rows, err := a.db.ReadDB().QueryContext(ctx, "SELECT DISTINCT kind,kind_version FROM tasks WHERE state='queued' AND is_deleted=0")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var version *string
		if err = rows.Scan(&kind, &version); err != nil {
			return err
		}
		m, ok := r.Lookup(kind)
		if !ok || !sameVersion(m.Version, version) {
			return fmt.Errorf("reload cannot remove or change the version of queued kind %q", kind)
		}
	}
	return rows.Err()
}
