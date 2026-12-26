package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

type pinFile struct {
	Rel, Inode, SHA string
	Size            int64
}
type pin struct {
	task, key, kind, source, upstream, state, rel, entries string
	version                                                int64
	entry                                                  *string
}

// PinStage owns the user namespace from the first lookup until publication.
// Call Close on every path. Under this lock a succeeded tree cannot change
// through PUT/DELETE, so transaction-time checks need only SQL.
type PinStage struct {
	files         *Files
	root          *os.Root
	unlock        func()
	uid           string
	ops           []operation
	pins          []pin
	keep          bool
	committed     bool
	discarded     []operation
	SnapshotBytes int64
	batch         string
	snapshots     map[string]snapshotRef
}

func (s *Files) beginPins(ctx context.Context, uid string) (*PinStage, error) {
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return nil, err
	}
	r, err := s.user(uid)
	if err != nil {
		unlock()
		return nil, err
	}
	return &PinStage{files: s, root: r, uid: uid, unlock: unlock, snapshots: make(map[string]snapshotRef)}, nil
}
func (p *PinStage) Close() {
	if !p.keep {
		for _, op := range p.ops {
			removeTree(p.root, op.pinStage())
		}
	}
	if p.committed || !p.keep {
		for _, op := range p.discarded {
			removeTree(p.root, op.pinStage())
		}
	}
	if p.batch != "" && !p.keep {
		p.root.Remove("_internal/tmp/pin_" + p.batch)
	}
	p.root.Close()
	p.unlock()
}

func (p *PinStage) stage(task, kind string) (string, error) {
	if !simple(task) || kind != "" && !simple(kind) {
		return "", Invalid
	}
	id, err := idgen.Operation()
	if err != nil {
		return "", err
	}
	op := operation{ID: id, UID: p.uid, Kind: "commit_pin_stage", Target: "_internal/pinned/" + task, TaskKind: kind, Batch: p.batch}
	if kind == "" {
		op.Target += "/" + id
	}
	if err = p.root.Mkdir(op.pinStage(), 0700); err != nil {
		return "", err
	}
	p.ops = append(p.ops, op)
	return op.pinStage(), nil
}

func (p *PinStage) Seal() error {
	for i, op := range p.ops {
		fi, err := p.root.Lstat(op.pinStage())
		if err != nil {
			return err
		}
		p.ops[i].Inode = inode(fi)
		if err = syncDir(p.root, op.pinStage()); err != nil {
			return err
		}
	}
	if p.batch != "" {
		return syncDir(p.root, "_internal/tmp/pin_"+p.batch, "_internal/tmp")
	}
	return syncDir(p.root, "_internal/stage")
}

func (p *PinStage) add(ctx context.Context, dir string, v pin) error {
	if !simple(v.key) || !valid(v.source) || v.entry != nil && (!archive(v.source) || !valid(*v.entry)) {
		return Invalid
	}
	if v.state != "deferred" {
		src := "home/" + v.source
		if v.kind == "data" {
			src = "home/data/" + v.source
		}
		files, n, err := p.stageTree(ctx, src, dir+"/"+v.key, v.kind == "task_parent")
		if err != nil {
			return err
		}
		b, err := json.Marshal(files)
		if err != nil {
			return err
		}
		v.entries = string(b)
		v.rel = v.key
		if v.kind == "task_after" {
			v.rel = p.ops[len(p.ops)-1].ID + "/" + v.key
		}
		p.SnapshotBytes += n
	}
	p.pins = append(p.pins, v)
	return nil
}

func (s *Files) PreparePins(ctx context.Context, uid, task string, req proto.TaskRequest) (*PinStage, error) {
	p, err := s.beginPins(ctx, uid)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			p.Close()
		}
	}()
	if err = p.AddTask(ctx, task, req, nil); err != nil {
		return nil, err
	}
	if err = p.Seal(); err != nil {
		return nil, err
	}
	ok = true
	return p, nil
}

