package e2e

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/proto"
	_ "modernc.org/sqlite"
)

type daemon struct {
	t                              *testing.T
	bin, conf, db, url, key, other string
	cmd                            *exec.Cmd
	*api.Client
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	end := time.Now().Add(8 * time.Second)
	for !ok() {
		if time.Now().After(end) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
func start(t *testing.T, bin string, cpu int) *daemon {
	root := t.TempDir()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	check(t, e)
	addr := ln.Addr().String()
	check(t, ln.Close())
	d := &daemon{bin: bin, t: t, url: "http://" + addr, conf: filepath.Join(root, "server.toml"), db: filepath.Join(root, "db.sqlite")}
	check(t, os.WriteFile(d.conf, []byte(fmt.Sprintf(`[server]
listen=%q
data_root=%q
db_path=%q
[backend]
total_cpu=%d
[price]
cpu_per_core_min=%d.0
`, addr, root, d.db, cpu, cpu)), 0600))
	admin := func(args ...string) string {
		cmd := exec.Command(bin, append([]string{"admin", "--config", d.conf}, args...)...)
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("admin: %v %s", e, b)
		}
		return strings.TrimSpace(string(b))
	}
	admin("user", "create", "alice")
	admin("user", "create", "bob")
	d.key = admin("key", "create", "alice")
	d.other = admin("key", "create", "bob")
	d.Client = api.New(d.url, d.key, nil)
	t.Cleanup(d.stop)
	d.serve()
	return d
}
func (d *daemon) serve() {
	d.cmd = exec.Command(d.bin, "serve", "--config", d.conf)
	d.cmd.Stderr = os.Stderr
	check(d.t, d.cmd.Start())
	eventually(d.t, func() bool { _, e := d.Info(d.t.Context()); return e == nil })
}
func (d *daemon) stop() {
	if d.cmd != nil {
		d.cmd.Process.Signal(syscall.SIGTERM)
		if e := d.cmd.Wait(); e != nil {
			d.t.Error(e)
		}
		d.cmd = nil
	}
}
func dbAt(t *testing.T, p string) *sql.DB {
	db, e := sql.Open("sqlite", p+"?_pragma=busy_timeout(5000)")
	check(t, e)
	t.Cleanup(func() { db.Close() })
	return db
}
func change(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	r, e := db.Exec(q, args...)
	check(t, e)
	n, e := r.RowsAffected()
	check(t, e)
	if n == 0 {
		t.Fatalf("no rows changed: %s", q)
	}
}
func (d *daemon) count() int {
	p, e := d.ListTasks(d.t.Context(), proto.ListTasksRequest{Limit: 1000})
	check(d.t, e)
	return len(p.Items)
}

type pair struct {
	client
	aa, bb *daemon
}

func (p pair) use(addr, key string) {
	p.write("[routing.affinity]\nkey='label:campaign'\n" + server("aa", addr, key) + server("bb", p.bb.url, p.bb.key))
}
func (p pair) proxy(handler func(http.ResponseWriter, *http.Request, http.Handler)) {
	target, e := url.Parse(p.aa.url)
	check(p.t, e)
	backend := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler(w, r, backend) }))
	p.t.Cleanup(srv.Close)
	p.use(srv.URL, p.aa.key)
}
func TestDual(t *testing.T) {
	bin, daemonBin := binary(t, "seancer"), binary(t, "seancerd")
	for name, test := range map[string]func(pair){"lifecycle": lifecycle, "confirmation": confirmation, "leases": leases, "gc": isolation, "chain": retryChain} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := pair{client{t, bin, dir, filepath.Join(dir, "client.toml")}, start(t, daemonBin, 1), start(t, daemonBin, 3)}
			p.use(p.aa.url, p.aa.key)
			test(p)
		})
	}
}

