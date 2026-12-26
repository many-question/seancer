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
	"sync"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/store"
)

func TestMain(m *testing.M)       { backend.MaybeRunWrapper(); os.Exit(m.Run()) }
func local(t *testing.T) *harness { return newHarness(t, nil, &backend.LocalBackend{}) }
func (h *harness) check(method, path string, status int, out any) {
	h.t.Helper()
	code, b, err := request(h.url, h.key, method, path, "", "")
	must(h.t, err)
	if code != status {
		h.t.Fatalf("%s got %d want %d: %s", path, code, status, b)
	}
	if out != nil {
		must(h.t, json.Unmarshal(b, out))
	}
}
func (h *harness) get(id string) proto.Task {
	h.t.Helper()
	var v proto.Task
	h.check("GET", "tasks/"+id, 200, &v)
	return v
}
func (h *harness) wait(id string) proto.Task { return h.get(id + "?wait=5") }
func (h *harness) call(extra string) proto.Task {
	h.t.Helper()
	var v proto.Task
	must(h.t, json.Unmarshal(h.post("tasks", body(`"mode":"call",`+extra), 200), &v))
	return v
}
func TestT03VersionAndDelete(t *testing.T) {
	h := local(t)
	extra := `"params":{"sleep_s":1.6},"request_id":"v","labels":{"x":"1","y":"2"}`
	first := h.task(extra)
	path := "tasks/" + first.ID
	start := h.get(first.ID + "?wait=3&until=started")
	if start.State != proto.Running || start.Version != 2 || start.Log == nil {
		t.Fatal(start)
	}
	h.write("INSERT INTO task_tokens(token_sha256,task_id,user_id,created_at) VALUES(?,?,?,?)", fmt.Sprintf("%x", sha256.Sum256([]byte("temp"))), first.ID, h.uid, store.Stamp(store.Now()))
	checkToken := func(want int) {
		code, _, err := request(h.url, "temp", "GET", "info", "", "")
		must(t, err)
		if code != want {
			t.Fatal(code)
		}
	}
	checkToken(200)
	var e proto.ErrorResponse
	h.check("DELETE", path+"?if_version=1", 409, &e)
	if e.Error.Reason != proto.VersionMismatch || e.Task == nil || e.Task.Version != 2 {
		t.Fatal(e)
	}
	h.check("DELETE", path+"?if_version=2", 409, &e)
	if e.Error.Reason != proto.NotTerminal {
		t.Fatal(e)
	}
	time.Sleep(1100 * time.Millisecond)
	mid := h.get(first.ID)
	if mid.Version != 2 || mid.Usage.PeakMemoryMB == nil || mid.Usage.RunS < 1 || mid.Message == nil || *mid.Message == *start.Message {
		t.Fatal(mid)
	}
	done := h.wait(first.ID)
	if done.Version != 3 || done.State != proto.Succeeded {
		t.Fatal(done)
	}
	checkToken(401)
	var same proto.Task
	h.check("POST", path+"/cancel?if_version=3", 200, &same)
	if same.Version != 3 || same.State != proto.Succeeded {
		t.Fatal(same)
	}
	h.check("POST", path+"/cancel?if_version=2", 409, &e)
	if e.Task == nil || e.Task.Version != 3 || e.Error.Reason != proto.VersionMismatch {
		t.Fatal(e)
	}
	next := h.task(`"labels":{"x":"1","y":"2"}`)
	h.wait(next.ID)
	var page proto.ListTasksResponse
	query := "tasks?kind=echo&mode=batch&state=succeeded&label=x:1&label=y:2&limit=1"
	h.check("GET", query, 200, &page)
	if !page.Truncated || len(page.Items) != 1 || page.Items[0].ID != next.ID {
		t.Fatal(page)
	}
	h.check("GET", query+"&before="+next.ID, 200, &page)
	if page.Truncated || len(page.Items) != 1 || page.Items[0].ID != first.ID {
		t.Fatal(page)
	}
	h.check("DELETE", path+"?if_version=3", 200, nil)
	h.check("GET", path, 404, nil)
	h.reason(extra, proto.IdempotencyDeleted)
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
	if _, err := os.Stat(filepath.Join(h.root, "home", first.Dir)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, q := range []string{"?mode=bogus", "?state=done", "?label=none", "?limit=1001", "?limit=0", "?before=bad", "/" + next.ID + "?wait=61", "/" + next.ID + "?wait=", "/" + next.ID + "?until=done"} {
		h.check("GET", "tasks"+q, 400, nil)
	}
	for _, q := range []string{"0", "1&if_version=2", "-1", "1.2", ""} {
		h.check("POST", path+"/cancel?if_version="+q, 400, nil)
	}
}
func TestT03DispatchRace(t *testing.T) {
	h := local(t)
	var wg sync.WaitGroup
	for range 48 {
		wg.Go(func() {
			code, b, err := request(h.url, h.key, "POST", "tasks", body(`"params":{"sleep_s":0.08}`), "")
			var task proto.Task
			if err != nil || code != 201 || json.Unmarshal(b, &task) != nil {
				t.Errorf("submit %v %s", err, b)
				return
			}
			code, b, err = request(h.url, h.key, "POST", "tasks/"+task.ID+"/cancel?if_version=1", "", "")
			var e proto.ErrorResponse
			var result proto.Task
			switch {
			case err != nil:
				t.Error(err)
			case code == 200:
				if json.Unmarshal(b, &result) != nil || result.Version != 2 || result.State != proto.Canceled || result.StartedAt != nil {
					t.Error(string(b))
				}
			case code == 409:
				if json.Unmarshal(b, &e) != nil || e.Task == nil || e.Task.StartedAt == nil || e.Task.Version < 2 || e.Error.Reason != proto.VersionMismatch {
					t.Error(string(b))
				}
			default:
				t.Errorf("cancel %d %s", code, b)
			}
		})
	}
	wg.Wait()
	h.number("SELECT count(*) FROM tasks WHERE state='queued' OR (state='canceled' AND (started_at IS NOT NULL OR quote_refunded=0))", 0)
	h.number("SELECT count(*) FROM (SELECT task_id FROM compute_ledger GROUP BY task_id HAVING count(*)>1)", 0)
}

type withdrawal struct {
	backend.Backend
	outcome backend.Outcome
}

func (w withdrawal) Cancel(_ backend.Handle, c backend.Condition) backend.Stop {
	if c != backend.OnlyIfUnstarted {
		return backend.Stop{}
	}
	return backend.Stop{Outcome: w.outcome, StartedAt: time.Now().Add(-3 * time.Second), Usage: backend.Usage{CPUSeconds: 1}}
}
func TestT03Withdrawal(t *testing.T) {
	for _, outcome := range []backend.Outcome{backend.WithdrawnUnstarted, backend.StoppedAfterStart, backend.Uncertain} {
		h := newHarness(t, nil, withdrawal{outcome: outcome})
		// Too large for the local queue. Simulate a job already submitted externally.
		var v proto.Task
		must(t, json.Unmarshal(h.post("tasks", strings.Replace(body(""), `"cpu":1`, `"cpu":3`, 1), 201), &v))
		var q proto.Quote
		must(t, json.Unmarshal(h.post("quotes", body(""), 201), &q))
		if q.StartNow {
			t.Fatal("ignored older ready head")
		}
		h.write("UPDATE tasks SET dispatch_state='dispatched',dispatch_id='external',backend_ref='job'")
		path := "tasks/" + v.ID + "/cancel?if_version=1"
		if outcome == backend.Uncertain {
			h.check("POST", path, 500, nil)
			h.number("SELECT count(*) FROM tasks WHERE state='queued' AND quote_refunded=0", 1)
			continue
		}
		h.check("POST", path, 200, &v)
		if v.State != proto.Canceled || v.Version != 2 {
			t.Fatal(v)
		}
		if outcome == backend.WithdrawnUnstarted {
			if v.StartedAt != nil {
				t.Fatal(v)
			}
			h.number("SELECT used_tasks FROM quotes WHERE quote_id=(SELECT quote_id FROM tasks)", 0)
		} else {
			if v.StartedAt == nil || v.Usage.RunS < 3 || v.Usage.Cost <= 0 || v.Usage.CPUS == nil || *v.Usage.CPUS != 1 {
				t.Fatal(v)
			}
			h.number("SELECT used_tasks FROM quotes WHERE quote_id=(SELECT quote_id FROM tasks)", 1)
		}
	}
}
func TestT07Events(t *testing.T) {
	h := local(t)
	if v := h.call(`"params":{"summary":1}`); v.State != proto.Succeeded {
		t.Fatal(v)
	}
	h.number("SELECT count(*) FROM task_events", 0)
	task := h.task("")
	h.wait(task.ID)
	var events proto.EventsResponse
	h.check("GET", "events", 200, &events)
	if events.LastSeq != 3 || len(events.Items) != 0 || events.Gap {
		t.Fatal(events)
	}
	for _, raw := range []string{`{"type":"x.a"}`, `{"type":"task.state","data":{}}`, `{"type":"x.a","data":{"k":1,"k":2}}`, `{"type":"x.a","data":{},"extra":1}`} {
		h.post("events", raw, 400)
	}
	h.post("events", `{"type":"x.a","task":"missing","data":{}}`, 404)
	h.check("GET", "events?task=missing", 404, nil)
	h.check("GET", "events?after=-1", 400, nil)
	event := func(n int) string { return `{"type":"x.custom","data":"` + strings.Repeat("a", n-2) + `"}` }
	h.post("events", event(65537), 400)
	var v proto.Event
	must(t, json.Unmarshal(h.post("events", event(65536), 201), &v))
	if v.Seq != 4 || v.Time.IsZero() {
		t.Fatal(v.Seq)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		code, _, err := request(h.url, h.key, "POST", "events", fmt.Sprintf(`{"type":"x.tick","task":%q,"data":{}}`, task.ID), "")
		if err != nil || code != 201 {
			t.Errorf("publish %v %d", err, code)
		}
	}()
	start := time.Now()
	h.check("GET", "events?after=3&wait=3&task="+task.ID, 200, &events)
	if time.Since(start) > 2*time.Second || events.LastSeq != 5 || len(events.Items) != 1 || events.Items[0].Seq != 5 {
		t.Fatal(events)
	}
	h.write("DELETE FROM task_events WHERE seq<3")
	h.write("UPDATE users SET event_min_seq=3")
	h.check("GET", "events?after=1", 200, &events)
	if !events.Gap || len(events.Items) != 3 {
		t.Fatal(events.LastSeq)
	}
	h.check("GET", "events?after=2", 200, &events)
	if events.Gap {
		t.Fatal("spurious gap")
	}
}

func TestEchoInputs(t *testing.T) {
	h := local(t)
	t.Cleanup(func() {
		// Sealed cache directories are intentionally read-only for workers.
		must(t, filepath.WalkDir(filepath.Join(h.root, "_internal/unpacked"), func(name string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			return os.Chmod(name, 0700)
		}))
	})
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, name := range []string{"b", "a"} {
		must(t, w.WriteHeader(&tar.Header{Name: "d/" + name, Size: 1, Mode: 0600}))
		_, err := w.Write([]byte(name))
		must(t, err)
	}
	must(t, w.Close())
	for name, data := range map[string]string{"good.tar": buf.String(), "bad.tar": "bad", "fixed": "original"} {
		_, _, err := h.files.Put(t.Context(), h.uid, name, strings.NewReader(data))
		must(t, err)
	}
	v := h.call(`"inputs":{"a":{"file":"good.tar","entry":"d/a"},"d":{"file":"good.tar","entry":"d"}},"params":{"write_bytes":17,"summary":{"n":3},"verdict":"pass"}`)
	if v.State != proto.Succeeded || v.Result.Verdict != proto.Pass || string(v.Result.Summary) != `{"n":3}` || v.Result.Outputs["payload"] != v.Dir+"payload.bin" {
		t.Fatal(v)
	}
	for _, s := range []string{"a", "ab"} {
		if !bytes.Contains(v.Result.Receipt, []byte(fmt.Sprintf("%x", sha256.Sum256([]byte(s))))) {
			t.Fatal(string(v.Result.Receipt))
		}
	}
	info, err := os.Stat(filepath.Join(h.root, "home", v.Dir, "payload.bin"))
	must(t, err)
	if info.Size() != 17 {
		t.Fatal(info)
	}
	bad := h.call(`"inputs":{"a":"bad.tar"}`)
	if bad.State != proto.Failed || bad.StartedAt == nil || bad.Version != 2 || bad.Result.Error.Code != proto.InvalidInput {
		t.Fatal(bad)
	}
	h.number("SELECT count(*) FROM task_events", 0)
	h.post("tasks", body(`"params":{"summary":"`+strings.Repeat("x", 65535)+`"}`), 400)
	up := h.task(`"params":{"sleep_s":0.4},"inputs":{"a":"fixed"}`)
	_, _, err = h.files.Put(t.Context(), h.uid, "fixed", strings.NewReader("replaced"))
	must(t, err)
	down := h.task(fmt.Sprintf(`"after":[%q],"inputs":{"a":%q}`, up.ID, up.Dir+"missing"))
	final := h.wait(down.ID)
	if final.Version != 2 || final.StartedAt != nil || final.State != proto.Failed || final.Result.Error.Code != proto.InvalidInput {
		t.Fatal(final)
	}
	if !bytes.Contains(h.wait(up.ID).Result.Receipt, []byte(fmt.Sprintf("%x", sha256.Sum256([]byte("original"))))) {
		t.Fatal("pin changed")
	}
	h.number("SELECT sum(quote_refunded) FROM tasks", 0)
}
func TestEchoTimeout(t *testing.T) {
	for _, mode := range []string{"batch", "call", "service"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := local(t)
			raw := strings.Replace(body(`"mode":"`+mode+`","params":{"sleep_s":5}`), `"max_runtime_s":60`, `"max_runtime_s":1`, 1)
			status := 201
			if mode == "call" {
				status = 200
			}
			var task proto.Task
			must(t, json.Unmarshal(h.post("tasks", raw, status), &task))
			var child proto.Task
			if mode == "service" {
				child = h.task(fmt.Sprintf(`"parent":%q,"params":{"sleep_s":1.3}`, task.ID))
			}
			if mode != "call" {
				task = h.wait(task.ID)
			}
			if mode == "service" {
				if task.State != proto.Succeeded || task.Message == nil || h.wait(child.ID).State != proto.Succeeded {
					t.Fatal(task)
				}
			} else if task.State != proto.Failed || task.Result.Error.Code != proto.LimitExceeded {
				t.Fatal(task)
			}
		})
	}
}
func TestEchoCascade(t *testing.T) {
	for _, fail := range []bool{false, true} {
		h := local(t)
		params := `"sleep_s":10`
		if fail {
			params = `"sleep_s":0.6,"fail":{"code":"system_error","retryable":true,"message":"boom"}`
		}
		p := h.task(`"mode":"service","params":{` + params + `}`)
		child := fmt.Sprintf(`"parent":%q,"params":{"sleep_s":10}`, p.ID)
		run := h.task(child)
		queued := h.task(child)
		if h.get(run.ID+"?until=started&wait=2").State != proto.Running {
			t.Fatal("child did not start")
		}
		var page proto.ListTasksResponse
		h.check("GET", "tasks?parent="+p.ID, 200, &page)
		if len(page.Items) != 2 {
			t.Fatal(page)
		}
		if !fail {
			h.check("POST", "tasks/"+p.ID+"/cancel", 200, nil)
		} else if v := h.wait(p.ID); v.State != proto.Failed || !v.Result.Error.Retryable || v.Result.Error.Message != "boom" {
			t.Fatal(v)
		}
		stopped, withdrawn := h.wait(run.ID), h.wait(queued.ID)
		if stopped.State != proto.Canceled || stopped.StartedAt == nil || withdrawn.State != proto.Canceled || withdrawn.StartedAt != nil {
			t.Fatal(stopped, withdrawn)
		}
		h.number("SELECT sum(quote_refunded) FROM tasks", 1)
	}
}

