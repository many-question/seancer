package scheduler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

const readySQL = `is_deleted=0 AND state='queued' AND unsatisfied_deps=0 AND dispatch_state='none'`

// Filter oversized tasks before choosing each user's FIFO head. External
// backends may accept jobs beyond local capacity, as in admission.
const eligibleSQL = `SELECT task_seq,user_id,task_id,cpu,memory_mb,
 coalesce(max_cpu,?1) AS cpu_limit,coalesce(max_memory_mb,?2) AS mem_limit
 FROM tasks JOIN users USING(user_id) WHERE ` + readySQL + `
 AND (?4 OR (cpu<=?5 AND memory_mb<=?6))
 AND (coalesce(max_cpu,?1)=0 OR cpu<=coalesce(max_cpu,?1))
 AND (coalesce(max_memory_mb,?2)=0 OR memory_mb<=coalesce(max_memory_mb,?2))
 AND NOT EXISTS(SELECT 1 FROM pending_fs_ops p WHERE p.user_id=tasks.user_id)`

func (a *Admission) Start(b backend.Backend) {
	a.backend = b
	a.wake = make(chan struct{}, 1)
	a.stop = make(chan struct{})

	if a.SampleInterval <= 0 {
		a.SampleInterval = 500 * time.Millisecond
	}
	// Make all handles cancellable before a finishing parent can cascade.
	runs := make([]backend.Run, len(a.survivors))
	for i, v := range a.survivors {
		runs[i] = v.backend.Attach(v.h, v.spec)
	}
	for i, v := range a.survivors {
		a.work.Go(func() { defer v.drop(); a.monitor(v.uid, v.t, v.spec.Dir, runs[i]) })
		if v.cancel {
			a.work.Go(func() { a.cancelChild(v.uid, v.t.ID) })
		}
	}
	a.survivors = nil
	a.work.Go(a.schedule)
	a.work.Go(a.patrol)
	a.signal()
}
func (a *Admission) Detach() {
	a.detaching.Store(true)
	a.Close()
}

func (a *Admission) Close() {
	close(a.stop)
	a.work.Wait()
}
func (a *Admission) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}
func (a *Admission) changed(uid string) { a.changes.Notify(uid); a.signal() }
func (a *Admission) CreditChanged(uid string) {
	if uid == "" {
		a.signal()
	} else {
		a.changed(uid)
	}
}
func (a *Admission) free(id string) {
	if slot, ok := a.slots.LoadAndDelete(id); ok {
		slot.(*Reservation).Release()
		a.signal()
	}
}

func (a *Admission) schedule() {
	var last string
	for {
		select {
		case <-a.stop:
			return
		case <-a.wake:
		}
		for {
			select {
			case <-a.stop:
				return
			default:
			}
			uid, id, err := a.next(last)
			if err != nil {
				log.Printf("ready queue: %v", err)
				break
			}
			if id == "" {
				break
			}
			if a.detaching.Load() {
				a.free(id)
				return
			}
			last = uid
			a.dispatch(uid, id)
		}
	}
}

// Consider only each user's FIFO head. Start after the last served user,
// wrapping once and skipping users whose head does not fit.
func (a *Admission) next(last string) (string, string, error) {
	var uid, id string
	a.settings.RLock()
	defer a.settings.RUnlock()
	var slot *Reservation
	err := a.db.ReadTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		id, err = a.readyHead(tx, last, func(user string, r proto.Resources, limits store.UserLimits) bool {
			uid = user
			slot = a.Ledger.Reserve(user, proto.Batch, r, limits)
			return slot != nil
		})
		return err
	})
	if slot != nil {
		if err != nil {
			slot.Release()
		} else {
			a.slots.Store(id, slot)
		}
	}
	return uid, id, err
}