func retryChain(p pair) {
	t := p.t
	p.write("[retry]\nmax_attempts=2\nswitch_server=false\n" + server("aa", p.aa.url, p.aa.key))
	check(t, os.WriteFile(filepath.Join(p.dir, "chain.json"), []byte(`{"x-batch":"keep","tasks":{
		"a":{"kind":"echo","x-task":"abc","params":{"fail":{"code":"system_error","retryable":true,"message":"injected"}}},
		"b":{"kind":"echo","after":["a"]}}}`), 0600))
	tasks := p.run(4, "run", "-f", "chain.json", "--wait", "0")["tasks"].(obj)
	b := tasks["b"].(obj)["handle"].(string)
	eventually(t, func() bool { return p.run(0, "status", b)["state"] == "failed" })
	success := p.run(0, "run", "echo", "--wait", "10s")["handle"].(string)
	p.run(0, "wait", b, success, "--any", "--timeout", "10s")
	p.run(1, "wait", b, "--timeout", "10s")

	db := dbAt(t, filepath.Join(p.dir, "state/state.sqlite3"))
	for _, table := range []string{"runs", "retry_leases"} {
		var body []byte
		check(t, db.QueryRow("SELECT body_json FROM "+table+" WHERE endpoint='tasks_batch'").Scan(&body))
		var req obj
		check(t, json.Unmarshal(body, &req))
		var taskExt any
		for _, task := range req["tasks"].(obj) {
			if x := task.(obj)["x-task"]; x != nil {
				taskExt = x
			}
		}
		if req["x-batch"] != "keep" || taskExt != "abc" {
			t.Errorf("%s lost extensions: %s", table, body)
		}
	}
}

func lifecycle(p pair) {
	t := p.t
	ctx := t.Context()
	info := p.run(0, "servers")["servers"].(obj)
	if info["aa"].(obj)["instance_id"] == info["bb"].(obj)["instance_id"] {
		t.Fatal(info)
	}
	p.run(0, "kinds")
	p.run(0, "kind", "echo@1")
	check(t, os.WriteFile(filepath.Join(p.dir, "input"), []byte("payload"), 0600))
	plan := p.run(0, "plan", "echo", "--in", "x=input")["placement"].(obj)
	files, e := p.aa.ListFiles(ctx, proto.ListFilesRequest{})
	check(t, e)
	if plan["order"].([]any)[0] != "aa" || len(files.Items) != 0 || p.aa.count()+p.bb.count() != 0 {
		t.Fatal(plan)
	}
	events := func() []obj { return p.run(0, "events", "--sub", "s1")["events"].([]obj) }
	publish := func(d *daemon) {
		_, err := d.PostEvent(ctx, proto.PublishEventRequest{Type: "x.custom", Data: json.RawMessage(`{"n":1}`)})
		check(t, err)
	}
	publish(p.aa)
	if len(events()) != 0 {
		t.Fatal("history replayed")
	}
	p.run(0, "run", "echo", "--mode", "call", "--wait", "0", "--set", "sleep_s=0.1")
	if len(events()) != 0 {
		t.Fatal("call produced events")
	}
	publish(p.aa)
	p.run(0, "emit", "bb", "x.custom", "--data", `{"n":1}`)
	if got := events(); len(got) != 2 || got[0]["server"] == got[1]["server"] || got[0]["type"] != "x.custom" {
		t.Fatal(got)
	}
	h := p.run(4, "run", "echo", "--in", "x=input", "--wait", "0", "--set", "write_bytes=12", "--set", "sleep_s=0.2")["handle"].(string)
	p.run(0, "status", h)
	p.run(0, "wait", h)
	if upload := p.run(0, "plan", "echo", "--in", "x=input", "--server", h[:2])["uploads"].([]any)[0].(obj); upload["skip"] != true || upload["size_bytes"] != float64(7) {
		t.Fatal(upload)
	}
	result := p.run(0, "result", h, "--fetch", "auto", "-o", "out")
	if result["outputs"].(obj)["payload"].(obj)["local"] != "out/payload.bin" {
		t.Fatal(result)
	}
	b, e := os.ReadFile(filepath.Join(p.dir, "out/payload.bin"))
	check(t, e)
	if len(b) != 12 {
		t.Fatal(len(b))
	}
	alt := "out/payload-" + h[3:] + ".bin"
	check(t, os.WriteFile(filepath.Join(p.dir, "out/payload.bin"), []byte("keep"), 0600))
	fetch := func() obj {
		return p.run(0, "result", h, "--fetch", "auto", "-o", "out")["outputs"].(obj)["payload"].(obj)
	}
	if out := fetch(); out["local"] != alt {
		t.Fatal(out)
	}
	if out := fetch(); out["local"] != nil {
		t.Fatal(out)
	}
	if b, e := os.ReadFile(filepath.Join(p.dir, "out/payload.bin")); e != nil || string(b) != "keep" {
		t.Fatal(string(b), e)
	}
	if log := p.run(0, "logs", h, "--tail", "1")["log"].(string); strings.Count(log, "\n") != 1 {
		t.Fatal(log)
	}
	if len(events()) == 0 {
		t.Fatal("missing events")
	}
	p.run(2, "events", "--sub", "s1", "--task", h)
	service := p.run(4, "run", "echo", "--mode", "service", "--wait", "0", "--set", "sleep_s=15")["handle"].(string)
	p.run(0, "cancel", service)
	p.run(6, "wait", service)
	check(t, os.WriteFile(filepath.Join(p.dir, "flow.yml"), []byte(`tasks:
  a: {kind: echo, params: {write_bytes: 8}}
  b:
    kind: echo
    after: [a]
    inputs: {x: "@a/payload.bin"}
  c: {kind: echo, after: ["@b"]}
`), 0600))
	flow := p.run(0, "run", "-f", "flow.yml", "--wait", "15s")
	if len(flow["tasks"].(obj)) != 3 {
		t.Fatal(flow)
	}
	check(t, os.WriteFile(filepath.Join(p.dir, "stop.yml"), []byte(`tasks:
  stuck:
    kind: echo
    labels: {campaign: pinned}
    params: {fail: {code: system_error, retryable: true, message: injected}}
`), 0600))
	stopped := p.run(1, "run", "-f", "stop.yml", "--wait", "10s")["tasks"].(obj)["stuck"].(obj)
	if stopped["error_code"] != "retry_stopped" || stopped["message"] == "" {
		t.Fatal(stopped)
	}
	p.aa.stop()
	db := dbAt(t, p.aa.db)
	change(t, db, "UPDATE task_events SET time='2000-01-01T00:00:00Z'")
	p.aa.serve()
	eventually(t, func() bool {
		var n int
		check(t, db.QueryRow("SELECT count(*) FROM task_events").Scan(&n))
		return n == 0
	})
	gap := false
	for _, ev := range events() {
		if ev["gap"] == true {
			gap = true
		}
	}
	if !gap || len(events()) != 0 {
		t.Fatal("gap missing or repeated")
	}
	p.run(0, "usage")
	p.run(0, "gc", "--uploads", "0s", "--task-files", "0s", "--dry-run")
	p.run(0, "purge", "--all-servers", "--delete", "tasks,data", "--yes")

	// Occupy the last slot between quote and submission, without fabricating a quote.
	var canceled atomic.Bool
	var once sync.Once
	p.proxy(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == "POST" && r.URL.Path == "/v1/tasks" {
			once.Do(func() {
				blocker, e := p.aa.SubmitTask(ctx, proto.TaskRequest{Kind: "echo", Mode: proto.Service, Resources: proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 60}, Params: json.RawMessage(`{"sleep_s":15}`)})
				if e != nil || blocker.ID == "" {
					t.Errorf("blocker: %v", e)
				}
			})
		}
		if strings.HasSuffix(r.URL.Path, "/cancel") && r.URL.Query().Get("if_version") == "1" {
			canceled.Store(true)
		}
		next.ServeHTTP(w, r)
	})
	switched := p.run(0, "run", "echo", "--wait", "10s")
	if !canceled.Load() || !strings.HasPrefix(switched["handle"].(string), "bb/") {
		t.Fatal(switched)
	}
	p.run(0, "purge", "--all-servers", "--cancel", "--delete", "outputs,tasks,data", "--yes")
}

