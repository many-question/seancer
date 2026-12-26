package conformance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/api"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

type harness struct {
	t                   *testing.T
	url, key, uid, root string
	db                  *store.Store
	files               *storage.Files
	handler             http.Handler
}

func setup(t *testing.T, e scheduler.ImmediateExecutor) *harness {
	if e == nil {
		e = unexpectedExecutor{t}
	}
	return newHarness(t, e, nil)
}
func newHarness(t *testing.T, e scheduler.ImmediateExecutor, b backend.Backend) *harness {
	reg, err := kinds.New("basic", nil)
	must(t, err)
	return harnessWithKinds(t, e, b, reg)
}
func harnessWithKinds(t *testing.T, e scheduler.ImmediateExecutor, b backend.Backend, reg *kinds.Registry) *harness {
	ctx := t.Context()
	c := config.Defaults()
	c.Price.CPU = 1
	c.Price.Memory = 2
	c.Backend.CPU = 2
	if _, external := b.(withdrawal); external {
		c.Backend.Type = "external"
	}
	c.Limits.Service.MaxPerUser = 1
	c.Quotes.Max = 3
	c.Limits.Active = 12
	root := t.TempDir()
	quota := int64(100)
	if b != nil {
		quota = 1 << 20
	}
	db, err := store.Open(ctx, filepath.Join(root, "db"), quota, 1)
	must(t, err)
	t.Cleanup(func() { db.Close() })
	f := storage.New(db, root, 32<<20)
	must(t, f.Identity())
	uid, err := db.CreateUser(ctx, "alice", nil, f.Prepare)
	must(t, err)
	key, err := db.CreateKey(ctx, "alice", "")
	must(t, err)
	for _, name := range []string{"custom", "pdk"} {
		m := kinds.Manifest{Kind: proto.Kind{Kind: name, Title: "test", Description: "test", Modes: []proto.Mode{proto.Batch}}}
		if name == "pdk" {
			m.RequiredResources = []proto.HostResource{{Type: "pdk", Name: "missing"}}
		}
		must(t, reg.Register(m))
	}
	var handler http.Handler
	if b != nil {
		c.Limits.Active = 200
		c.Retention.Unpack = 1 << 20
		s := api.NewWithBackend(c, db, f, reg, b)
		t.Cleanup(s.Close)
		handler = s
	} else {
		handler = api.NewWithExecutor(c, db, f, reg, e)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &harness{t, srv.URL, key, uid, filepath.Join(root, "users", uid), db, f, srv.Config.Handler}
}

func (h *harness) write(query string, args ...any) {
	h.t.Helper()
	must(h.t, h.db.WriteTx(h.t.Context(), func(tx *sql.Tx) error { _, err := tx.Exec(query, args...); return err }))
}
func (h *harness) number(query string, want int) {
	h.t.Helper()
	var got int
	must(h.t, h.db.ReadDB().QueryRow(query).Scan(&got))
	if got != want {
		h.t.Fatalf("%s got %d want %d", query, got, want)
	}
}
func (h *harness) post(endpoint, body string, want int) []byte {
	h.t.Helper()
	code, b, err := request(h.url, h.key, "POST", endpoint, body, "")
	must(h.t, err)
	if code != want {
		h.t.Fatalf("%s got %d want %d: %s", endpoint, code, want, b)
	}
	if code >= 400 {
		var e proto.ErrorResponse
		must(h.t, json.Unmarshal(b, &e))
		if e.Error.Message == "" || e.Error.Code.HTTPStatus() != code {
			h.t.Fatal(string(b))
		}
	}
	return b
}

const baseSpec = `{"kind":"echo","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":60}`

func body(extra string) string {
	if extra == "" {
		return baseSpec + "}"
	}
	return baseSpec + "," + extra + "}"
}
func (h *harness) task(extra string) proto.Task {
	h.t.Helper()
	var task proto.Task
	must(h.t, json.Unmarshal(h.post("tasks", body(extra), 201), &task))
	return task
}
func (h *harness) reason(extra string, reason proto.ConflictReason) {
	h.t.Helper()
	var e proto.ErrorResponse
	must(h.t, json.Unmarshal(h.post("tasks", body(extra), 409), &e))
	if e.Error.Reason != reason {
		h.t.Fatal(e)
	}
}

func TestT02QuoteAndWire(t *testing.T) {
	h := setup(t, nil)
	var q proto.Quote
	must(t, json.Unmarshal(h.post("quotes", body(`"count":9,"inputs":{"a":"@unbound/path","b":"not-uploaded"}`), 201), &q))
	if q.MaxTasks != 3 || !q.StartNow || q.Mode != proto.Batch || q.Price.ComputePerMin != 1.25 || q.KindVersion == nil || *q.KindVersion != "1" || !q.ExpiresAt.After(time.Now()) {
		t.Fatal(q)
	}
	for _, path := range []string{"quotes", "tasks"} {
		h.post(path, strings.Replace(body(""), `"kind":"echo",`, "", 1), 400)
		h.post(path, strings.Replace(body(""), "echo", "", 1), 400)
		h.post(path, strings.Replace(body(""), `"cpu":1`, `"cpu":1,"CPU":2`, 1), 400)
		for _, extra := range []string{`"foo":1`, `"params":{"a":0,"a":1}`, `"mode":"call","after":[]`, `"mode":"service","after":null`, `"params":{"sleep_s":-1}`, `"params":{"verdict":"no"}`, `"params":{"n":9007199254740992}`, `"kind":"other"`, `"labels":{"a":null}`, `"params":"` + string([]byte{255}) + `"`} {
			h.post(path, body(extra), 400)
		}
		h.post(path, strings.Repeat(" ", 1<<20)+body(""), 400)
		h.post(path, strings.Replace(body(""), `"cpu":1`, `"cpu":0`, 1), 400)
		h.post(path, strings.Replace(body(""), `"cpu":1`, `"cpu":65`, 1), 422)
		for _, kind := range []string{"unknown", "pdk", "custom"} {
			h.post(path, strings.Replace(body(`"kind_version":"1"`), "echo", kind, 1), 422)
		}
		h.post(path, strings.Replace(body(`"mode":"call"`), "echo", "custom", 1), 422)
		h.post(path, body(`"kind_version":"2"`), 422)
	}
	for _, v := range []string{"0", "null", "-1", "1.2"} {
		h.post("quotes", body(`"count":`+v), 400)
	}

	h.number("SELECT count(*) FROM tasks", 0)
	h.number("SELECT count(*) FROM idempotency_records", 0)
	raw := h.post("tasks", body(`"x-foo":1,"params":{"summary":[2]},"quote":"`+q.ID+`"`), 201)
	var obj map[string]any
	must(t, json.Unmarshal(raw, &obj))
	if obj["state"] != "queued" || obj["version"] != float64(1) || obj["started_at"] != nil || obj["result"] != nil || len(obj["quote"].(map[string]any)) != 4 || obj["usage"] == nil || obj["inputs"] == nil || obj["kind_version"] != "1" {
		t.Fatal(string(raw))
	}
	h.number("SELECT count(*) FROM task_events WHERE type='task.state'", 1)
	h.number("SELECT count(*) FROM tasks WHERE dispatch_state='none' AND started_at IS NULL", 1)
}

func TestT02ReplayPriority(t *testing.T) {
	h := setup(t, nil)
	ctx := t.Context()
	_, _, err := h.files.Put(ctx, h.uid, "a", strings.NewReader("abc"))
	must(t, err)
	var q proto.Quote
	must(t, json.Unmarshal(h.post("quotes", body(""), 201), &q))
	extra := `"request_id":"r","inputs":{"x":"a"},"quote":"` + q.ID + `"`
	first := h.task(extra)
	must(t, h.files.Delete(ctx, h.uid, "a"))
	h.write("UPDATE quotes SET expires_at='2000-01-01T00:00:00.000000Z'")
	h.write("UPDATE users SET quota_bytes=3")
	if again := h.task(extra); again.ID != first.ID {
		t.Fatal(again)
	}
	h.reason(extra+`,"mode":"batch"`, proto.IdempotencyPayloadMismatch)
	h.post("tasks", body(`"request_id":"full"`), 507)
	h.number("SELECT count(*) FROM idempotency_records", 1)
	h.write("UPDATE idempotency_records SET endpoint='tasks_batch'")
	h.reason(extra, proto.IdempotencyPayloadMismatch)
	h.write("UPDATE idempotency_records SET is_deleted=1,payload_sha256=NULL")
	b := h.post("tasks", body(`"request_id":"r","kind_version":"bad"`), 409)
	if !strings.Contains(string(b), "idempotency_deleted") || !strings.Contains(string(b), first.ID) {
		t.Fatal(string(b))
	}
	h.write("UPDATE idempotency_records SET expires_at='2000-01-01T00:00:00.000000Z',recorded_at='1999-12-31T00:00:00.000000Z'")
	h.write("UPDATE users SET quota_bytes=NULL")
	if h.task(`"request_id":"r"`).ID == first.ID {
		t.Fatal("expired record")
	}
}

func TestT02Concurrent(t *testing.T) {
	h := setup(t, nil)
	for _, same := range []bool{true, false} {
		var q proto.Quote
		must(t, json.Unmarshal(h.post("quotes", body(`"count":3`), 201), &q))
		var wg sync.WaitGroup
		ids := make(chan string, 16)
		for i := range 16 {
			wg.Go(func() {
				if same {
					i = 0
				}
				code, b, err := request(h.url, h.key, "POST", "tasks", body(fmt.Sprintf(`"quote":%q,"request_id":"%t-%d"`, q.ID, same, i)), "")
				if err != nil {
					t.Error(err)
					return
				}
				if !same && code == 409 && strings.Contains(string(b), "quote_invalid") {
					return
				}
				var task proto.Task
				if code != 201 || json.Unmarshal(b, &task) != nil || task.ID == "" {
					t.Errorf("%d %s", code, b)
					return
				}
				ids <- task.ID
			})
		}
		wg.Wait()
		close(ids)
		unique := map[string]bool{}
		n := len(ids)
		for id := range ids {
			unique[id] = true
		}
		if same && (n != 16 || len(unique) != 1) || !same && (n != 3 || len(unique) != 3) {
			t.Fatal(n, unique)
		}
	}
	h.number("SELECT count(*) FROM tasks", 4)
	h.number("SELECT sum(used_tasks) FROM quotes", 4)
	h.number("SELECT count(*) FROM idempotency_records", 4)
}

type stub struct{ start, done chan struct{} }

func (s stub) Call(ctx context.Context, t proto.Task) proto.Result {
	close(s.start)
	<-s.done
	return proto.Result{Verdict: proto.Pass}
}
func (s stub) StartService(context.Context, proto.Task, *scheduler.Reservation) {}

func TestT02Immediate(t *testing.T) {
	s := stub{make(chan struct{}), make(chan struct{})}
	h := setup(t, s)
	finish := sync.OnceFunc(func() { close(s.done) })
	defer finish()
	call := `"mode":"call","request_id":"sync"`
	payload := strings.Replace(body(call), `"cpu":1`, `"cpu":2`, 1)
	h.post("tasks", body(`"mode":"call","request_id":"bad","quote":"missing"`), 409)
	h.post("tasks", body(`"mode":"call","request_id":"bad","kind_version":"2"`), 422)
	answers := make(chan string, 2)
	run := func() {
		code, b, err := request(h.url, h.key, "POST", "tasks", payload, "")
		var task proto.Task
		if err != nil || code != 200 || json.Unmarshal(b, &task) != nil || task.State != proto.Succeeded || task.Version != 2 || task.Result == nil || task.EndedAt == nil {
			t.Errorf("%v %d %s", err, code, b)
		}
		answers <- task.ID
	}
	go run()
	select {
	case <-s.start:
	case <-time.After(4 * time.Second):
		t.Fatal("call did not start")
	}
	go run()
	h.reason(call, proto.IdempotencyPayloadMismatch)
	h.post("tasks", body(`"mode":"service","request_id":"busy"`), 503)
	h.number("SELECT count(*) FROM idempotency_records", 1)
	select {
	case <-answers:
		t.Fatal("early call replay")
	case <-time.After(60 * time.Millisecond):
	}
	finish()
	if a, b := <-answers, <-answers; a == "" || a != b {
		t.Fatal(a, b)
	}
	h.number("SELECT count(*) FROM task_events", 0)
	if svc := h.task(`"mode":"service","request_id":"busy"`); svc.State != proto.Running || svc.StartedAt == nil {
		t.Fatal(svc)
	}
	h.post("tasks", body(`"mode":"service","request_id":"busy2"`), 503)
	var q proto.Quote
	must(t, json.Unmarshal(h.post("quotes", body(`"mode":"service"`), 201), &q))
	if q.StartNow {
		t.Fatal(q)
	}
	h.number("SELECT count(*) FROM idempotency_records", 2)
	h.number("SELECT count(*) FROM quotes", 3)
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
}

func TestRelationsAndDeferred(t *testing.T) {
	h := setup(t, nil)
	ctx := t.Context()
	up := h.task(`"labels":{"a":"1","b":"2"}`)
	parent := fmt.Sprintf(`"parent":%q`, up.ID)
	after := fmt.Sprintf(`"after":[%q]`, up.ID)
	h.post("tasks", body(parent+","+after), 400)
	h.post("tasks", body(`"after":["unknown"]`), 400)
	h.post("tasks", body(`"inputs":{"a":"missing"}`), 400)
	h.post("tasks", body(`"inputs":{"a":{"file":"a","entry":"a"}}`), 400)
	child := h.task(parent + `,"labels":{"b":"3"}`)
	if child.Labels["a"] != "1" || child.Labels["b"] != "3" {
		t.Fatal(child)
	}
	dep := h.task(after + `,"inputs":{"a":"` + up.Dir + `psf"}`)
	missing := h.task(after + `,"inputs":{"a":"` + up.Dir + `missing"}`)
	if dep.Message == nil || !strings.Contains(*dep.Message, up.ID) {
		t.Fatal(dep)
	}
	h.number("SELECT count(*) FROM pinned_inputs WHERE pin_state='deferred'", 2)
	must(t, os.WriteFile(filepath.Join(h.root, "home", up.Dir, "psf"), []byte("file"), 0600))
	p, err := h.files.PrepareDeferred(ctx, h.uid, up.ID)
	must(t, err)
	if !errors.Is(p.DeferredError(missing.ID), storage.InvalidInput) || p.DeferredError(dep.ID) != nil {
		t.Error("missing input classification")
	}
	err = p.CommitRelease(ctx, up.ID, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE tasks SET state='succeeded' WHERE task_id=?", up.ID); err != nil {
			return err
		}
		return p.Bind(tx)
	})
	p.Close()
	must(t, err)
	h.number("SELECT count(*) FROM pinned_input_blobs", 1)
	h.number("SELECT count(*) FROM pinned_inputs WHERE pin_state='missing'", 1)
	h.post("tasks", body(parent), 400)
	for _, state := range []string{"failed", "canceled"} {
		h.write("UPDATE tasks SET state=? WHERE task_id=?", state, up.ID)
		h.reason(after, proto.UpstreamTerminal)
	}
	_, err = h.db.CreateUser(ctx, "bob", nil, h.files.Prepare)
	must(t, err)
	h.key, err = h.db.CreateKey(ctx, "bob", "")
	must(t, err)
	for _, id := range []string{up.ID, "unknown"} {
		h.post("tasks", body(fmt.Sprintf(`"parent":%q`, id)), 400)
		h.post("tasks", body(fmt.Sprintf(`"after":[%q]`, id)), 400)
		h.post("tasks", body(fmt.Sprintf(`"inputs":{"a":"echo/%s/psf"}`, id)), 400)
	}
}

