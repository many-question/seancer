package scheduler

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	_ "modernc.org/sqlite"
)

func TestLiveTarget(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE tasks(user_id,task_id,kind,state,is_deleted);
 INSERT INTO tasks VALUES ('aa','tsk_1','sim.spectre','running',0)`)
	if err != nil {
		t.Fatal(err)
	}
	spec := &kinds.LiveTaskRead{Param: "live_task", AllowedKinds: []string{"sim.spectre"}}
	for _, tc := range []struct {
		uid, kind, state string
		deleted          int
		ok               bool
	}{
		{"aa", "sim.spectre", "running", 0, true}, {"aa", "sim.spectre", "succeeded", 0, true},
		{"bb", "sim.spectre", "running", 0, false}, {"aa", "echo", "running", 0, false},
		{"aa", "sim.spectre", "queued", 0, false}, {"aa", "sim.spectre", "failed", 0, false},
		{"aa", "sim.spectre", "canceled", 0, false}, {"aa", "sim.spectre", "running", 1, false},
	} {
		if _, err := tx.Exec("UPDATE tasks SET kind=?,state=?,is_deleted=?", tc.kind, tc.state, tc.deleted); err != nil {
			t.Fatal(err)
		}
		dir, state, err := liveTarget(tx, tc.uid, spec, []byte(`{"live_task":"tsk_1"}`))
		var rejection *Rejection
		if tc.ok {
			if err != nil || dir != "sim.spectre/tsk_1" || string(state) != tc.state {
				t.Fatal(tc, dir, state, err)
			}
		} else if !errors.As(err, &rejection) || rejection.Code != proto.BadRequest {
			t.Fatal(tc, err)
		}
	}
}

func TestLiveDirectory(t *testing.T) {
	home := t.TempDir()
	spec := &kinds.LiveTaskRead{Subpath: "raw", FallbackSubpath: "raw0"}
	target := "sim.spectre/tsk_1"
	dir := filepath.Join(home, target)
	if _, err := liveDirectory(home, target, spec); err == nil {
		t.Fatal("missing task")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if p, err := liveDirectory(home, target, spec); err != nil || p != dir+"/raw" {
		t.Fatal(p, err)
	}
	want := func(suffix string) {
		t.Helper()
		p, e := liveDirectory(home, target, spec)
		if e != nil || p != dir+suffix {
			t.Fatal(p, e)
		}
	}
	if err := os.Symlink(t.TempDir(), dir+"/raw0"); err != nil {
		t.Fatal(err)
	}
	if _, err := liveDirectory(home, target, spec); !errors.Is(err, storage.InvalidInput) {
		t.Fatal(err)
	}
	if err := os.Remove(dir + "/raw0"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir+"/raw0", 0700); err != nil {
		t.Fatal(err)
	}
	want("/raw0")
	if err := os.Mkdir(dir+"/raw", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/raw/old.ckpt", nil, 0600); err != nil {
		t.Fatal(err)
	}
	want("/raw0")
	if err := os.WriteFile(dir+"/raw/logFile", nil, 0600); err != nil {
		t.Fatal(err)
	}
	want("/raw")
	if err := os.Rename(dir+"/raw", dir+"/previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dir+"/raw"); err != nil {
		t.Fatal(err)
	}
	if _, err := liveDirectory(home, target, spec); err == nil {
		t.Fatal("symlink accepted")
	}
}