func isolation(p pair) {
	t := p.t
	ctx := t.Context()
	f := filepath.Join(p.dir, "local")
	check(t, os.WriteFile(f, []byte("old"), 0600))
	put := func(path string) { p.run(0, "files", "put", f, path) }
	put("aa:foo.bin")
	put("aa:live")
	put("aa:gone")
	put("aa:recent")
	db := dbAt(t, filepath.Join(p.dir, "state/state.sqlite3"))
	change(t, db, "UPDATE uploads SET last_used_at=0 WHERE remote_path='recent'")
	p.run(0, "run", "echo", "--in", "x=aa:recent")
	p.run(0, "purge", "--server", "aa", "--delete", "tasks", "--yes")
	p.run(0, "gc", "--uploads", "1h", "--server", "aa")
	d, err := p.aa.GetFile(ctx, proto.GetFileRequest{Path: "recent"})
	check(t, err)
	d.Body.Close()
	put("bb:other")
	p.use(p.aa.url, p.aa.other)
	put("aa:bob")
	p.use(p.aa.url, p.aa.key)
	for _, name := range []string{"foo.bin", "bob", "other"} {
		body := "old"
		if name == "foo.bin" {
			body = "new"
		}
		_, _, e := p.aa.PutFile(ctx, proto.PutFileRequest{Name: name, Body: strings.NewReader(body)})
		check(t, e)
	}
	finished := p.run(0, "run", "echo", "--server", "aa", "--set", "write_bytes=9")["handle"].(string)
	kept := p.run(0, "run", "echo", "--server", "aa", "--set", "write_bytes=10")["handle"].(string)
	live := p.run(4, "run", "echo", "--in", "x=aa:live", "--in", "y=aa:echo/"+kept[3:]+"/payload.bin", "--set", "sleep_s=20", "--wait", "0")["handle"].(string)
	p.run(0, "gc", "--uploads", "0s", "--task-files", "0s", "--server", "aa")
	for _, tc := range []struct {
		c    *api.Client
		name string
		keep bool
	}{
		{p.aa.Client, "foo.bin", true}, {p.aa.Client, "bob", true}, {p.aa.Client, "other", true}, {p.aa.Client, "live", true}, {p.aa.Client, "gone", false},
		{p.aa.Client, "echo/" + finished[3:] + "/payload.bin", false}, {p.aa.Client, "echo/" + kept[3:] + "/payload.bin", true},
		{p.bb.Client, "other", true}, {api.New(p.aa.url, p.aa.other, nil), "bob", true},
	} {
		d, e := tc.c.GetFile(ctx, proto.GetFileRequest{Path: tc.name})
		if e == nil {
			d.Body.Close()
		}
		if (e == nil) != tc.keep {
			t.Errorf("%s want kept=%t, err=%v", tc.name, tc.keep, e)
		}
	}
	p.run(0, "status", finished)
	p.run(0, "cancel", live)
}