func TestT02QuoteBindingAndCapacity(t *testing.T) {
	h := setup(t, nil)
	var q proto.Quote
	must(t, json.Unmarshal(h.post("quotes", body(""), 201), &q))
	if q.MaxTasks != 1 {
		t.Fatal(q)
	}
	extra := fmt.Sprintf(`"request_id":"r","quote":%q`, q.ID)
	invalid := func(payload string) {
		t.Helper()
		if b := h.post("tasks", payload, 409); !strings.Contains(string(b), "quote_invalid") {
			t.Fatal(string(b))
		}
	}
	invalid(strings.Replace(body(extra), `"memory_mb":128`, `"memory_mb":127`, 1))
	h.write("UPDATE quotes SET kind_version=NULL")
	invalid(body(extra))
	h.write("UPDATE quotes SET kind_version='1',expires_at='2000-01-01T00:00:00.000000Z'")
	invalid(body(extra))
	h.write("UPDATE quotes SET expires_at=?,compute_per_min=7", store.Stamp(q.ExpiresAt))
	h.number("SELECT sum(used_tasks) FROM quotes", 0)
	h.number("SELECT count(*) FROM idempotency_records", 0)
	task := h.task(extra)
	if task.Quote.Price.ComputePerMin != 7 {
		t.Fatal("did not honor locked price")
	}
	for range 11 {
		h.task("")
	}
	h.post("tasks", body(`"request_id":"busy"`), 503)
	if h.task(extra).ID != task.ID {
		t.Fatal("busy replay")
	}
	must(t, json.Unmarshal(h.post("quotes", body(""), 201), &q))
	if q.StartNow {
		t.Fatal("active limit ignored")
	}
	h.number("SELECT count(*) FROM tasks", 12)
	h.number("SELECT count(*) FROM idempotency_records", 1)
}

