package storage

import (
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func TestCrashTaskFS(t *testing.T) {
	ctx := t.Context()
	up := "up"
	input := proto.TaskRequest{Parent: &up, Inputs: map[string]proto.InputRef{"a": {File: "echo/up/tree/a"}}}
	if root := os.Getenv("SEANCER_TASK_CRASH_ROOT"); root != "" {
		f := openTest(t, root)
		uid := os.Getenv("UID_TEST")
		f.checkpoint = func(point string) {
			if point == os.Getenv("POINT") {
				must(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
			}
		}
		switch os.Getenv("ACTION") {
		case "clear":
			must(t, f.Delete(ctx, uid, "echo/up/"))
		case "delete":
			must(t, f.DeleteTask(ctx, uid, "echo/up/"))
		case "pin":
			pinFixture{Files: f, uid: uid, t: t}.bind("one", input)
		case "release":
			must(t, f.ReleaseTaskPins(ctx, uid, "one", nil))
		}
		t.Fatal("missed checkpoint")
	}
	for _, action := range []string{"clear", "delete", "pin", "release"} {
		for _, point := range []string{"before", "after"} {
			t.Run(action+"-"+point, func(t *testing.T) {
				pins := action == "pin" || action == "release"
				state := "succeeded"
				if pins {
					state = "running"
				}
				p := newPins(t, state)
				path := p.home + "/echo/up/tree/a"
				must(t, os.WriteFile(path, []byte("abc"), 0600))
				if !pins {
					must(t, p.db.WriteTx(ctx, func(tx *sql.Tx) error {
						_, err := tx.Exec("UPDATE tasks SET visible_output_bytes=3 WHERE task_id='up'")
						return err
					}))
				}
				if action == "release" {
					p.bind("one", input)
				}
				root := p.root
				must(t, p.db.Close())
				cmd := exec.Command(os.Args[0], "-test.run=^TestCrashTaskFS$")
				cmd.Env = append(os.Environ(), "SEANCER_TASK_CRASH_ROOT="+root, "UID_TEST="+p.uid, "ACTION="+action, "POINT="+point)
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("%v %s", err, out)
				}
				p.Files = openTest(t, root)
				var n int
				must(t, p.db.ReadDB().QueryRow("SELECT count(*) FROM pending_fs_ops").Scan(&n))
				if (n > 0) != (point == "after") {
					t.Fatal("intent count", n)
				}
				data, err := os.ReadFile(path)
				must(t, err)
				if string(data) != "abc" {
					t.Fatal("source changed before rename")
				}
				must(t, p.Recover(ctx))
				must(t, p.Recover(ctx))
				must(t, p.Sweep(ctx, p.uid, time.Now()))
				if pins {
					path = filepath.Join(p.internal, "pinned/one/a")
					if (action == "pin") == (point == "after") {
						p.check(3, 1, 1)
					} else {
						p.check(0, 0, 0)
					}
				} else if point == "after" {
					p.check(0, 0, 0)
					var deleted bool
					must(t, p.db.ReadDB().QueryRow("SELECT is_deleted FROM tasks WHERE task_id='up'").Scan(&deleted))
					_, err = os.Stat(p.home + "/echo/up")
					if deleted != (action == "delete") || os.IsNotExist(err) != deleted {
						t.Fatal(deleted, err)
					}
				} else {
					p.check(3, 0, 0)
				}
				data, err = os.ReadFile(path)
				present := point == "before"
				if action == "pin" {
					present = !present
				}
				if present && (err != nil || string(data) != "abc") || !present && !os.IsNotExist(err) {
					t.Fatal(path, err, string(data))
				}
			})
		}
	}
}
