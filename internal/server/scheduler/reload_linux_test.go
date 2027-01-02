package scheduler

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func TestQueuedReload(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	db, e := store.Open(ctx, filepath.Join(dir, "db"), 1<<20, 0)
	must(e)
	defer db.Close()
	files := storage.New(db, dir, 1<<20)
	must(files.Identity())
	uid, e := db.CreateUser(ctx, "test", nil, files.Prepare)
	must(e)
	registry := func(version string) *kinds.Registry {
		r, e := kinds.New("basic", nil)
		must(e)
		if version != "" {
			m, _ := r.Lookup("echo")
			m.Kind.Kind = "test"
			m.Version = &version
			must(r.Register(m))
		}
		return r
	}
	c := config.Defaults()
	c.Backend.CPU = 8
	a := New(c, db, files, registry("1"), nil)
	submit := func(cpu int) string {
		task, e := a.Submit(ctx, uid, []byte(fmt.Sprintf(`{"kind":"test","resources":{"cpu":%d,"memory_mb":128,"max_runtime_s":10}}`, cpu)))
		must(e)
		return task.ID
	}
	big, small := submit(6), submit(1)
	c.Backend.CPU = 2
	for _, v := range []string{"", "2"} {
		if e := a.Reload(ctx, c, registry(v), func() { t.Fatal("published") }); e == nil || a.Config().Backend.CPU != 8 {
			t.Fatal("queued version changed", v)
		}
	}
	must(a.Reload(ctx, c, registry("1"), func() {}))
	_, id, e := a.next("")
	must(e)
	if id != small {
		t.Fatal("oversized head blocked small job", id)
	}
	// Simulate a restart with an incompatible manifest between claim and launch.
	a.registry = registry("2")
	a.dispatch(uid, id)
	failed, e := a.read(ctx, uid, id)
	must(e)
	if failed.State != proto.Failed || failed.Result == nil || failed.Result.Error == nil || !strings.Contains(failed.Result.Error.Message, "version unavailable") {
		t.Fatal(failed)
	}
	c.Backend.CPU = 8
	must(a.Reload(ctx, c, registry("1"), func() {}))
	_, id, e = a.next("")
	must(e)
	if id != big {
		t.Fatal("expansion failed to unblock queued job", id)
	}
	a.free(id)
}
