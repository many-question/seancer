package conformance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/janitor"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/store"
)

func (h *harness) cleaner(c config.Config) *janitor.Janitor {
	return janitor.New(c, h.db, h.files, scheduler.New(c, h.db, h.files, nil, nil))
}

func TestJanitorRetention(t *testing.T) {
	h := local(t)
	c := config.Defaults()
	c.Retention.MaxEvents = 2
	j := h.cleaner(c)
	call := h.call(`"request_id":"expire","params":{"write_bytes":17}`)
	keep := h.task(`"request_id":"keep"`)
	if h.wait(keep.ID).State != proto.Succeeded {
		t.Fatal(keep)
	}
	h.post("quotes", body(`"count":1`), 201)
	h.post("events", `{"type":"x.end","data":{}}`, 201)
	old := store.Stamp(store.Now().Add(-8 * 24 * time.Hour))
	h.write("UPDATE tasks SET ended_at=? WHERE mode='call'", old)
	h.write("UPDATE quotes SET expires_at=?", old)
	h.write("UPDATE idempotency_records SET expires_at=? WHERE request_id='expire'", old)
	h.write("INSERT INTO idempotency_records SELECT user_id,'gone',endpoint,1,NULL,task_map_json,recorded_at,expires_at FROM idempotency_records WHERE request_id='expire'")
	var before, after proto.Usage
	h.check("GET", "usage?since=2000-01-01T00:00:00Z", 200, &before)
	must(t, j.RunOnce(t.Context()))
	h.check("GET", "tasks/"+call.ID, 404, nil)
	h.number("SELECT count(*) FROM idempotency_records", 1)
	h.number("SELECT count(*) FROM quotes", 1)
	h.number("SELECT count(*) FROM compute_ledger", 2)
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
	h.number("SELECT count(*) FROM task_events", 2)
	h.number("SELECT event_min_seq FROM users", 3)
	var events proto.EventsResponse
	h.check("GET", "events?after=1", 200, &events)
	if !events.Gap || len(events.Items) != 2 {
		t.Fatal(events)
	}
	h.write("UPDATE task_events SET time=? WHERE seq=3", old)
	must(t, j.RunOnce(t.Context()))
	h.number("SELECT event_min_seq FROM users", 4)
	h.check("GET", "usage?since=2000-01-01T00:00:00Z", 200, &after)
	if before.Cost.Compute <= 0 || before.Cost.Compute != after.Cost.Compute || before.Storage.UsedBytes <= after.Storage.UsedBytes {
		t.Fatal(before, after)
	}
	if _, err := os.Stat(filepath.Join(h.root, "home", call.Dir)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestJanitorFiles(t *testing.T) {
	h := setup(t, nil)
	c := config.Defaults()
	c.Retention.Cache = 3
	j := h.cleaner(c)
	ctx := t.Context()
	dir := filepath.Join(h.root, "_internal")
	old := time.Now().Add(-8 * time.Hour)
	tree := func(name string) string {
		path := filepath.Join(dir, name)
		must(t, os.MkdirAll(path, 0700))
		must(t, os.WriteFile(path+"/data", []byte("abc"), 0400))
		must(t, os.Chmod(path, 0555))
		t.Cleanup(func() { os.Chmod(path, 0700) })
		return path
	}
	check := func(path string, present bool) {
		t.Helper()
		_, err := os.Stat(path)
		if present && err != nil || !present && !os.IsNotExist(err) {
			t.Fatal(path, err)
		}
	}
	trash := tree("trash/old")
	first := tree("unpacked/" + strings.Repeat("a", 64))
	last := tree("unpacked/" + strings.Repeat("b", 64))
	hidden := tree("unpacked/.stage_old")
	must(t, os.Chtimes(first, old, old))
	must(t, j.Recover(ctx, new(backend.LocalBackend)))
	check(trash, true)
	check(hidden, false)
	h.write("INSERT INTO pinned_blobs(blob_id,user_id,size_bytes,visible_refs) VALUES('dead',?,3,0)", h.uid)
	part := dir + "/tmp/up_old.part"
	must(t, os.WriteFile(part, nil, 0600))
	must(t, os.Chtimes(part, old, old))
	orphan := dir + "/tmp/up_other.part"
	must(t, os.WriteFile(orphan, nil, 0600))
	must(t, os.Chtimes(orphan, old, old))
	fresh := dir + "/tmp/fresh.part"
	must(t, os.WriteFile(fresh, nil, 0600))
	h.write("INSERT INTO pending_fs_ops VALUES('old',?,'put_replace','{}','')", h.uid)
	must(t, j.RunOnce(ctx))
	check(part, true)
	check(orphan, false)
	check(trash, true)
	h.number("SELECT count(*) FROM pinned_blobs", 1)
	h.write("DELETE FROM pending_fs_ops")
	must(t, j.RunOnce(ctx))
	check(part, false)
	check(fresh, true)
	check(trash, false)
	check(first, false)
	check(last, true)
	h.number("SELECT count(*) FROM pinned_blobs", 0)
}

func TestJanitorDefersReferencedCall(t *testing.T) {
	h := local(t)
	j := h.cleaner(config.Defaults())
	call := h.call(`"params":{}`)
	child := h.task(`"after":["` + call.ID + `"]`)
	if h.wait(child.ID).State != proto.Succeeded {
		t.Fatal(child)
	}
	h.write("UPDATE tasks SET ended_at=? WHERE mode='call'", store.Stamp(store.Now().Add(-48*time.Hour)))
	must(t, j.RunOnce(t.Context()))
	h.number("SELECT count(*) FROM tasks", 2)
	h.write("UPDATE tasks SET parent_task_id=? WHERE task_id=?", call.ID, child.ID)
	h.check("DELETE", "tasks/"+child.ID, 200, nil)
	must(t, j.RunOnce(t.Context()))
	h.number("SELECT count(*) FROM tasks WHERE mode='call' OR parent_task_id IS NOT NULL", 0)
	h.number("SELECT count(*) FROM task_deps", 0)
	h.number("SELECT count(*) FROM compute_ledger", 2)
}
