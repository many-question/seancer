package conformance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/proto"
)

func (h *harness) batch(raw string) map[string]proto.Task {
	h.t.Helper()
	var v proto.BatchTaskResponse
	must(h.t, json.Unmarshal(h.post("tasks/batch", raw, 201), &v))
	return v.Tasks
}
func (h *harness) batchError(raw string, status int, name string) proto.RequestError {
	h.t.Helper()
	var v proto.ErrorResponse
	b := h.post("tasks/batch", raw, status)
	must(h.t, json.Unmarshal(b, &v))
	if v.Error.Task != name || name == "" && strings.Contains(string(b), `"task":`) {
		h.t.Fatal(string(b))
	}
	return v.Error
}
func (h *harness) dag() string {
	var q proto.Quote
	must(h.t, json.Unmarshal(h.post("quotes", body(`"count":3`), 201), &q))
	spec := `"quote":"` + q.ID + `",`
	return `{"request_id":"dag","tasks":{"a":` + body(spec+`"params":{"write_bytes":17}`) + `,"b":` + body(spec+`"after":["@a"],"inputs":{"in":"@a/payload.bin"},"params":{"write_bytes":9,"summary":"@a"}`) + `,"c":` + body(spec+`"after":["@b"],"inputs":{"in":{"file":"@b/payload.bin"}}`) + `}}`
}
func TestT04DAG(t *testing.T) {
	h := local(t)
	raw := h.dag()
	tasks := h.batch(raw)
	a, b, c := tasks["a"], tasks["b"], tasks["c"]
	if len(tasks) != 3 || !(a.ID < b.ID && b.ID < c.ID) || b.After[0] != a.ID || c.After[0] != b.ID || b.Inputs["in"].File != a.Dir+"payload.bin" || c.Inputs["in"].File != b.Dir+"payload.bin" || !c.Inputs["in"].Object {
		t.Fatal(tasks)
	}
	if final := h.wait(c.ID); final.State != proto.Succeeded || !strings.Contains(string(final.Result.Receipt), `"bytes":9`) {
		t.Fatal(final)
	}
	replay := h.batch(raw)
	for name, v := range replay {
		if tasks[name].ID != v.ID || v.State != proto.Succeeded {
			t.Fatal(v)
		}
	}
	if string(replay["b"].Result.Summary) != `"@a"` || !strings.Contains(string(replay["b"].Result.Receipt), `"bytes":17`) {
		t.Fatal(replay)
	}
	h.number("SELECT count(*) FROM tasks", 3)
	h.number("SELECT used_tasks FROM quotes", 3)
	h.number("SELECT sum(satisfied) FROM task_deps", 2)
	h.number("SELECT count(*) FROM tasks WHERE task_seq IN (1,2,3)", 3)
	h.reason(`"request_id":"dag"`, proto.IdempotencyPayloadMismatch)
	h.check("DELETE", "tasks/"+b.ID, 200, nil)
	if e := h.batchError(raw, 409, ""); e.Reason != proto.IdempotencyDeleted || !strings.Contains(e.Message, b.ID) {
		t.Fatal(e)
	}
	h.reason(`"request_id":"dag"`, proto.IdempotencyDeleted)
	h.number("SELECT count(*) FROM idempotency_records WHERE is_deleted=1 AND payload_sha256 IS NULL", 1)
}
func TestT04Rollback(t *testing.T) {
	h := setup(t, nil)
	_, _, err := h.files.Put(t.Context(), h.uid, "seed", strings.NewReader("original"))
	must(t, err)
	raw := strings.Replace(h.dag(), `"write_bytes":17}`, `"write_bytes":17},"inputs":{"x":"seed"}`, 1)
	clean := func() {
		for _, table := range []string{"tasks", "pinned_inputs", "pinned_input_blobs", "task_deps", "task_events", "pending_fs_ops", "idempotency_records"} {
			h.number("SELECT count(*) FROM "+table, 0)
		}
		h.number("SELECT count(*) FROM quotes", 1)
		h.number("SELECT sum(active_pin_count) FROM pinned_blobs", 0)
		for _, dir := range []string{"tmp", "stage", "pinned"} {
			entries, err := os.ReadDir(filepath.Join(h.root, "_internal", dir))
			must(t, err)
			if len(entries) > 0 {
				t.Fatal(entries)
			}
		}
	}
	for _, tc := range []struct{ old, new, child string }{
		{`"params":{"write_bytes":17}`, `"after":["@c"]`, ""},
		{"@b/payload.bin", "@a/payload.bin", "c"},
		{"@b/payload.bin", "@b/../payload.bin", "c"},
		{`"after":["@b"]`, `"after":["x"],"parent":"x"`, "c"},
		{`"after":["@b"]`, `"after":["@b"],"parent":"@a"`, "c"},
		{`"after":["@b"]`, `"after":["@b"],"params":{"sleep_s":-1}`, "c"},
		{`"after":["@b"]`, `"mode":"service"`, "c"},
		{`"after":["@b"]`, `"request_id":"r"`, "c"},
		{`"after":["@b"]`, `"After":["@b"]`, "c"},
		{`"tasks":`, `"Tasks":`, ""},
		{`"tasks":`, `"tasks":{},"tasks":`, ""},
		{"seed", "missing", "a"},
		{`"write_bytes":17`, `"write_bytes":17,"write_bytes":18`, "a"},
	} {
		h.batchError(strings.Replace(raw, tc.old, tc.new, 1), 400, tc.child)
		clean()
	}
	many := map[string]json.RawMessage{}
	for i := range 101 {
		many[fmt.Sprint(i)] = json.RawMessage(body(""))
	}
	b, err := json.Marshal(map[string]any{"tasks": many})
	must(t, err)
	h.batchError(string(b), 422, "")
	h.batchError(strings.Replace(string(b), body(""), "{}", 1), 422, "")
	for i := 13; i < 101; i++ {
		delete(many, fmt.Sprint(i))
	}
	b, err = json.Marshal(map[string]any{"tasks": many})
	must(t, err)
	h.batchError(string(b), 503, "")
	clean()
	h.batchError(strings.Repeat(" ", 1<<20)+raw, 400, "")
	h.batchError(strings.Replace(raw, `"after":["@b"]`, `"after":["@b"],"kind_version":"mismatch"`, 1), 422, "c")
	clean()
	h.batchError(strings.Replace(raw, `"cpu":1`, `"cpu":2`, 1), 409, "a")
	clean()
	h.write("UPDATE quotes SET used_tasks=1")
	if e := h.batchError(raw, 409, ""); e.Code != proto.QuoteInvalid {
		t.Fatal(e)
	}
	h.number("SELECT used_tasks FROM quotes", 1)
	clean()
	h.write("UPDATE quotes SET used_tasks=0")
	h.write("UPDATE users SET quota_bytes=8")
	h.batchError(raw, 507, "")
	clean()
	h.write("UPDATE users SET quota_bytes=NULL")
	h.write(`CREATE TRIGGER abort_batch BEFORE INSERT ON task_events BEGIN SELECT RAISE(ABORT,'late rollback'); END`)
	h.batchError(raw, 500, "")
	clean()
	h.number("SELECT used_tasks FROM quotes", 0)
	h.write("DROP TRIGGER abort_batch")
	h.batch(raw)
	h.number("SELECT used_tasks FROM quotes", 3)
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
	p := h.purge(`{"cancel":true,"delete":[]}`)
	if p.CanceledTasks != 3 {
		t.Fatal(p)
	}
	h.number("SELECT used_tasks FROM quotes", 0)
	h.number("SELECT count(*) FROM tasks WHERE state='canceled' AND quote_refunded=1", 3)
}
func TestT04External(t *testing.T) {
	h := setup(t, nil)
	other, err := h.db.CreateUser(t.Context(), "bob", nil, h.files.Prepare)
	must(t, err)
	key, err := h.db.CreateKey(t.Context(), "bob", "")
	must(t, err)
	alice := h.key
	h.key = key
	foreign := h.task("")
	h.key = alice
	for _, field := range []string{fmt.Sprintf(`"after":[%q]`, foreign.ID), fmt.Sprintf(`"parent":%q`, foreign.ID), fmt.Sprintf(`"inputs":{"x":%q}`, foreign.Dir+"x")} {
		h.batchError(`{"tasks":{"x":`+body(field)+`}}`, 400, "x")
	}
	h.number("SELECT count(*) FROM tasks WHERE user_id!='"+other+"'", 0)
	up := h.task(`"request_id":"single"`)
	h.check("POST", "tasks/"+up.ID+"/cancel", 200, nil)
	raw := `{"tasks":{"x":` + body(fmt.Sprintf(`"after":[%q],"inputs":{"in":%q}`, up.ID, up.Dir+"file")) + `}}`
	if e := h.batchError(raw, 409, "x"); e.Reason != proto.UpstreamTerminal {
		t.Fatal(e)
	}
	if e := h.batchError(`{"request_id":"single","tasks":{}}`, 409, ""); e.Reason != proto.IdempotencyPayloadMismatch {
		t.Fatal(e)
	}
}