func (s *Files) BeginBatch(ctx context.Context, uid string) (*PinStage, error) {
	id, err := idgen.Operation()
	if err != nil {
		return nil, err
	}
	p, err := s.beginPins(ctx, uid)
	if err != nil {
		return nil, err
	}
	if err = p.root.Mkdir("_internal/tmp/pin_"+id, 0700); err != nil {
		p.Close()
		return nil, err
	}
	p.batch = id
	return p, nil
}
func (p *PinStage) AddTask(ctx context.Context, task string, req proto.TaskRequest, local map[string]bool) error {
	dir, err := p.stage(task, req.Kind)
	if err != nil {
		return err
	}
	for key, ref := range req.Inputs {
		v := pin{task: task, key: key, kind: "data", source: ref.File, entry: ref.Entry, state: "pinned"}
		if !simple(ref.File) {
			parts := strings.SplitN(ref.File, "/", 3)
			if len(parts) != 3 || !valid(ref.File) || parts[0] == "data" {
				return Invalid
			}
			v.upstream = parts[1]
			if local[v.upstream] {
				if !slices.Contains(req.After, v.upstream) {
					return Invalid
				}
				v.kind = "task_after"
				v.state = "deferred"
			} else {
				var state string
				err = p.files.db.ReadDB().QueryRowContext(ctx, "SELECT state,version FROM tasks WHERE user_id=? AND kind=? AND task_id=? AND is_deleted=0", p.uid, parts[0], v.upstream).Scan(&state, &v.version)
				if errors.Is(err, sql.ErrNoRows) {
					return Invalid
				}
				if err != nil {
					return err
				}
				switch {
				case state == "succeeded":
					v.kind = "task_succeeded"
				case state != "queued" && state != "running":
					return Invalid
				case req.Parent != nil && *req.Parent == v.upstream:
					v.kind = "task_parent"
				case slices.Contains(req.After, v.upstream):
					v.kind = "task_after"
					v.state = "deferred"
				default:
					return Invalid
				}
			}
		}
		if err = p.add(ctx, dir, v); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: missing input %q", Invalid, ref.File)
			}
			return err
		}
	}
	return nil
}

// PrepareDeferred is called after the upstream writer stops. The caller
// records success and calls Bind in the same Commit transaction. Missing
// entries remain identifiable without preventing other children from pinning.
func (s *Files) PrepareDeferred(ctx context.Context, uid, upstream string) (*PinStage, error) {
	return s.PrepareTerminal(ctx, uid, upstream, true)
}

// PrepareTerminal holds the namespace stable for the output scan and
// settlement. Failed producers never need to stage downstream links.
func (s *Files) PrepareTerminal(ctx context.Context, uid, upstream string, success bool) (*PinStage, error) {
	p, err := s.beginPins(ctx, uid)
	if !success {
		return p, err
	}
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			p.Close()
		}
	}()
	rows, err := s.db.ReadDB().QueryContext(ctx, `SELECT i.task_id,input_key,source_path,entry_relpath FROM pinned_inputs i JOIN tasks t USING(task_id)
 WHERE t.user_id=? AND t.state='queued' AND i.source_task_id=? AND pin_state='deferred' ORDER BY i.task_id`, uid, upstream)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []pin
	for rows.Next() {
		v := pin{kind: "task_after", upstream: upstream, state: "pinned"}
		if err = rows.Scan(&v.task, &v.key, &v.source, &v.entry); err != nil {
			return nil, err
		}
		pending = append(pending, v)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var task, dir string
	for _, v := range pending {
		if task != v.task {
			task = v.task
			dir, err = p.stage(task, "")
			if err != nil {
				return nil, err
			}
		}
		err = p.add(ctx, dir, v)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, Invalid) {
			v.state = "missing"
			p.pins = append(p.pins, v)
		} else if err != nil {
			return nil, err
		}
	}
	if err = p.Seal(); err != nil {
		return nil, err
	}
	ok = true
	return p, nil
}
func (p *PinStage) DeferredError(task string) error {
	for _, v := range p.pins {
		if v.task == task && v.state == "missing" {
			return fmt.Errorf("%w: missing upstream input %s", InvalidInput, v.source)
		}
	}
	return nil
}