func TestDeleteSharedVisibility(t *testing.T) {
	h := local(t)
	_, _, err := h.files.Put(t.Context(), h.uid, "datafile", strings.NewReader("abc"))
	must(t, err)
	a := h.call(`"params":{"write_bytes":21}`)
	b := h.call(`"params":{}`)
	home := filepath.Join(h.root, "home")
	src := filepath.Join(home, a.Dir, "payload.bin")
	must(t, os.Link(filepath.Join(home, "data/datafile"), filepath.Join(home, a.Dir, "alias")))
	must(t, os.Link(src, filepath.Join(home, b.Dir, "alias")))
	pin := h.task(fmt.Sprintf(`"inputs":{"in":%q},"params":{"sleep_s":10}`, a.Dir+"payload.bin"))
	h.check("DELETE", "tasks/"+a.ID, 200, nil)
	h.number("SELECT count(*) FROM pinned_blobs WHERE visible_refs=1 AND size_bytes IN (3,21)", 2)
	h.check("DELETE", "tasks/"+b.ID, 200, nil)
	h.number("SELECT count(*) FROM pinned_blobs WHERE visible_refs=0 AND active_pin_count=1 AND size_bytes=21", 1)
	h.number("SELECT count(*) FROM pinned_blobs JOIN data_files USING(blob_id) WHERE visible_refs=1", 1)
	h.check("POST", "tasks/"+pin.ID+"/cancel", 200, nil)
}