// Both Quote and next invoke readyHead from read snapshots so any ledger
// check preserves the read-only -> ledger ordering and never runs in a writer.
func (a *Admission) readyHead(tx *sql.Tx, last string, take func(string, proto.Resources, store.UserLimits) bool) (string, error) {
	now := store.Now()
	rows, err := tx.Query(`WITH eligible AS (`+eligibleSQL+`)
 SELECT user_id,task_id,cpu,memory_mb,cpu_limit,mem_limit FROM eligible
 WHERE task_seq IN (SELECT min(task_seq) FROM eligible GROUP BY user_id)
 ORDER BY user_id<=?3,user_id`, a.c.Limits.MaxUserCPU, a.c.Limits.MaxUserMemoryMB, last, a.c.Backend.Type != "local", a.c.Backend.CPU, a.c.Backend.Memory)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var uid, id string
		var r proto.Resources
		var limits store.UserLimits
		if err = rows.Scan(&uid, &id, &r.CPU, &r.MemoryMB, &limits.CPU, &limits.MemoryMB); err != nil {
			return "", err
		}
		b, err := a.db.Wallet(tx, uid, now)
		if err != nil {
			return "", err
		}
		if b != nil && !b.CanSubmit {
			continue
		}
		if take == nil || take(uid, r, limits) {
			return id, nil
		}
	}
	return "", rows.Err()
}
func (a *Admission) dispatch(uid, id string) {
	ctx := context.Background()
	unlock := a.tasks.lock(requestKey{uid, id})
	d, err := idgen.Dispatch()
	if err == nil {
		err = a.db.WriteTx(ctx, func(tx *sql.Tx) error {
			if err := a.checkCredit(tx, uid, store.Now()); err != nil {
				return err
			}
			return tx.QueryRow("UPDATE tasks SET dispatch_state='dispatching',dispatch_id=? WHERE task_id=? AND "+readySQL+" RETURNING task_id", d, id).Scan(&id)
		})
	}
	if err != nil {
		unlock()
		a.free(id)
		var rejection *Rejection
		if !errors.Is(err, sql.ErrNoRows) && !errors.As(err, &rejection) {
			log.Printf("claim %s: %v", id, err)
		}
		return
	}
	t, err := a.read(ctx, uid, id)
	if err != nil {
		unlock()
		a.free(id)
		log.Printf("load %s: %v", id, err)
		return
	}
	a.launch(ctx, uid, t, unlock)
}

func (a *Admission) handle(ctx context.Context, uid, id string) (backend.Handle, error) {
	h := backend.Handle{TaskID: id}
	err := a.db.ReadDB().QueryRowContext(ctx, `SELECT coalesce(dispatch_id,''),coalesce(backend_ref,'') FROM tasks WHERE task_id=? AND dispatch_state!='none'`, id).Scan(&h.DispatchID, &h.Ref)
	h.RunFile = filepath.Join(a.files.UserRoot(uid), "_internal/runs", h.DispatchID+".json")
	return h, err
}

// The task gate is held from claim (or immediate admission) through release.
func (a *Admission) launch(ctx context.Context, uid string, t proto.Task, unlock func()) {
	defer unlock()
	h, err := a.handle(ctx, uid, t.ID)
	dir := filepath.Join(a.files.UserRoot(uid), "home", t.Dir)
	var inputs map[string]string
	var drop func()
	if err == nil {
		inputs, drop, err = a.cache.Inputs(ctx, uid, t)
	}
	if err == nil {
		err = kinds.PrepareWorkspace(dir, t)
	}
	a.settings.RLock()
	m, ok := a.registry.Lookup(t.Kind)
	internalURL := a.c.Server.InternalURL
	a.settings.RUnlock()
	mismatch := !ok || !sameVersion(m.Version, t.KindVersion)
	if err == nil && mismatch {
		err = errors.New("queued kind version unavailable")
	} else if err == nil && m.GrantTaskToken && internalURL == "" {
		err = errors.New("missing internal_url")
	}
	var token string
	if m.GrantTaskToken {
		var raw [32]byte
		rand.Read(raw[:])
		token = "stk_" + hex.EncodeToString(raw[:])
	}
	entries := map[string]string{}
	for key, ref := range t.Inputs {
		if ref.Entry != nil {
			entries[key] = *ref.Entry
		}
	}
	var run backend.Run
	env := m.EnvList()
	if err == nil && m.LiveTaskRead != nil {
		var live []string
		live, err = a.liveEnv(ctx, uid, m.LiveTaskRead, t.Params)
		env = append(env, live...)
	}
	if err == nil {
		// Pinned inputs lose their filenames, and SEANCER_INPUTS points at
		// the selected archive entry. Preserve both hints for external tools.
		if m.AdapterDir != "" && len(t.Inputs) != 0 {
			refs, _ := json.Marshal(t.Inputs)
			env = append(env, "SEANCER_INPUT_REFS="+string(refs))
		}
		var deadline time.Time
		if t.StartedAt != nil {
			deadline = t.StartedAt.Add(time.Duration(t.Resources.MaxRuntimeS) * time.Second)
		}
		run, err = a.backend.Start(backend.Spec{
			Deadline: deadline,
			Kind:     t.Kind, Mode: t.Mode, Sandbox: m.RequiresSandbox, Exec: m.Exec, Env: env, AdapterDir: m.AdapterDir,
			Token: token, URL: internalURL, TaskID: t.ID, DispatchID: h.DispatchID,
			Dir: dir, RunFile: h.RunFile, Resources: t.Resources, Inputs: inputs, Entries: entries,
		})
	}
	if err == nil {
		err = a.markRunning(ctx, uid, &t, run.Handle, token)
		if err != nil {
			run.Release(false)
			<-run.Done
			a.backend.Cleanup(run.Handle)
		} else {
			a.changes.Notify(uid)
			if err = run.Release(true); err == nil {
				a.work.Go(func() { defer drop(); a.monitor(uid, t, dir, run) })
				return
			}
			<-run.Done
			a.backend.Cleanup(run.Handle)
		}
	}
	if drop != nil {
		drop()
	}
	result := failure(proto.SystemError, "workspace or process startup failed")
	if mismatch {
		result = failure(proto.SystemError, "queued kind version unavailable")
	} else if errors.Is(err, storage.InvalidInput) {
		result = failure(proto.InvalidInput, "missing or invalid input, live target or archive")
	} else {
		log.Printf("start %s: %v", t.ID, err)
	}
	if err = a.finish(ctx, uid, t, terminal{result: result}); err != nil {
		log.Printf("start settlement %s: %v", t.ID, err)
		a.Calls.Notify(t.ID)
	}
	a.free(t.ID)
}