// Forward the full request and consume the real response before cutting the
// client connection. A replay must use exactly the same stored wire body.
func confirmation(p pair) {
	t := p.t
	var mode atomic.Int32
	var mu sync.Mutex
	bodies := map[string][]string{}
	p.proxy(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method != "POST" || r.URL.Path != "/v1/tasks" {
			next.ServeHTTP(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		var req proto.TaskRequest
		if e := json.Unmarshal(b, &req); e != nil {
			t.Error(e)
		}
		mu.Lock()
		bodies[req.RequestID] = append(bodies[req.RequestID], string(b))
		mu.Unlock()
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		switch mode.Load() {
		case 1:
			mode.Store(0)
			panic(http.ErrAbortHandler)
		case 2:
			mode.Store(0)
			fallthrough
		case 3:
			w.WriteHeader(500)
			io.WriteString(w, `{"error":{"code":"internal","message":"injected"}}`)
			return
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	})
	run := func(exit int, id string) obj { return p.run(exit, "run", "echo", "--run-id", id) }
	for i := 1; i <= 2; i++ {
		mode.Store(int32(i))
		run(0, fmt.Sprint(i))
		if p.aa.count() != i || p.bb.count() != 0 {
			t.Fatal("duplicate or switched server")
		}
	}
	mu.Lock()
	if len(bodies) != 2 {
		t.Error("request id changed")
	}
	for id, v := range bodies {
		if id == "" || len(v) != 2 || v[0] != v[1] {
			t.Error("incorrect replay", id)
		}
	}
	mu.Unlock()
	db := dbAt(t, filepath.Join(p.dir, "state/state.sqlite3"))
	mode.Store(3)
	if run(5, "old")["error_code"] != "submit_unknown" {
		t.Fatal("expected ambiguous submission")
	}
	change(t, db, "UPDATE runs SET first_sent_at=? WHERE run_id='old'", time.Now().Add(-23*time.Hour).UnixNano())
	var id string
	check(t, db.QueryRow("SELECT request_id FROM runs WHERE run_id='old'").Scan(&id))
	mu.Lock()
	n := len(bodies[id])
	mu.Unlock()
	if run(5, "old")["error_code"] != "idempotency_expired" {
		t.Fatal("unsafe confirmation")
	}
	mu.Lock()
	if len(bodies[id]) != n {
		t.Error("replayed expired request")
	}
	mu.Unlock()
	run(5, "deleted")
	mode.Store(0)
	p.run(0, "purge", "--server", "aa", "--cancel", "--delete", "tasks", "--yes")
	if v := run(5, "deleted"); v["error_code"] != "idempotency_deleted" {
		t.Fatal(v)
	}
	if v := run(5, "1"); v["error_code"] != "idempotency_deleted" {
		t.Fatal(v)
	}
}

func leases(p pair) {
	t := p.t
	entered := make(chan struct{})
	var sends, batches atomic.Int32
	target, err := url.Parse(p.bb.url)
	check(t, err)
	backend := httputil.NewSingleHostReverseProxy(target)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/tasks/batch" {
			batches.Add(1)
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(second.Close)
	p.bb.url = second.URL
	var original string
	p.proxy(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == "POST" && r.URL.Path == "/v1/tasks/batch" {
			batches.Add(1)
		}
		if r.Method == "POST" && r.URL.Path == "/v1/tasks" {
			n := sends.Add(1)
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			var task proto.Task
			if e := json.Unmarshal(rec.Body.Bytes(), &task); e != nil {
				t.Error(e)
			}
			if n == 1 {
				original = task.ID
				close(entered)
				<-r.Context().Done()
				return
			}
			if n == 2 && task.ID != original {
				t.Error("wrong replay")
			}
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
			return
		}
		next.ServeHTTP(w, r)
	})
	a := p.cmd("run", "echo", "--run-id", "r1", "--label", "campaign=concurrent")
	check(t, a.Start())
	defer func() {
		if a.ProcessState == nil {
			a.Process.Kill()
			a.Wait()
		}
	}()
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("no submission")
	}
	db := dbAt(t, filepath.Join(p.dir, "state/state.sqlite3"))
	lease := func() (int, string) {
		var epoch int
		var id string
		check(t, db.QueryRow("SELECT lease_epoch,request_id FROM runs WHERE run_id='r1'").Scan(&epoch, &id))
		return epoch, id
	}
	old, id := lease()
	// The first client's HTTP response is still blocked.
	p.run(3, "run", "echo", "--server", "bb", "--label", "campaign=concurrent")
	b := p.run(4, "run", "echo", "--run-id", "r1", "--wait", "1s")
	if _, ok := b["handle"]; ok || sends.Load() != 1 || id == "" {
		t.Fatal(b)
	}
	check(t, a.Process.Kill())
	a.Wait()
	if a.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatal("expected SIGKILL")
	}
	change(t, db, "UPDATE runs SET lease_expires_at=0 WHERE run_id='r1'")
	v := p.run(0, "run", "echo", "--run-id", "r1")
	epoch, replayed := lease()
	if epoch != old+1 || replayed != id || v["handle"] != "aa/"+original || sends.Load() != 2 || p.aa.count() != 1 || p.bb.count() != 0 {
		t.Fatal(v, epoch, old)
	}
	check(t, os.WriteFile(filepath.Join(p.dir, "chain.yml"), []byte(`tasks:
  a:
    kind: echo
    params: {fail: {code: system_error, retryable: true, message: injected}}
  b: {kind: echo, after: [a]}
`), 0600))
	chain := p.run(4, "run", "-f", "chain.yml", "--wait", "0")["tasks"].(obj)
	ha, hb := chain["a"].(obj)["handle"].(string), chain["b"].(obj)["handle"].(string)
	eventually(t, func() bool { return p.run(0, "status", hb)["state"] == "failed" })
	if p.run(0, "status", ha)["error"].(obj)["code"] != "system_error" || p.run(0, "status", hb)["error"].(obj)["code"] != "upstream_failed" {
		t.Fatal(chain)
	}
	if batches.Load() != 1 {
		t.Fatal("read triggered retry")
	}
	x, y := p.cmd("wait", ha, "--timeout", "10s"), p.cmd("wait", hb, "--timeout", "10s")
	var bx, by bytes.Buffer
	x.Stdout = &bx
	y.Stdout = &by
	check(t, x.Start())
	check(t, y.Start())
	x.Wait()
	y.Wait()
	if x.ProcessState.ExitCode() != 1 || y.ProcessState.ExitCode() != 1 || batches.Load() != 2 || p.aa.count()+p.bb.count() != 5 {
		t.Fatal(batches.Load(), bx.String(), by.String())
	}
	for _, b := range []*bytes.Buffer{&bx, &by} {
		var data obj
		check(t, json.Unmarshal(b.Bytes(), &data))
		for _, attempt := range data["attempts"].([]any) {
			h := attempt.(obj)["handle"].(string)
			placement := p.run(0, "explain", h)["placement"].(obj)
			if placement["server"] != h[:2] || placement["reason"] == "" || len(placement["candidates"].([]any)) == 0 {
				t.Fatal(h, placement)
			}
		}
		if len(data["attempts"].([]any)) != 2 {
			t.Fatal(data)
		}
	}
}