func TestRoundRobinAndIsolation(t *testing.T) {
	h := local(t)
	_, err := h.db.CreateUser(t.Context(), "bob", nil, h.files.Prepare)
	must(t, err)
	bob := *h
	bob.key, err = h.db.CreateKey(t.Context(), "bob", "")
	must(t, err)
	var first proto.Task
	must(t, json.Unmarshal(h.post("tasks", strings.Replace(body(`"params":{"sleep_s":10}`), `"cpu":1`, `"cpu":2`, 1), 201), &first))
	if h.get(first.ID+"?wait=2&until=started").State != proto.Running {
		t.Fatal("first not running")
	}
	a1 := h.task("")
	a2 := h.task("")
	b1 := bob.task("")
	b2 := bob.task("")
	bob.check("GET", "tasks/"+first.ID, 404, nil)
	bob.check("GET", "events?task="+first.ID, 404, nil)
	bob.check("POST", "tasks/"+first.ID+"/cancel", 404, nil)
	bob.post("events", fmt.Sprintf(`{"type":"x.test","task":%q,"data":{}}`, first.ID), 404)
	h.check("POST", "tasks/"+first.ID+"/cancel", 200, nil)
	for _, task := range []proto.Task{a1, a2} {
		if h.wait(task.ID).State != proto.Succeeded {
			t.Fatal(task)
		}
	}
	if bob.wait(b2.ID).State != proto.Succeeded {
		t.Fatal(b2)
	}
	var ids string
	must(t, h.db.ReadDB().QueryRow("SELECT group_concat(task_id,',') FROM (SELECT task_id FROM compute_ledger ORDER BY segment_id)").Scan(&ids))
	if ids != strings.Join([]string{first.ID, b1.ID, a1.ID, b2.ID, a2.ID}, ",") {
		t.Fatal(ids)
	}
}