func (a *Admission) markRunning(ctx context.Context, uid string, t *proto.Task, h backend.Handle, token string) error {
	return a.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if t.State == proto.Queued {
			now := store.Now()
			stamp := store.Stamp(now)
			t.StartedAt = &now
			if _, err := tx.Exec(`UPDATE tasks SET state='running',version=version+1,started_at=?,last_resumed_at=?,acc_queued_s=? WHERE task_id=?`, stamp, stamp, max(0, now.Sub(t.CreatedAt).Seconds()), t.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO compute_ledger(task_id,user_id,seg_start_at,seg_end_at,run_s,compute_per_min,cost) VALUES(?,?,?,?,0,?,0)`, t.ID, uid, stamp, stamp, t.Quote.Price.ComputePerMin); err != nil {
				return err
			}
			if err := stateEvent(tx, uid, t.ID, stamp, proto.Queued, proto.Running); err != nil {
				return err
			}
		}
		if token != "" {
			if err := store.IssueToken(tx, uid, t.ID, token); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE tasks SET dispatch_state='dispatched',backend_ref=?,log=?,message=? WHERE task_id=?`, h.Ref, t.Dir+t.Kind+".log", t.Kind+" started", t.ID)
		return err
	})
}

func (a *Admission) progress(t proto.Task, dir string, h backend.Handle) bool {
	u := a.backend.SampleUsage(h)
	msg := t.Kind + " started"
	if f, err := kinds.OpenLog(filepath.Join(dir, t.Kind+".log")); err == nil {
		var data [256]byte
		if info, err := f.Stat(); err == nil {
			n, _ := f.ReadAt(data[:], max(0, info.Size()-256))
			if line := strings.TrimSpace(string(data[:n])); line != "" {
				msg = line[strings.LastIndexByte(line, '\n')+1:]
			}
		}
		f.Close()
	}
	msg = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, msg)
	err := a.db.WriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET message=?,cpu_s=max(coalesce(cpu_s,0),?),peak_memory_mb=max(coalesce(peak_memory_mb,0),?) WHERE task_id=? AND state='running'", msg, u.CPUSeconds, u.PeakMB, t.ID)
		return err
	})
	if err != nil {
		log.Printf("progress %s: %v", t.ID, err)
	}
	return u.OOM || u.PeakMB > t.Resources.MemoryMB
}

func (a *Admission) monitor(uid string, t proto.Task, dir string, run backend.Run) {
	ctx := context.Background()
	deadline := t.StartedAt.Add(time.Duration(t.Resources.MaxRuntimeS) * time.Second)
	// Do not interrupt a local worker flushing after the shim's TERM.
	// Keep a watchdog for a stuck shim. Other backends retain the original timer.
	if run.TimeoutGrace > 0 {
		deadline = deadline.Add(run.TimeoutGrace + 250*time.Millisecond)
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	tick := time.NewTicker(a.SampleInterval)
	defer tick.Stop()
	var exit backend.Exit
	var timeout, shutdown, over bool
watch:
	for {
		select {
		case exit = <-run.Done:
			break watch
		case <-a.stop:
			if a.detaching.Load() {
				return
			}
			shutdown = true
			break watch
		case <-timer.C:
			timeout = true
			break watch
		case <-tick.C:
			if a.progress(t, dir, run.Handle) {
				over = true
				break watch
			}
		}
	}
	if a.detaching.Load() && (timeout || over) {
		return
	}
	stoppedAt := store.Now()
	key := requestKey{uid, t.ID}
	if timeout || shutdown || over {
		unlock := a.tasks.lock(key)
		stop := a.backend.Cancel(run.Handle, backend.Unconditional)
		unlock()
		if stop.Outcome == backend.Uncertain {
			log.Printf("cannot confirm stop %s", t.ID)
		}
		exit = <-run.Done
		stoppedAt = store.Now()
	}
	end := completion(t, exit, stoppedAt, timeout, shutdown, over)
	// Retry only settlement. A concurrent cancellation may already have committed.
	a.pending.Store(t.ID, end)
	defer a.pending.Delete(t.ID)
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		unlock := a.tasks.lock(key)
		current, err := a.read(ctx, uid, t.ID)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		} else if err == nil && current.State == proto.Running {
			err = a.finish(ctx, uid, t, end)
		}
		unlock()
		if err == nil {
			break
		}
		log.Printf("finish %s: %v", t.ID, err)
		select {
		case <-a.stop:
			return
		case <-time.After(delay):
		}
	}
	if err := a.backend.Cleanup(run.Handle); err != nil {
		log.Printf("cleanup %s: %v", t.ID, err)
	}
}