func TestParentQuotaRollback(t *testing.T) {
	h := setup(t, nil)
	p := h.task("")
	h.write("UPDATE tasks SET state='running' WHERE task_id=?", p.ID)
	path := filepath.Join(h.root, "home", p.Dir, "input")
	must(t, os.WriteFile(path, []byte("abcd"), 0600))
	h.write("UPDATE users SET quota_bytes=3")
	extra := fmt.Sprintf(`"request_id":"child","parent":%q,"inputs":{"a":%q}`, p.ID, p.Dir+"input")
	h.post("tasks", body(extra), 507)
	h.number("SELECT count(*) FROM pinned_blobs", 0)
	h.number("SELECT count(*) FROM idempotency_records", 0)
	h.number("SELECT count(*) FROM quotes", 1)
	files, err := os.ReadDir(filepath.Join(h.root, "_internal/stage"))
	must(t, err)
	if len(files) != 0 {
		t.Fatal(files)
	}
	h.write("UPDATE users SET quota_bytes=4")
	child := h.task(extra)
	h.number("SELECT count(*) FROM pinned_blobs WHERE size_bytes=4 AND visible_refs=0 AND active_pin_count=1 AND length(sha256)=64", 1)
	must(t, os.WriteFile(path, []byte("edit"), 0600))
	pinned, err := os.ReadFile(filepath.Join(h.root, "_internal/pinned", child.ID, "a"))
	must(t, err)
	if string(pinned) != "abcd" {
		t.Fatal(string(pinned))
	}
	h.post("tasks", body(""), 507)
	must(t, h.files.ReleaseTaskPins(t.Context(), h.uid, child.ID, nil))
	h.number("SELECT count(*) FROM pinned_blobs", 0)
	h.task("")
}

