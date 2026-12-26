package storage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

type pinFixture struct {
	*Files
	uid, home, internal string
	t                   *testing.T
}

func newPins(t *testing.T, state string) pinFixture {
	root := t.TempDir()
	s := openTest(t, root)
	uid, err := s.db.CreateUser(t.Context(), "alice", nil, s.Prepare)
	must(t, err)
	base := filepath.Join(root, "users", uid)
	p := pinFixture{s, uid, base + "/home", base + "/_internal", t}
	must(t, os.MkdirAll(p.home+"/echo/up/tree", 0700))
	must(t, s.db.WriteTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO quotes(quote_id,user_id,kind,mode,cpu,memory_mb,max_runtime_s,max_tasks,price_unit,compute_per_min,created_at,expires_at)
 VALUES('q',?,'echo','batch',1,1,1,3,'CNY',0,'','')`, uid)
		if err != nil {
			return err
		}
		for i, id := range []string{"up", "one", "two"} {
			st := "queued"
			if i == 0 {
				st = state
			}
			_, err = tx.Exec(`INSERT INTO tasks(task_id,task_seq,user_id,kind,mode,state,dir,cpu,memory_mb,max_runtime_s,quote_id,quote_snapshot_json,created_at)
 VALUES(?,?,?,'echo','batch',?,?,1,1,1,'q','{}','')`, id, i, uid, st, "echo/"+id+"/")
			if err != nil {
				return err
			}
		}
		return nil
	}))
	return p
}
func (p pinFixture) prepare(id string, r proto.TaskRequest) *PinStage {
	p.t.Helper()
	r.Kind = "echo"
	stage, err := p.PreparePins(p.t.Context(), p.uid, id, r)
	must(p.t, err)
	return stage
}
func (p pinFixture) bind(id string, r proto.TaskRequest) {
	p.t.Helper()
	stage := p.prepare(id, r)
	defer stage.Close()
	must(p.t, stage.Commit(p.t.Context(), func(tx *sql.Tx) error {
		if _, err := p.db.Settle(tx, p.uid, store.Now()); err != nil {
			return err
		}
		return stage.Bind(tx)
	}))
}
func (p pinFixture) check(used, blobs, refs int) {
	p.t.Helper()
	u, err := p.db.Usage(p.t.Context(), p.uid, nil)
	must(p.t, err)
	var n, k int
	must(p.t, p.db.ReadDB().QueryRow("SELECT count(*),coalesce(sum(active_pin_count),0) FROM pinned_blobs").Scan(&n, &k))
	if u.Storage.UsedBytes != int64(used) || n != blobs || k != refs {
		p.t.Fatalf("used=%d blobs=%d refs=%d", u.Storage.UsedBytes, n, k)
	}
}
func TestHardlinks(t *testing.T) {
	p := newPins(t, "succeeded")
	ctx := t.Context()
	_, _, err := p.Put(ctx, p.uid, "a", strings.NewReader("abc"))
	must(t, err)
	must(t, os.WriteFile(p.home+"/echo/up/tree/file", []byte("1234"), 0600))
	must(t, p.db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET visible_output_bytes=4 WHERE task_id='up'")
		return err
	}))
	req := proto.TaskRequest{Inputs: map[string]proto.InputRef{"a": {File: "a"}, "dir": {File: "echo/up/tree"}, "direct": {File: "echo/up/tree/file"}}}
	p.bind("one", req)
	p.bind("two", req)
	p.check(7, 2, 6)
	for name, src := range map[string]string{"a": "data/a", "dir/file": "echo/up/tree/file", "direct": "echo/up/tree/file"} {
		a, err := os.Stat(p.home + "/" + src)
		must(t, err)
		b, err := os.Stat(p.internal + "/pinned/one/" + name)
		must(t, err)
		if !os.SameFile(a, b) {
			t.Fatal(name)
		}
	}
	must(t, p.Delete(ctx, p.uid, "a"))
	must(t, p.Delete(ctx, p.uid, "echo/up/"))
	p.check(7, 2, 6)
	must(t, p.ReleaseTaskPins(ctx, p.uid, "one", nil))
	p.check(7, 2, 3)
	must(t, p.ReleaseTaskPins(ctx, p.uid, "two", nil))
	p.check(0, 0, 0)
}
func TestParentSnapshot(t *testing.T) {
	p := newPins(t, "running")
	src := p.home + "/echo/up/tree/file"
	f, err := os.Create(src)
	must(t, err)
	defer f.Close()
	_, err = f.WriteString("original")
	must(t, err)
	up := "up"
	r := proto.TaskRequest{Kind: "echo", Parent: &up, Inputs: map[string]proto.InputRef{"dir": {File: "echo/up/tree"}, "single": {File: "echo/up/tree/file"}}}
	p.bind("one", r)
	_, err = f.WriteAt([]byte("modified"), 0)
	must(t, err)
	dst := p.internal + "/pinned/one/dir/file"
	b, err := os.ReadFile(dst)
	must(t, err)
	fi, err := os.Stat(dst)
	must(t, err)
	if string(b) != "original" || fi.Mode().Perm() != 0444 {
		t.Fatal(string(b), fi)
	}
	p.check(8, 1, 2)
	must(t, p.ReleaseTaskPins(t.Context(), p.uid, "one", nil))
	p.check(0, 0, 0)
	var charged int
	must(t, p.db.ReadDB().QueryRow("SELECT max(used_bytes) FROM storage_ledger").Scan(&charged))
	if charged != 8 {
		t.Fatal(charged)
	}
	delete(r.Inputs, "single")
	p.checkpoint = func(point string) {
		if point == "snapshot" {
			must(t, os.WriteFile(p.home+"/echo/up/tree/added", nil, 0600))
		}
	}
	if _, err = p.PreparePins(t.Context(), p.uid, "two", r); !errors.Is(err, Unstable) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(p.internal + "/stage")
	must(t, err)
	if len(entries) != 0 {
		t.Fatal(entries)
	}
}
func TestFallback(t *testing.T) {
	root := t.TempDir()
	must(t, os.WriteFile(root+"/a", []byte("abc"), 0600))
	r, err := os.OpenRoot(root)
	must(t, err)
	defer r.Close()
	m, err := manifest(t.Context(), r, "a")
	must(t, err)
	sum, err := snapshot(r, "a", "copy", m[0], func(*os.File, *os.File) error { return syscall.EOPNOTSUPP })
	must(t, err)
	if sum != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(sum)
	}
}
func TestPinRecovery(t *testing.T) {
	p := newPins(t, "running")
	ctx := t.Context()
	up := "up"
	must(t, os.WriteFile(p.home+"/echo/up/tree/a", []byte("123"), 0600))
	crash := func(fn func()) {
		t.Helper()
		p.checkpoint = func(point string) {
			if point == "after" {
				panic("crash")
			}
		}
		defer func() {
			p.checkpoint = nil
			if recover() != "crash" {
				t.Fatal("checkpoint missed")
			}
			must(t, p.Recover(ctx))
			must(t, p.Sweep(ctx, p.uid, time.Now()))
		}()
		fn()
	}
	crash(func() {
		p.bind("one", proto.TaskRequest{Parent: &up, Inputs: map[string]proto.InputRef{"a": {File: "echo/up/tree/a"}}})
	})
	p.check(3, 1, 1)
	if _, err := os.Stat(p.internal + "/pinned/one/a"); err != nil {
		t.Fatal(err)
	}
	crash(func() { must(t, p.ReleaseTaskPins(ctx, p.uid, "one", nil)) })
	p.check(0, 0, 0)
}

func TestDeleteReadOnlyOutputs(t *testing.T) {
	for _, tc := range []string{"single", "clear", "recover", "recover-clear", "moved-clear"} {
		t.Run(tc, func(t *testing.T) {
			p := newPins(t, "succeeded")
			ctx := t.Context()
			dir := p.home + "/echo/up/tree"
			must(t, os.WriteFile(dir+"/a", []byte("abc"), 0400))
			must(t, os.Chmod(dir, 0555))
			must(t, os.Chmod(filepath.Dir(dir), 0555))
			t.Cleanup(func() { os.Chmod(filepath.Dir(dir), 0700); os.Chmod(dir, 0700) })
			must(t, p.db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE tasks SET visible_output_bytes=3 WHERE task_id='up'")
				return err
			}))
			path := "echo/up/tree/a"
			if strings.HasSuffix(tc, "clear") {
				path = "echo/up/"
			}
			parent := p.home + "/echo"
			if tc == "moved-clear" {
				must(t, os.Chmod(parent, 0555))
				t.Cleanup(func() { os.Chmod(parent, 0700) })
			}
			if strings.HasPrefix(tc, "recover") || tc == "moved-clear" {
				func() {
					p.checkpoint = func(point string) {
						if point == "after" {
							panic("crash")
						}
					}
					defer func() {
						p.checkpoint = nil
						if recover() != "crash" {
							t.Fatal("commit not reached")
						}
					}()
					must(t, p.Delete(ctx, p.uid, path))
				}()
				must(t, os.Chmod(dir, 0555))
				must(t, os.Chmod(filepath.Dir(dir), 0555))
				if tc == "moved-clear" {
					var id string
					must(t, p.db.ReadDB().QueryRow("SELECT op_id FROM pending_fs_ops").Scan(&id))
					must(t, os.Chmod(parent, 0700))
					must(t, os.Chmod(parent+"/up", 0700))
					must(t, os.Rename(parent+"/up", p.internal+"/trash/"+id))
					must(t, os.Chmod(parent, 0555))
				}
				must(t, p.Recover(ctx))
				must(t, p.Recover(ctx))
				if tc == "moved-clear" {
					fi, err := os.Stat(parent)
					must(t, err)
					if fi.Mode().Perm() != 0555 {
						t.Fatal(fi.Mode())
					}
					files, err := os.ReadDir(parent + "/up")
					must(t, err)
					if len(files) != 0 {
						t.Fatal(files)
					}
				}
			} else {
				must(t, p.Delete(ctx, p.uid, path))
			}
			p.check(0, 0, 0)
			if _, err := os.Stat(dir + "/a"); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			must(t, p.Sweep(ctx, p.uid, time.Now()))
			entries, err := os.ReadDir(p.internal + "/trash")
			must(t, err)
			if len(entries) != 0 {
				t.Fatal(entries)
			}
		})
	}
}

func TestDeleteOutputAliases(t *testing.T) {
	for _, tc := range []string{"plain", "pinned", "clear"} {
		t.Run(tc, func(t *testing.T) {
			p := newPins(t, "succeeded")
			ctx := t.Context()
			dir := p.home + "/echo/up/"
			must(t, os.WriteFile(dir+"a", []byte("abc"), 0600))
			must(t, os.Link(dir+"a", dir+"tree/b"))
			must(t, p.db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE tasks SET visible_output_bytes=3 WHERE task_id='up'")
				return err
			}))
			pinned := tc != "plain"
			if pinned {
				p.bind("one", proto.TaskRequest{Inputs: map[string]proto.InputRef{"a": {File: "echo/up/a"}}})
			}
			check := func(visible, used int64, refs int) {
				t.Helper()
				u, err := p.db.Usage(ctx, p.uid, nil)
				must(t, err)
				var n int
				must(t, p.db.ReadDB().QueryRow("SELECT coalesce(sum(visible_refs),0) FROM pinned_blobs").Scan(&n))
				if u.Storage.TasksBytes != visible || u.Storage.UsedBytes != used || n != refs {
					t.Fatal(u.Storage, n)
				}
			}
			if tc == "clear" {
				must(t, p.Delete(ctx, p.uid, "echo/up/"))
			} else {
				must(t, p.Delete(ctx, p.uid, "echo/up/a"))
				if pinned {
					check(3, 3, 1)
				} else {
					check(3, 3, 0)
				}
				b, err := os.ReadFile(dir + "tree/b")
				must(t, err)
				if string(b) != "abc" {
					t.Fatal(string(b))
				}
				must(t, p.Delete(ctx, p.uid, "echo/up/tree/b"))
			}
			if pinned {
				check(0, 3, 0)
				must(t, p.ReleaseTaskPins(ctx, p.uid, "one", nil))
			}
			check(0, 0, 0)
		})
	}
}

func TestSharedDataOutputs(t *testing.T) {
	for _, action := range []string{"aliases", "clear", "pinned-aliases", "pinned-clear", "pinned-data", "pinned-other-task"} {
		t.Run(action, func(t *testing.T) {
			p := newPins(t, "succeeded")
			ctx := t.Context()
			_, _, err := p.Put(ctx, p.uid, "source", strings.NewReader("abc"))
			must(t, err)
			src := p.home + "/data/source"
			for _, name := range []string{"a", "tree/b"} {
				must(t, os.Link(src, p.home+"/echo/up/"+name))
			}
			other := action == "pinned-other-task"
			if other {
				must(t, os.Mkdir(p.home+"/echo/two", 0700))
				must(t, os.Link(src, p.home+"/echo/two/c"))
			}
			must(t, p.db.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE tasks SET state='succeeded',visible_output_bytes=3 WHERE task_id='up' OR (task_id='two' AND ?)", other)
				return err
			}))
			pins := 0
			if strings.HasPrefix(action, "pinned") {
				p.bind("one", proto.TaskRequest{Inputs: map[string]proto.InputRef{"a": {File: "source"}}})
				pins = 1
			}
			if action == "pinned-data" || other {
				must(t, p.Delete(ctx, p.uid, "source"))
				src = p.home + "/echo/up/a"
				if other {
					must(t, p.Delete(ctx, p.uid, "echo/up/"))
					src = p.home + "/echo/two/c"
				}
			} else if strings.HasSuffix(action, "clear") {
				must(t, p.Delete(ctx, p.uid, "echo/up/"))
			} else {
				must(t, p.Delete(ctx, p.uid, "echo/up/a"))
				p.check(6, 1, pins)
				must(t, p.Delete(ctx, p.uid, "echo/up/tree/b"))
			}
			p.check(3, 1, pins)
			var refs int
			must(t, p.db.ReadDB().QueryRow("SELECT visible_refs FROM pinned_blobs").Scan(&refs))
			b, err := os.ReadFile(src)
			must(t, err)
			if refs != 1 || string(b) != "abc" {
				t.Fatal(refs, string(b))
			}
		})
	}
}

func TestReleaseWithPendingTrash(t *testing.T) {
	p := newPins(t, "running")
	ctx := t.Context()
	up := "up"
	must(t, os.WriteFile(p.home+"/echo/up/tree/a", []byte("abc"), 0600))
	p.bind("one", proto.TaskRequest{Parent: &up, Inputs: map[string]proto.InputRef{"a": {File: "echo/up/tree/a"}}})
	must(t, os.WriteFile(p.internal+"/trash/previous", nil, 0600))
	must(t, p.ReleaseTaskPins(ctx, p.uid, "one", nil))
	p.check(0, 1, 0)
	entries, err := os.ReadDir(p.internal + "/trash")
	must(t, err)
	if len(entries) != 2 {
		t.Fatal(entries)
	}
	must(t, p.Sweep(ctx, p.uid, time.Now()))
	p.check(0, 0, 0)
}
