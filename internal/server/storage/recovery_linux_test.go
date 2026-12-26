package storage

import (
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/server/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openTest(t *testing.T, root string) *Files {
	db, err := store.Open(t.Context(), filepath.Join(root, "db.sqlite"), 100, 1)
	must(t, err)
	t.Cleanup(func() { db.Close() })
	f := New(db, root, 20)
	must(t, f.Identity())
	return f
}

func TestCrash(t *testing.T) {
	ctx := t.Context()
	if root := os.Getenv("SEANCER_CRASH_TEST_ROOT"); root != "" {
		f := openTest(t, root)
		f.checkpoint = func(point string) {
			if point == os.Getenv("POINT") {
				must(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
			}
		}
		uid := os.Getenv("UID_TEST")
		if os.Getenv("ACTION") == "delete" {
			must(t, f.Delete(ctx, uid, "a"))
		} else {
			_, _, err := f.Put(ctx, uid, "a", strings.NewReader("replacement"))
			must(t, err)
		}
		t.Fatal("checkpoint not reached")
	}
	for _, tc := range []struct{ action, point, want string }{{"put", "before", "old"}, {"put", "after", "replacement"}, {"put", "renamed", "replacement"}, {"delete", "before", "old"}, {"delete", "after", ""}, {"delete", "renamed", ""}} {
		t.Run(tc.action+"-"+tc.point, func(t *testing.T) {
			root := t.TempDir()
			f := openTest(t, root)
			uid, err := f.db.CreateUser(ctx, "a", nil, f.Prepare)
			must(t, err)
			_, _, err = f.Put(ctx, uid, "a", strings.NewReader("old"))
			must(t, err)
			must(t, f.db.Close())
			cmd := exec.Command(os.Args[0], "-test.run=^TestCrash$")
			cmd.Env = append(os.Environ(), "SEANCER_CRASH_TEST_ROOT="+root, "UID_TEST="+uid, "POINT="+tc.point, "ACTION="+tc.action)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("%v %s", err, out)
			}
			f = openTest(t, root)
			path := filepath.Join(root, "users", uid)
			target := filepath.Join(path, "home/data/a")
			if tc.point != "renamed" {
				data, err := os.ReadFile(target)
				must(t, err)
				if string(data) != "old" {
					t.Fatal("premature target change")
				}
			}
			var pending int
			must(t, f.db.ReadDB().QueryRow("SELECT count(*) FROM pending_fs_ops").Scan(&pending))
			if (tc.point == "before") != (pending == 0) {
				t.Fatal("wrong journal state", pending)
			}
			must(t, f.Recover(ctx))
			must(t, f.Recover(ctx))
			data, err := os.ReadFile(target)
			if tc.want == "" {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
			} else {
				must(t, err)
			}
			if string(data) != tc.want {
				t.Fatal(string(data))
			}
			u, err := f.db.Usage(ctx, uid, nil)
			must(t, err)
			if u.Storage.UsedBytes != int64(len(tc.want)) {
				t.Fatal(u)
			}
			must(t, f.Sweep(ctx, uid, time.Now()))
			for _, dir := range []string{"tmp", "stage", "trash"} {
				entries, err := os.ReadDir(filepath.Join(path, "_internal", dir))
				must(t, err)
				if len(entries) != 0 {
					t.Fatal(dir, entries)
				}
			}
		})
	}
}

func TestFailedReplayDoesNotSweep(t *testing.T) {
	f := openTest(t, t.TempDir())
	ctx := t.Context()
	uid, err := f.db.CreateUser(ctx, "user", nil, f.Prepare)
	must(t, err)
	r, err := f.user(uid)
	must(t, err)
	defer r.Close()
	must(t, r.WriteFile("_internal/tmp/keep", []byte("x"), 0600))
	must(t, f.db.WriteTx(ctx, func(tx *sql.Tx) error {
		return (operation{ID: "lost", UID: uid, Kind: "put_replace", Target: "home/data/a", Inode: "1:2"}).record(tx)
	}))
	if f.Recover(ctx) == nil {
		t.Fatal("accepted missing stage and target")
	}
	_, err = r.Stat("_internal/tmp/keep")
	must(t, err)
}

func TestIdentityMismatch(t *testing.T) {
	f := openTest(t, t.TempDir())
	f.db.InstanceID = "different"
	if f.Identity() == nil {
		t.Fatal("accepted mismatched identity")
	}
}

func TestSweepDuringUpload(t *testing.T) {
	ctx := t.Context()
	f := openTest(t, t.TempDir())
	uid, err := f.db.CreateUser(ctx, "upload", nil, f.Prepare)
	must(t, err)
	reader, writer := io.Pipe()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		defer reader.Close()
		_, _, err := f.Put(ctx, uid, "active", reader)
		done <- err
	}()
	_, err = writer.Write([]byte("abc"))
	must(t, err)
	// A future cutoff makes even this live stage appear stale.
	must(t, f.Sweep(ctx, uid, time.Now().Add(time.Hour)))
	must(t, writer.Close())
	must(t, <-done)
}