func TestT02LostResponse(t *testing.T) {
	h := setup(t, nil)
	// A proxy discards the committed response and reports a transient error.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, r)
		if rec.Code != 201 {
			t.Error(rec.Code, rec.Body.String())
		}
		w.WriteHeader(500)
	}))
	defer proxy.Close()
	code, _, err := request(proxy.URL, h.key, "POST", "tasks", body(`"request_id":"lost","params":{"summary":1}`), "")
	must(t, err)
	if code != 500 {
		t.Fatal(code)
	}
	var id string
	must(t, h.db.ReadDB().QueryRow("SELECT task_id FROM tasks").Scan(&id))
	now := store.Now()
	h.write("UPDATE idempotency_records SET recorded_at=?,expires_at=?", store.Stamp(now.Add(-23*time.Hour)), store.Stamp(now.Add(time.Hour)))
	retry := h.task(`"params":{"summary":1.0},"request_id":"lost"`)
	if retry.ID != id || string(retry.Params) != `{"summary":1}` {
		t.Fatal(retry)
	}
	h.number("SELECT count(*) FROM tasks", 1)
	h.number("SELECT count(*) FROM quotes", 1)
}

type unexpectedExecutor struct{ t *testing.T }

func (e unexpectedExecutor) Call(context.Context, proto.Task) proto.Result {
	e.t.Error("executed unpublished call")
	return proto.Result{}
}
func (e unexpectedExecutor) StartService(context.Context, proto.Task, *scheduler.Reservation) {
	e.t.Error("executed unpublished service")
}