func TestEchoLimitsAndPreparation(t *testing.T) {
	h := local(t)
	_, _, err := h.files.Put(t.Context(), h.uid, "bad.zip", strings.NewReader("bad"))
	must(t, err)
	for _, mode := range []string{"batch", "service"} {
		submitted := h.task(`"mode":"` + mode + `","inputs":{"in":"bad.zip"}`)
		v := h.wait(submitted.ID)
		if v.Version != 2 || v.State != proto.Failed || v.Result.Error.Code != proto.InvalidInput || v.Result.Error.Retryable || (v.StartedAt == nil) != (mode == "batch") {
			t.Fatal(v)
		}
	}
	h.number("SELECT count(*) FROM compute_ledger WHERE seg_end_at=(SELECT ended_at FROM tasks WHERE task_id=compute_ledger.task_id)", 1)
	h.number("SELECT count(*) FROM task_events", 4)
	h.number("SELECT count(*) FROM pinned_inputs", 0)
	var small proto.Task
	must(t, json.Unmarshal(h.post("tasks", strings.Replace(body(`"mode":"call","params":{"sleep_s":2}`), `"memory_mb":128`, `"memory_mb":1`, 1), 200), &small))
	if small.State != proto.Failed || small.Result.Error.Code != proto.LimitExceeded || small.Usage.PeakMemoryMB == nil || *small.Usage.PeakMemoryMB <= 1 {
		t.Fatal(small)
	}
	full := h.call(`"params":{"write_bytes":1048576}`)
	if full.State != proto.Failed || full.Result.Error.Code != proto.LimitExceeded {
		t.Fatal(full)
	}
}