func (p *PinStage) Check(tx *sql.Tx) error {
	for _, v := range p.pins {
		var state string
		if v.kind == "data" {
			err := tx.QueryRow(`SELECT b.fs_inode_key FROM data_files d JOIN pinned_blobs b USING(blob_id,user_id)
 WHERE d.user_id=? AND d.name=? AND b.fs_inode_key=json_extract(?,'$[0].Inode')`, p.uid, v.source, v.entries).Scan(&state)
			if errors.Is(err, sql.ErrNoRows) {
				return Invalid
			}
			if err != nil {
				return err
			}
			continue
		}
		var version int64
		err := tx.QueryRow("SELECT state,version FROM tasks WHERE user_id=? AND task_id=? AND is_deleted=0", p.uid, v.upstream).Scan(&state, &version)
		if errors.Is(err, sql.ErrNoRows) {
			return Invalid
		}
		if err != nil {
			return err
		}
		if v.state == "deferred" || v.kind == "task_parent" {
			if state != "queued" && state != "running" {
				return Invalid
			}
		} else if state != "succeeded" || v.kind == "task_succeeded" && version != v.version {
			return Invalid
		}
	}
	return nil
}

// Bind uses set operations so large directory trees don't hold the writer
// for one round trip per file. The partial inode index merges repeated pins.
func (p *PinStage) Bind(tx *sql.Tx) error {
	if err := p.Check(tx); err != nil {
		return err
	}
	for _, v := range p.pins {
		if v.entries != "" {
			_, err := tx.Exec(`INSERT INTO pinned_blobs(blob_id,user_id,fs_inode_key,size_bytes,sha256,visible_refs,active_pin_count)
 SELECT 'blob_'||lower(hex(randomblob(16))),?,value->>'Inode',value->>'Size',nullif(value->>'SHA',''),?,1
 FROM json_each(?) WHERE type='object'
 ON CONFLICT(user_id,fs_inode_key) WHERE fs_inode_key IS NOT NULL DO UPDATE SET active_pin_count=active_pin_count+1`, p.uid, v.kind != "task_parent", v.entries)
			if err != nil {
				return err
			}
		}
	}
	for _, v := range p.pins {
		if v.kind == "task_after" && v.state != "deferred" {
			res, err := tx.Exec(`UPDATE pinned_inputs SET pin_state=?,pinned_relpath=nullif(?,'') WHERE task_id=? AND input_key=? AND pin_state='deferred'`, v.state, v.rel, v.task, v.key)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return Invalid
			}
		} else {
			_, err := tx.Exec(`INSERT INTO pinned_inputs(task_id,input_key,source_kind,source_task_id,source_path,entry_relpath,is_archive,pin_state,pinned_relpath)
 VALUES(?,?,?,nullif(?,''),?,?,?,?,nullif(?,''))`, v.task, v.key, v.kind, v.upstream, v.source, v.entry, archive(v.source), v.state, v.rel)
			if err != nil {
				return err
			}
		}
	}
	for _, v := range p.pins {
		if v.entries != "" {
			_, err := tx.Exec(`INSERT INTO pinned_input_blobs(task_id,input_key,rel_entry,blob_id)
 SELECT ?,?,j.value->>'Rel',b.blob_id FROM json_each(?) j JOIN pinned_blobs b ON b.user_id=? AND b.fs_inode_key=j.value->>'Inode' WHERE j.type='object'`, v.task, v.key, v.entries, p.uid)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Commit includes the publication intents. On ambiguous COMMIT failure
// leave the stage for startup recovery, just like PUT.
func (p *PinStage) Commit(ctx context.Context, fn func(*sql.Tx) error) error {
	return p.CommitWithEvents(ctx, fn, nil)
}
func (p *PinStage) CommitWithEvents(ctx context.Context, fn, events func(*sql.Tx) error) error {
	p.committed = false
	err := p.files.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		for _, o := range p.ops {
			if err := o.record(tx); err != nil {
				return err
			}
		}
		if events != nil {
			if err := events(tx); err != nil {
				return err
			}
		}
		if p.files.checkpoint != nil {
			p.files.checkpoint("before")
		}
		p.keep = true
		return nil
	})
	if err != nil {
		return err
	}
	p.committed = true
	for _, o := range p.ops {
		if err = p.files.finish(o, p.root); err != nil {
			return err
		}
	}
	if p.batch != "" {
		p.root.Remove("_internal/tmp/pin_" + p.batch)
	}
	return nil
}