func TestImmediatePublicationFailure(t *testing.T) {
	for _, mode := range []string{"call", "service"} {
		t.Run(mode, func(t *testing.T) {
			h := setup(t, unexpectedExecutor{t})
			_, _, err := h.files.Put(t.Context(), h.uid, "a", strings.NewReader("abc"))
			must(t, err)
			// Lower the quota after admission checks, before publication.
			h.write(`CREATE TRIGGER lower_quota AFTER INSERT ON pending_fs_ops BEGIN UPDATE users SET quota_bytes=1; END`)
			// Admission can stage its pins, but cannot create home/echo/<id>.
			blocker := filepath.Join(h.root, "home", "echo")
			must(t, os.WriteFile(blocker, nil, 0600))
			raw := body(`"mode":"` + mode + `","request_id":"once","inputs":{"a":"a"}`)
			want := 201
			if mode == "call" {
				want = 200
			}
			answers := make(chan string, 2)
			run := func() {
				code, b, err := request(h.url, h.key, "POST", "tasks", raw, "")
				var task proto.Task
				if err != nil || code != want || json.Unmarshal(b, &task) != nil || task.State != proto.Failed || task.Version != 2 || task.Result == nil || task.Result.Error == nil || task.Result.Error.Code != proto.SystemError || !task.Result.Error.Retryable {
					t.Errorf("%v %d %s", err, code, b)
				}
				answers <- task.ID
			}
			go run()
			go run()
			var id string
			for range 2 {
				select {
				case got := <-answers:
					if got == "" || id != "" && got != id {
						t.Fatal(got, id)
					}
					id = got
				case <-time.After(5 * time.Second):
					t.Fatal("replay hung")
				}
			}
			must(t, os.Remove(blocker))
			must(t, h.files.Recover(t.Context()))
			var replay proto.Task
			must(t, json.Unmarshal(h.post("tasks", raw, want), &replay))
			if replay.ID != id || replay.State != proto.Failed || replay.Result.Error.Code != proto.SystemError || !replay.Result.Error.Retryable {
				t.Fatal(replay)
			}
			h.number("SELECT count(*) FROM tasks", 1)
			h.number("SELECT count(*) FROM idempotency_records", 1)
			h.number("SELECT count(*) FROM pending_fs_ops", 0)
			h.number("SELECT count(*) FROM pinned_inputs", 0)
			h.number("SELECT sum(active_pin_count) FROM pinned_blobs", 0)
			h.number("SELECT count(*) FROM compute_ledger JOIN tasks USING(task_id) WHERE seg_end_at=ended_at AND run_s=acc_run_s AND compute_ledger.cost=tasks.cost AND last_resumed_at IS NULL", 1)
			h.number("SELECT sum(used_tasks) FROM quotes", 1)
			if mode == "call" {
				h.number("SELECT count(*) FROM task_events", 0)
			} else {
				h.number("SELECT count(*) FROM task_events", 2)
			}
			h.write("UPDATE users SET quota_bytes=NULL")
			var q proto.Quote
			probe := body(`"mode":"` + mode + `"`)
			if mode == "call" {
				probe = strings.Replace(probe, `"cpu":1`, `"cpu":2`, 1)
			}
			must(t, json.Unmarshal(h.post("quotes", probe, 201), &q))
			if !q.StartNow {
				t.Fatal("reservation leaked")
			}
		})
	}
}

