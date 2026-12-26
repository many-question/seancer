package conformance

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

func (h *harness) purge(raw string) proto.PurgeResponse {
	h.t.Helper()
	var p proto.PurgeResponse
	must(h.t, json.Unmarshal(h.post("purge", raw, 200), &p))
	return p
}
func (h *harness) usage() proto.StorageUsage {
	var v proto.Usage
	h.check("GET", "usage", 200, &v)
	return v.Storage
}
func (h *harness) started(v proto.Task) proto.Task {
	h.t.Helper()
	v = h.get(v.ID + "?until=started&wait=3")
	if v.State != proto.Running {
		h.t.Fatal(v)
	}
	return v
}
func TestT06Purge(t *testing.T) {
	h := local(t)
	for _, raw := range []string{`{}`, `{"cancel":true}`, `{"delete":[]}`, `{"cancel":false,"delete":["data"],"labels":{}}`, `{"cancel":false,"delete":["other"]}`, `{"cancel":true,"delete":[],"Cancel":true}`, `{"cancel":true,"delete":[],"labels":{"x":null}}`} {
		h.post("purge", raw, 400)
	}
	p := h.task(`"mode":"service","labels":{"campaign":"c1"},"params":{"sleep_s":30}`)
	h.write("INSERT INTO task_tokens(token_sha256,task_id,user_id,created_at) VALUES(?,?,?,?)", fmt.Sprintf("%x", sha256.Sum256([]byte("tmp"))), p.ID, h.uid, store.Stamp(store.Now()))
	code, _, err := request(h.url, "tmp", "POST", "purge", `{"cancel":true,"delete":["tasks"]}`, "")
	must(t, err)
	if code != 401 {
		t.Fatal(code)
	}
	child := fmt.Sprintf(`"parent":%q,"params":{"sleep_s":30}`, p.ID)
	c2 := h.started(h.task(child + `,"labels":{"campaign":"c2"}`))
	c1 := h.task(child)
	down := h.task(fmt.Sprintf(`"after":[%q]`, c1.ID))
	result := h.purge(`{"cancel":true,"delete":["outputs","tasks"],"labels":{"campaign":"c1"}}`)
	if result.CanceledTasks != 3 || result.DeletedTasks != 2 || result.DeletedBytes <= 0 {
		t.Fatal(result)
	}
	for _, v := range []proto.Task{p, c1} {
		h.check("GET", "tasks/"+v.ID, 404, nil)
	}
	if v := h.get(c2.ID); v.State != proto.Canceled || v.Labels["campaign"] != "c2" {
		t.Fatal(v)
	}
	h.check("GET", "files/"+c2.Dir+"args.json", 200, nil)
	if v := h.get(down.ID); v.State != proto.Failed || v.Result.Error.Code != proto.UpstreamFailed {
		t.Fatal(v)
	}
	h.number("SELECT sum(quote_refunded) FROM tasks", 2)
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
	h.number("SELECT count(*) FROM task_tokens", 0)
}
func TestT06DeleteBytes(t *testing.T) {
	h := local(t)
	raw := h.dag()
	tasks := h.batch(raw)
	if h.wait(tasks["c"].ID).State != proto.Succeeded {
		t.Fatal(tasks)
	}
	before := h.usage()
	p := h.purge(`{"cancel":false,"delete":["outputs"]}`)
	if p.DeletedTasks != 0 || p.DeletedBytes != before.TasksBytes || p.DeletedBytes == 0 || h.usage().TasksBytes != 0 {
		t.Fatal(p, before)
	}
	for _, v := range h.batch(raw) {
		entries, err := os.ReadDir(filepath.Join(h.root, "home", v.Dir))
		must(t, err)
		if len(entries) != 0 {
			t.Fatal(entries)
		}
	}
	h.call(`"params":{"write_bytes":300}`)
	before = h.usage()
	p = h.purge(`{"cancel":false,"delete":["tasks","outputs"]}`)
	if p.DeletedTasks != 4 || p.DeletedBytes != before.TasksBytes || p.DeletedBytes < 300 || h.usage().UsedBytes != 0 {
		t.Fatal(p, before)
	}
	if e := h.batchError(raw, 409, ""); e.Reason != proto.IdempotencyDeleted {
		t.Fatal(e)
	}
	h.number("SELECT count(*) FROM idempotency_records WHERE is_deleted=1 AND payload_sha256 IS NULL", 1)
}
func TestT06Pinned(t *testing.T) {
	for _, op := range []string{"DELETE", "PUT", "purge"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			h := local(t)
			h.write("UPDATE users SET quota_bytes=?", 32<<20)
			old := strings.Repeat("o", 10<<20)
			put := func(data string) {
				status, b, err := request(h.url, h.key, "PUT", "files/in.bin", data, "")
				must(t, err)
				if status/100 != 2 {
					t.Fatal(status, string(b))
				}
			}
			put(old)
			v := h.started(h.task(`"inputs":{"x":"in.bin"},"params":{"sleep_s":1.2}`))
			var visible int64
			switch op {
			case "DELETE":
				h.check("DELETE", "files/in.bin", 200, nil)
			case "PUT":
				visible = 6 << 20
				put(strings.Repeat("n", int(visible)))
			case "purge":
				p := h.purge(`{"cancel":false,"delete":["data"],"labels":null}`)
				if p.DeletedBytes != int64(len(old)) {
					t.Fatal(p)
				}
			}
			b := h.usage()
			if b.DataBytes != visible || b.UsedBytes != visible+b.TasksBytes+int64(len(old)) {
				t.Fatal(b)
			}
			final := h.wait(v.ID)
			if final.State != proto.Succeeded || !bytes.Contains(final.Result.Receipt, []byte(fmt.Sprintf("%x", sha256.Sum256([]byte(old))))) {
				t.Fatal(final)
			}
			b = h.usage()
			if b.DataBytes != visible || b.TasksBytes == 0 || b.UsedBytes != b.DataBytes+b.TasksBytes {
				t.Fatal(b)
			}
		})
	}
}
func TestT06Quota(t *testing.T) {
	h := local(t)
	p := h.task(`"mode":"service","params":{"sleep_s":30}`)
	child := h.started(h.task(fmt.Sprintf(`"parent":%q,"params":{"sleep_s":30}`, p.ID)))
	down := h.task(fmt.Sprintf(`"after":[%q]`, p.ID))
	// Echo writes its payload at exit. Grow a live workspace during sleep.
	path := filepath.Join(h.root, "home", p.Dir, "live")
	must(t, os.WriteFile(path, make([]byte, 1<<20), 0600))
	must(t, os.Link(path, path+".alias"))
	v := h.wait(p.ID)
	if v.State != proto.Failed || v.Result.Error.Code != proto.LimitExceeded || v.Result.Error.Retryable || v.Version != 2 {
		t.Fatal(v)
	}
	if c := h.wait(child.ID); c.State != proto.Canceled {
		t.Fatal(c)
	}
	if d := h.wait(down.ID); d.State != proto.Failed || d.Result.Error.Code != proto.UpstreamFailed {
		t.Fatal(d)
	}
	if b := h.usage(); b.TasksBytes <= 1<<20 || b.TasksBytes >= 2<<20 {
		t.Fatal(b)
	}
	h.number("SELECT count(*) FROM task_events WHERE task_id='"+p.ID+"'", 2)
}
func TestT06Parent(t *testing.T) {
	h := local(t)
	p := h.task(`"mode":"service","params":{"sleep_s":30}`)
	dir := filepath.Join(h.root, "home", p.Dir, "tree")
	must(t, os.Mkdir(dir, 0700))
	path := filepath.Join(dir, "value")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	spec := fmt.Sprintf(`"parent":%q,"inputs":{"x":%q},"params":{"sleep_s":0.3}`, p.ID, p.Dir+"tree")
	v := h.task(spec)
	must(t, os.WriteFile(path, []byte("new"), 0600))
	if b := h.usage(); b.UsedBytes-b.TasksBytes != 3 {
		t.Fatal(b)
	}
	if final := h.wait(v.ID); final.State != proto.Succeeded || !bytes.Contains(final.Result.Receipt, []byte(fmt.Sprintf("%x", sha256.Sum256([]byte("old"))))) {
		t.Fatal(final)
	}
	// Keep the directory changing throughout the two snapshot manifests.
	for i := range 64 {
		must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), []byte("x"), 0600))
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	defer func() { close(done); <-stopped }()
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
			}
			if err := os.WriteFile(path, []byte("changing"), 0600); err != nil {
				return
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()
	h.batchError(`{"tasks":{"child":`+body(spec)+`}}`, 409, "child")
}
func TestT06InvalidInput(t *testing.T) {
	h := local(t)
	h.write("UPDATE users SET quota_bytes=?", 4<<20)
	for _, hdr := range []*tar.Header{{Name: "../escape"}, {Name: "/absolute"}, {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"}, {Name: "large", Size: 1<<20 + 1}} {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		must(t, w.WriteHeader(hdr))
		_, err := w.Write(make([]byte, hdr.Size))
		must(t, err)
		must(t, w.Close())
		_, _, err = h.files.Put(t.Context(), h.uid, "bad.tar", &buf)
		must(t, err)
		v := h.wait(h.task(`"inputs":{"x":"bad.tar"}`).ID)
		if v.State != proto.Failed || v.StartedAt != nil || v.Result.Error.Code != proto.InvalidInput || v.Result.Error.Retryable {
			t.Fatal(v)
		}
	}
}