// ReleaseTaskPins joins settlement and reference removal to the caller's
// terminal update. Physical cleanup follows COMMIT under the namespace lock.
func (s *Files) ReleaseTaskPins(ctx context.Context, uid, task string, terminal func(*sql.Tx) error) error {
	if !simple(task) {
		return Invalid
	}
	p, err := s.beginPins(ctx, uid)
	if err != nil {
		return err
	}
	defer p.Close()
	return p.CommitRelease(ctx, task, terminal)
}

// CommitRelease lets a prepared deferred stage bind downstream inputs and
// release the upstream's own pins in one terminal transaction. The callback
// writes the terminal state and calls p.Bind(tx) before returning.
func (p *PinStage) CommitRelease(ctx context.Context, task string, terminal func(*sql.Tx) error) error {
	if !simple(task) {
		return Invalid
	}
	uid := p.uid
	return p.Commit(ctx, func(tx *sql.Tx) error {
		var found int
		if err := tx.QueryRow("SELECT 1 FROM tasks WHERE task_id=? AND user_id=?", task, uid).Scan(&found); err != nil {
			return err
		}
		if _, err := p.files.db.Settle(tx, uid, store.Now()); err != nil {
			return err
		}
		if terminal != nil {
			if err := terminal(tx); err != nil {
				return err
			}
		}
		return p.Release(tx, task)
	})
}

// Release adds a task's pin cleanup to this transaction (including cascades).
func (p *PinStage) Release(tx *sql.Tx, task string) error {
	if !simple(task) {
		return Invalid
	}
	id, err := idgen.Operation()
	if err != nil {
		return err
	}
	o := operation{ID: id, UID: p.uid, Kind: "commit_pin_stage", Target: "_internal/pinned/" + task, Release: true}
	p.ops = append(p.ops, o)
	if _, err := tx.Exec(`UPDATE pinned_blobs SET active_pin_count=active_pin_count-x.n FROM
 (SELECT blob_id,count(*) n FROM pinned_input_blobs WHERE task_id=? GROUP BY blob_id) x WHERE pinned_blobs.blob_id=x.blob_id`, task); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM pinned_input_blobs WHERE task_id=?", task); err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM pinned_inputs WHERE task_id=?", task)
	return err
}

// Committed distinguishes publication failures from transaction errors.
func (p *PinStage) Committed() bool { return p.committed }

// Discard replaces unpublished pins with release intents. The original
// intent stays recoverable until the failure settlement commits.
func (p *PinStage) Discard(tx *sql.Tx) error {
	// Deferred stages have no durable intent yet. Only failed admission
	// publication has an earlier committed operation to supersede.
	if p.keep {
		for _, op := range p.ops {
			if _, err := tx.Exec("DELETE FROM pending_fs_ops WHERE op_id=?", op.ID); err != nil {
				return err
			}
		}
	}
	p.discarded = p.ops
	p.ops = nil
	return nil
}

// OutputBytes counts each visible inode once under the namespace lock.
func (p *PinStage) OutputBytes(ctx context.Context, dir string) (int64, error) {
	seen := map[string]bool{}
	var total int64
	err := walkOutputs(ctx, p.root, "home/"+strings.TrimSuffix(dir, "/"), "", func(_ string, info fs.FileInfo) error {
		key := inode(info)
		if !seen[key] {
			seen[key] = true
			total += info.Size()
		}
		return nil
	})
	return total, err
}