type failedCall struct{ stub }

func (s failedCall) Call(ctx context.Context, t proto.Task) proto.Result {
	s.stub.Call(ctx, t)
	return proto.Result{Verdict: proto.Pass, Error: &proto.TaskError{Code: proto.RunFailed, Message: "executor failed"}}
}

func TestCallSettlement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		failure proto.TaskErrorCode
	}{
		{"at quota", 100, ""}, {"over quota", 101, proto.LimitExceeded}, {"executor error", 101, proto.RunFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := tc.size
			s := stub{make(chan struct{}), make(chan struct{})}
			var executor scheduler.ImmediateExecutor = s
			if tc.failure == proto.RunFailed {
				executor = failedCall{s}
			}
			h := setup(t, executor)
			finish := sync.OnceFunc(func() { close(s.done) })
			defer finish()
			raw := body(`"mode":"call","request_id":"writer"`)
			done := make(chan []byte, 1)
			go func() {
				code, b, err := request(h.url, h.key, "POST", "tasks", raw, "")
				if err != nil || code != 200 {
					t.Errorf("%v %d %s", err, code, b)
				}
				done <- b
			}()
			select {
			case <-s.start:
			case <-time.After(5 * time.Second):
				t.Fatal("call not started")
			}
			var id, dir string
			must(t, h.db.ReadDB().QueryRow("SELECT task_id,dir FROM tasks").Scan(&id, &dir))
			file := filepath.Join(h.root, "home", dir, "out")
			must(t, os.WriteFile(file, make([]byte, size), 0600))
			must(t, os.Link(file, file+".alias"))
			after := fmt.Sprintf(`"after":[%q]`, id)
			inputs := `"a":"` + dir + `out"`
			if tc.failure == proto.RunFailed {
				_, _, err := h.files.Put(t.Context(), h.uid, "datafile", strings.NewReader("abc"))
				must(t, err)
				inputs += `,"b":"datafile"`
			}
			child := h.task(after + `,"inputs":{` + inputs + `}`)
			if tc.failure == proto.RunFailed {
				must(t, h.files.Delete(t.Context(), h.uid, "datafile"))
				h.number("SELECT sum(active_pin_count) FROM pinned_blobs", 1)
			}
			h.task(after + `,"inputs":{"a":"` + dir + `missing"}`)
			h.task(fmt.Sprintf(`"after":[%q]`, child.ID))
			h.task(fmt.Sprintf(`"parent":%q`, id))
			h.number("SELECT count(*) FROM pinned_inputs WHERE pin_state='deferred'", 2)
			finish()
			var task proto.Task
			must(t, json.Unmarshal(<-done, &task))
			if task.ID != id || task.Result == nil || task.Version != 2 {
				t.Fatal(task)
			}
			h.number("SELECT sum(visible_output_bytes) FROM tasks", size)
			u, err := h.db.Usage(t.Context(), h.uid, nil)
			must(t, err)
			if u.Storage.UsedBytes != int64(size) || u.Storage.TasksBytes != int64(size) {
				t.Fatal(u.Storage)
			}
			h.number("SELECT count(*) FROM pending_fs_ops", 0)
			h.number("SELECT count(*) FROM compute_ledger JOIN tasks USING(task_id) WHERE seg_end_at=ended_at", 1)
			if tc.failure == "" {
				if task.State != proto.Succeeded {
					t.Fatal(task)
				}
				h.number("SELECT count(*) FROM task_deps WHERE satisfied=1", 2)
				h.number("SELECT count(*) FROM tasks WHERE unsatisfied_deps=0 AND state='queued' AND message IS NULL", 3)
				h.number("SELECT count(*) FROM pinned_inputs WHERE pin_state='missing'", 1)
				var rel string
				must(t, h.db.ReadDB().QueryRow("SELECT pinned_relpath FROM pinned_inputs WHERE task_id=? AND pin_state='pinned'", child.ID).Scan(&rel))
				b, err := os.ReadFile(filepath.Join(h.root, "_internal", "pinned", child.ID, rel))
				must(t, err)
				if len(b) != size {
					t.Fatal(len(b))
				}
			} else {
				if task.State != proto.Failed || task.Result.Error == nil || task.Result.Error.Code != tc.failure || task.Result.Error.Retryable || task.Result.Verdict != proto.None {
					t.Fatal(task)
				}
				h.number("SELECT count(*) FROM tasks WHERE state='failed' AND json_extract(result_json,'$.error.code')='upstream_failed'", 3)
				h.number("SELECT count(*) FROM tasks WHERE state='canceled'", 1)
				h.number("SELECT sum(quote_refunded) FROM tasks", 4)
				h.number("SELECT sum(used_tasks) FROM quotes", 1)
				h.number("SELECT count(*) FROM pinned_inputs", 0)
				h.number("SELECT count(*) FROM task_events", 8)
				h.number("SELECT count(*) FROM pinned_blobs", 0)
			}
		})
	}
}