type Mismatch struct {
	Task proto.Task
	Want int64
}

func (m *Mismatch) Error() string {
	return fmt.Sprintf("current version %d differs from if_version=%d", m.Task.Version, m.Want)
}

func (a *Admission) cancelChild(uid, id string) {
	if _, err := a.Change(context.Background(), uid, id, 0, false); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("cancel child %s: %v", id, err)
	}
}

func (a *Admission) Change(ctx context.Context, uid, id string, version int64, del bool) (proto.Task, error) {
	defer a.tasks.lock(requestKey{uid, id})()
	t, err := a.read(ctx, uid, id)
	if err != nil {
		return t, err
	}
	if version != 0 && version != t.Version {
		return t, &Mismatch{t, version}
	}
	active := t.State == proto.Queued || t.State == proto.Running
	if del {
		if active {
			return t, storage.Active
		}
		err = a.files.DeleteTask(ctx, uid, t.Dir)
		if err == nil {
			a.changes.Notify(uid)
		}
		return t, err
	}
	if !active {
		return t, nil
	}
	ctx = context.WithoutCancel(ctx)
	end, err := a.stopTask(ctx, uid, t, version)
	if err != nil {
		return t, err
	}
	if err = a.finish(ctx, uid, t, end); err != nil {
		latest, e := a.read(ctx, uid, id)
		if e == nil && latest.Version != t.Version {
			if version != 0 {
				return latest, &Mismatch{latest, version}
			}
			return latest, nil
		}
		return t, err
	}
	return a.read(ctx, uid, id)
}

func (a *Admission) stopTask(ctx context.Context, uid string, t proto.Task, version int64) (terminal, error) {
	if v, ok := a.pending.Load(t.ID); ok {
		end := v.(terminal)
		end.expectedVersion = version
		return end, nil
	}
	h, err := a.handle(ctx, uid, t.ID)
	end := terminal{canceled: true, expectedVersion: version}
	if err == nil && a.backend != nil {
		cond := backend.Unconditional
		if t.StartedAt == nil && version != 0 {
			cond = backend.OnlyIfUnstarted
		}
		end.stop = a.backend.Cancel(h, cond)
		end.stoppedAt = store.Now()
		if end.stop.Outcome != backend.StoppedAfterStart && end.stop.Outcome != backend.WithdrawnUnstarted {
			return end, errors.New("backend could not confirm withdrawal")
		}
	} else if !errors.Is(err, sql.ErrNoRows) || t.State == proto.Running {
		return end, errors.New("missing backend handle")
	}
	return end, nil
}

// Use the same settlement rules for a child, an adopted shim and an offline receipt.
func completion(t proto.Task, exit backend.Exit, stoppedAt time.Time, timeout, shutdown, over bool) terminal {
	if !exit.FinishedAt.IsZero() {
		stoppedAt = exit.FinishedAt
		if stoppedAt.Before(*t.StartedAt) {
			stoppedAt = *t.StartedAt
		}
		if now := store.Now(); stoppedAt.After(now) {
			stoppedAt = now
		}
		timeout = !stoppedAt.Before(t.StartedAt.Add(time.Duration(t.Resources.MaxRuntimeS) * time.Second))
	}
	timeout = timeout || exit.TimedOut
	end := terminal{result: exit.Result, stop: backend.Stop{Usage: exit.Usage}, stoppedAt: stoppedAt, receipt: !exit.FinishedAt.IsZero()}
	switch {
	case shutdown:
		end.canceled = true
	case over || exit.Usage.OOM || exit.Usage.PeakMB > t.Resources.MemoryMB:
		end.result = failure(proto.LimitExceeded, "memory limit exceeded")
	case timeout && t.Mode == proto.Service:
		end.result = proto.Result{Verdict: proto.None}
		end.message = "已到达运行时间上限"
	case timeout:
		end.result = failure(proto.LimitExceeded, "runtime limit exceeded")
	case exit.Err != nil:
		end.result = failure(proto.SystemError, t.Kind+" worker failed")
	}
	return end
}