func TestCallTerminalFailures(t *testing.T) {
	for _, tc := range []string{"scan", "stage", "cascade"} {
		t.Run(tc, func(t *testing.T) {
			if tc == "scan" && os.Geteuid() == 0 {
				t.Skip("requires unprivileged directory access")
			}
			s := stub{make(chan struct{}), make(chan struct{})}
			var executor scheduler.ImmediateExecutor = s
			if tc == "cascade" {
				executor = failedCall{s}
			}
			h := setup(t, executor)
			finish := sync.OnceFunc(func() { close(s.done) })
			defer finish()
			_, _, err := h.files.Put(t.Context(), h.uid, "source", strings.NewReader("abc"))
			must(t, err)
			raw := body(`"mode":"call","request_id":"terminal","inputs":{"a":"source"}`)
			done := make(chan proto.Task, 2)
			run := func() {
				code, b, err := request(h.url, h.key, "POST", "tasks", raw, "")
				var task proto.Task
				if err != nil || code != 200 || json.Unmarshal(b, &task) != nil {
					t.Errorf("%v %d %s", err, code, b)
				}
				done <- task
			}
			go run()
			select {
			case <-s.start:
			case <-time.After(5 * time.Second):
				t.Fatal("call not started")
			}
			var id, dir string
			must(t, h.db.ReadDB().QueryRow("SELECT task_id,dir FROM tasks").Scan(&id, &dir))
			h.number("SELECT sum(active_pin_count) FROM pinned_blobs", 1)
			out := filepath.Join(h.root, "home", dir, "out")
			must(t, os.WriteFile(out, []byte("abc"), 0600))
			want := proto.SystemError
			switch tc {
			case "scan":
				blocked := filepath.Join(h.root, "home", dir, "unreadable")
				must(t, os.Mkdir(blocked, 0000))
				defer os.Chmod(blocked, 0700)
			case "stage":
				h.task(fmt.Sprintf(`"after":[%q],"inputs":{"a":%q}`, id, dir+"out"))
				h.number("SELECT count(*) FROM pinned_inputs WHERE pin_state='deferred'", 1)
				stage := filepath.Join(h.root, "_internal", "stage")
				must(t, os.Rename(stage, stage+".bak"))
				must(t, os.WriteFile(stage, nil, 0600))
			case "cascade":
				want = proto.RunFailed
				service := h.task(fmt.Sprintf(`"mode":"service","parent":%q`, id))
				grandchild := h.task(fmt.Sprintf(`"parent":%q,"inputs":{"a":"source"}`, service.ID))
				h.task(fmt.Sprintf(`"after":[%q]`, grandchild.ID))
				h.task(fmt.Sprintf(`"after":[%q]`, service.ID))
				deleted := h.task(fmt.Sprintf(`"parent":%q`, id))
				h.write("UPDATE tasks SET is_deleted=1 WHERE task_id=?", deleted.ID)
			}
			go run()
			finish()
			for range 2 {
				select {
				case task := <-done:
					if task.ID != id || task.State != proto.Failed || task.Result == nil || task.Result.Error == nil || task.Result.Error.Code != want || task.Result.Error.Retryable != (want == proto.SystemError) {
						t.Fatal(task)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("terminal replay hung")
				}
			}
			h.number("SELECT count(*) FROM compute_ledger JOIN tasks USING(task_id) WHERE mode='call' AND seg_end_at=ended_at AND last_resumed_at IS NULL", 1)
			h.number("SELECT sum(active_pin_count) FROM pinned_blobs", 0)
			h.number("SELECT count(*) FROM pinned_inputs", 0)
			if tc == "stage" {
				// Failed downstream staging does not hide the producer's visible output.
				h.number("SELECT sum(visible_output_bytes) FROM tasks", 3)
				return
			}
			if tc != "cascade" {
				h.number("SELECT sum(visible_output_bytes) FROM tasks", 0)
				return
			}
			h.number("SELECT count(*) FROM tasks WHERE mode='service' AND state='running'", 1)
			h.number("SELECT count(*) FROM tasks WHERE parent_task_id IS NOT NULL AND state='canceled' AND quote_refunded=1", 1)
			h.number("SELECT count(*) FROM tasks WHERE state='failed' AND json_extract(result_json,'$.error.code')='upstream_failed' AND quote_refunded=1", 1)
			h.number("SELECT count(*) FROM tasks JOIN task_deps USING(task_id) WHERE state='queued' AND after_task_id=(SELECT task_id FROM tasks WHERE mode='service') AND satisfied=0", 1)
			h.number("SELECT count(*) FROM tasks WHERE is_deleted=1 AND state='queued' AND quote_refunded=0", 1)
			h.number("SELECT sum(used_tasks) FROM quotes", 4)
		})
	}
}

func TestDeferredKindInputs(t *testing.T) {
	dir := t.TempDir()
	manifest := `{"kind":"external","title":"test","description":"test","modes":["batch"],"exec":["true"],
 "inputs":{"src":"source"},"required_inputs":["src"],
 "params":{"properties":{"s":{"type":"string"},"n":{"type":"number"},"i":{"type":"integer"},"b":{"type":"boolean"},"a":{"type":"array"},"o":{"type":"object"}}}}`
	must(t, os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0600))
	reg, err := kinds.New("cgroup_bwrap", func() error { return nil })
	must(t, err)
	must(t, reg.Load([]string{dir}, true, "http://localhost"))
	h := harnessWithKinds(t, unexpectedExecutor{t}, nil, reg)
	for _, params := range []string{`"s":null`, `"n":"1"`, `"i":1.5`, `"b":1`, `"a":{}`, `"o":[]`} {
		h.post("quotes", strings.Replace(body(`"params":{`+params+`}`), "echo", "external", 1), 400)
	}
	for kind, params := range map[string]string{"py.run": `{"script":"src"}`, "external": `{"s":"","n":1.2,"i":2.0,"b":true,"a":[],"o":{}}`} {
		spec := strings.Replace(body(`"params":`+params), "echo", kind, 1)
		var q proto.Quote
		must(t, json.Unmarshal(h.post("quotes", spec, 201), &q))
		h.post("tasks", spec, 400)
		child := strings.TrimSuffix(spec, "}") + `,"quote":"` + q.ID + `","after":["@up"],"inputs":{"src":"@up/payload.bin"}}`
		tasks := h.batch(`{"tasks":{"up":` + body("") + `,"down":` + child + `}}`)
		if tasks["down"].Inputs["src"].File != tasks["up"].Dir+"payload.bin" {
			t.Fatal(tasks)
		}
	}
}

type failedStats struct{ backend.LocalBackend }

func (*failedStats) Start(s backend.Spec) (backend.Run, error) {
	done := make(chan backend.Exit, 1)
	done <- backend.Exit{Err: errors.New("read cpu.stat: I/O error")}
	return backend.Run{Handle: backend.Handle{TaskID: s.TaskID, DispatchID: s.DispatchID, Ref: "test"}, Release: func(bool) error { return nil }, Done: done}, nil
}
func TestWorkerStatsFailure(t *testing.T) {
	h := newHarness(t, nil, &failedStats{})
	task := h.wait(h.task("").ID)
	if task.State != proto.Failed || task.Result.Error.Code != proto.SystemError || !task.Result.Error.Retryable {
		t.Fatal(task)
	}
}
