package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func TestMain(m *testing.M) { backend.MaybeRunWrapper(); os.Exit(m.Run()) }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	t              *testing.T
	db             *store.Store
	h              http.Handler
	dir, uid, a, b string
}

func setup(t *testing.T) *fixture { return setupInterval(t, 0) }
func setupInterval(t *testing.T, interval time.Duration) *fixture {
	return setupConfig(t, interval, config.Defaults(), nil)
}
func setupConfig(t *testing.T, interval time.Duration, c config.Config, sample func() scheduler.HostMetrics) *fixture {
	root := t.TempDir()
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(root, "db"), 20, 1)
	must(t, err)
	t.Cleanup(func() { db.Close() })
	files := storage.New(db, root, 20)
	must(t, files.Identity())
	uid, err := db.CreateUser(ctx, "a", nil, files.Prepare)
	must(t, err)
	_, err = db.CreateUser(ctx, "b", nil, files.Prepare)
	must(t, err)
	a, err := db.CreateKey(ctx, "a", "")
	must(t, err)
	b, err := db.CreateKey(ctx, "b", "")
	must(t, err)
	reg, err := kinds.New("basic", nil)
	must(t, err)
	must(t, reg.Load(c.Kinds.Dirs, false, ""))
	c.Limits.Upload = 20
	admission := scheduler.New(c, db, files, reg, nil)
	admission.QuotaInterval = interval
	admission.SampleHost = sample
	admission.Start(&backend.LocalBackend{})
	t.Cleanup(admission.Close)
	handler := routes(c, db, files, reg, admission)
	return &fixture{t, db, handler, filepath.Join(root, "users", uid), uid, a, b}
}
func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	must(f.t, f.db.WriteTx(f.t.Context(), func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }))
}
func (f *fixture) request(key, method, path, body string, want int) string {
	f.t.Helper()
	r := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w.Body.String()
}

func (f *fixture) usage(data, tasks, used int64) {
	f.t.Helper()
	var u proto.Usage
	must(f.t, json.Unmarshal([]byte(f.request(f.a, "GET", "usage", "", 200)), &u))
	if u.Storage.DataBytes != data || u.Storage.TasksBytes != tasks || u.Storage.UsedBytes != used {
		f.t.Fatal(u)
	}
}

func TestPinnedData(t *testing.T) {
	f := setup(t)
	pin := func(name string) {
		must(t, os.Link(filepath.Join(f.dir, "home/data/a"), filepath.Join(f.dir, "_internal/pinned", name)))
		f.exec("UPDATE pinned_blobs SET active_pin_count=2 WHERE visible_refs=1")
	}
	f.request(f.a, "PUT", "files/a", "old", 201)
	pin("first")
	f.request(f.a, "PUT", "files/a", strings.Repeat("a", 18), 507)
	f.request(f.a, "PUT", "files/a", "newer", 200)
	f.usage(5, 0, 8)
	pin("second")
	f.request(f.a, "DELETE", "files/a", "", 200)
	f.request(f.a, "GET", "files/a", "", 404)
	f.usage(0, 0, 8)
	for name, want := range map[string]string{"first": "old", "second": "newer"} {
		data, err := os.ReadFile(filepath.Join(f.dir, "_internal/pinned", name))
		must(t, err)
		if string(data) != want {
			t.Fatal(string(data))
		}
	}
	var used int64
	must(t, f.db.ReadDB().QueryRow("SELECT used_bytes FROM storage_ledger ORDER BY segment_id DESC LIMIT 1").Scan(&used))
	if used != 8 {
		t.Fatal("ledger did not close at old usage", used)
	}
}

func TestTaskFilesAndToken(t *testing.T) {
	f := setup(t)
	now := store.Now()
	f.exec(`INSERT INTO quotes(quote_id,user_id,kind,mode,cpu,memory_mb,max_runtime_s,max_tasks,price_unit,compute_per_min,created_at,expires_at)
 VALUES('q',?,'echo','service',1,1,60,1,'CNY',1,?,?)`, f.uid, store.Stamp(now), store.Stamp(now.Add(time.Hour)))
	f.exec(`INSERT INTO tasks(task_id,task_seq,user_id,kind,mode,state,dir,cpu,memory_mb,max_runtime_s,quote_id,quote_snapshot_json,created_at,visible_output_bytes,last_resumed_at)
 VALUES('t',1,?,'echo','service','running','echo/t/',1,1,60,'q','{}',?,6,?)`, f.uid, store.Stamp(now), store.Stamp(now))
	f.exec("INSERT INTO task_tokens(token_sha256,task_id,user_id,created_at) VALUES(?,'t',?,?)", fmt.Sprintf("%x", sha256.Sum256([]byte("temporary"))), f.uid, store.Stamp(now))
	f.request("temporary", "GET", "info", "", 200)
	f.request("temporary", "GET", "relays/bb/v1/info", "", 401)
	start := now.Add(-time.Minute)
	f.exec("UPDATE tasks SET last_resumed_at=?", store.Stamp(start))
	f.exec("INSERT INTO compute_ledger VALUES(NULL,'t',?,?,?,0,1,0)", f.uid, store.Stamp(start), store.Stamp(start))
	for range 2 {
		u, err := f.db.Usage(t.Context(), f.uid, &start)
		must(t, err)
		if u.Cost.Compute < 1 || u.Cost.Compute > 1.5 || u.Tasks.Running != 1 || u.Tasks.Service != 1 {
			t.Fatal(u)
		}
		must(t, f.db.Tick(t.Context(), false))
	}
	f.request("temporary", "POST", "purge", "", 401)
	f.exec("UPDATE task_tokens SET expires_at=?", store.Stamp(now.Add(-time.Second)))
	f.request("temporary", "GET", "info", "", 401)
	f.exec("UPDATE task_tokens SET expires_at=NULL,revoked_at=?", store.Stamp(now))
	f.request("temporary", "GET", "info", "", 401)
	dir := filepath.Join(f.dir, "home/echo/t")
	must(t, os.MkdirAll(dir+"/sub", 0700))
	must(t, os.WriteFile(dir+"/sub/out", []byte("data"), 0600))
	must(t, os.WriteFile(dir+"/log", []byte("ok"), 0600))
	must(t, os.Symlink("../../../_internal", dir+"/escape"))
	f.request(f.a, "GET", "files/echo/t/escape/pinned", "", 400)
	f.request(f.a, "GET", "files?dir=echo/t/escape", "", 400)
	f.request(f.b, "GET", "files?dir=echo/t", "", 404)
	f.request(f.b, "GET", "files/echo/t/log", "", 404)
	f.request(f.b, "DELETE", "files/echo/t/", "", 404)
	f.request(f.a, "GET", "files/echo/t/", "", 400)
	if f.request(f.a, "GET", "files/echo/t/log", "", 200) != "ok" {
		t.Fatal("log")
	}
	var list proto.ListFilesResponse
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "files?dir=echo/t/sub", "", 200)), &list))
	if len(list.Items) != 1 || list.Items[0].Path != "echo/t/sub/out" || list.Items[0].SHA256 != "" {
		t.Fatal(list)
	}
	for _, state := range []string{"running", "queued"} {
		f.exec("UPDATE tasks SET state=?", state)
		var e proto.ErrorResponse
		must(t, json.Unmarshal([]byte(f.request(f.a, "DELETE", "files/echo/t/log", "", 409)), &e))
		if e.Error.Reason != proto.NotTerminal {
			t.Fatal(e)
		}
	}
	f.exec("UPDATE tasks SET state='succeeded'")
	f.request(f.a, "DELETE", "files/echo/t/log", "", 200)
	f.usage(0, 4, 4)
	// Directory removal must transfer pinned output bytes to orphan usage.
	pinned := filepath.Join(f.dir, "_internal/pinned/out")
	must(t, os.Link(dir+"/sub/out", pinned))
	fi, err := os.Stat(pinned)
	must(t, err)
	stat := fi.Sys().(*syscall.Stat_t)
	f.exec("INSERT INTO pinned_blobs VALUES('out',?,?,4,NULL,1,1)", f.uid, fmt.Sprintf("%d:%d", stat.Dev, stat.Ino))
	f.request(f.a, "DELETE", "files/echo/t/", "", 200)
	data, err := os.ReadFile(pinned)
	must(t, err)
	if string(data) != "data" {
		t.Fatal("lost pinned output")
	}
	f.usage(0, 0, 4)
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "files?dir=echo/t", "", 200)), &list))
	if len(list.Items) != 0 || list.Items == nil {
		t.Fatal(list)
	}
}

func TestQuotaRefresh(t *testing.T) {
	f := setupInterval(t, 25*time.Millisecond)
	f.exec("UPDATE users SET quota_bytes=4096")
	var v proto.Task
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks", `{"kind":"echo","params":{"sleep_s":20},"resources":{"cpu":1,"memory_mb":128,"max_runtime_s":30}}`, 201)), &v))
	path := "tasks/" + v.ID
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", path+"?until=started&wait=2", "", 200)), &v))
	if v.State != proto.Running {
		t.Fatal(v)
	}
	live := filepath.Join(f.dir, "home", v.Dir, "live")
	must(t, os.WriteFile(live, make([]byte, 1024), 0600))
	deadline := time.Now().Add(2 * time.Second)
	var size, version, events, old int64
	for size < 1024 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		must(t, f.db.ReadDB().QueryRow("SELECT visible_output_bytes,version,(SELECT count(*) FROM task_events),coalesce((SELECT used_bytes FROM storage_ledger ORDER BY segment_id DESC LIMIT 1),0) FROM tasks").Scan(&size, &version, &events, &old))
	}
	if size < 1024 || version != 2 || events != 2 || old >= 1024 {
		t.Fatal(size, version, events, old)
	}
	must(t, os.Truncate(live, 8192))
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", path+"?wait=2", "", 200)), &v))
	if v.State != proto.Failed || v.Result.Error.Code != proto.LimitExceeded || v.Result.Error.Retryable || v.Version != 3 {
		t.Fatal(v)
	}
}

func TestQuotaStopsOnlyGrowth(t *testing.T) {
	f := setupInterval(t, 50*time.Millisecond)
	f.exec("UPDATE users SET quota_bytes=1048576")
	start := func(extra string) proto.Task {
		var v proto.Task
		raw := `{"kind":"echo",` + extra + `"params":{"sleep_s":20},"resources":{"cpu":1,"memory_mb":128,"max_runtime_s":30}}`
		must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks", raw, 201)), &v))
		must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "tasks/"+v.ID+"?until=started&wait=2", "", 200)), &v))
		if v.State != proto.Running {
			t.Fatal(v)
		}
		return v
	}
	parent := start(`"mode":"service",`)
	other := start("")
	child := start(fmt.Sprintf(`"parent":%q,`, parent.ID))
	grow := func(v proto.Task, kib int) {
		must(t, os.WriteFile(filepath.Join(f.dir, "home", v.Dir, "live"), make([]byte, kib<<10), 0600))
	}
	grow(parent, 600)
	grow(other, 8)
	deadline := time.Now().Add(2 * time.Second)
	for {
		var n int
		must(t, f.db.ReadDB().QueryRow("SELECT count(*) FROM tasks WHERE visible_output_bytes>=8192").Scan(&n))
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("outputs not sampled")
		}
		time.Sleep(10 * time.Millisecond)
	}
	grow(child, 500)
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "tasks/"+child.ID+"?wait=2", "", 200)), &child))
	if child.State != proto.Failed || child.Result.Error.Code != proto.LimitExceeded {
		t.Fatal(child)
	}
	time.Sleep(650 * time.Millisecond) // another log write and multiple inspections
	for _, v := range []proto.Task{parent, other} {
		must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "tasks/"+v.ID, "", 200)), &v))
		if v.State != proto.Running {
			t.Fatal(v)
		}
	}

	// Unlink the open logs so further writes do not change visible bytes.
	for _, v := range []proto.Task{parent, other} {
		must(t, os.Remove(filepath.Join(f.dir, "home", v.Dir, "echo.log")))
	}
	f.exec("UPDATE users SET quota_bytes=524288")
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "tasks/"+parent.ID+"?wait=2", "", 200)), &parent))
	if parent.State != proto.Failed || parent.Result.Error.Code != proto.LimitExceeded {
		t.Fatal(parent)
	}
	time.Sleep(150 * time.Millisecond)
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "tasks/"+other.ID, "", 200)), &other))
	if other.State != proto.Running {
		t.Fatal(other)
	}
}

func TestRelayProxy(t *testing.T) {
	f := setup(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.RequestURI != "/prefix/v1/files/a%20b?x=1&x=2" || r.Header.Get("Range") != "bytes=1-" || r.Header.Get("Authorization") != "" || r.Header.Get(gatewayBudget) != "" || r.Header.Get("X-Seancer-Gateway-Other") != "" || r.Header.Get(gatewayUser) != "a" || r.Header.Get(gatewayKey) != "shared" || r.Header.Get(relayHop) != "1" {
			t.Error("wrong forwarded request")
		}
		w.WriteHeader(206)
		io.Copy(w, r.Body)
	}))
	defer upstream.Close()
	c := config.Defaults()
	c.Relays = []config.Relay{{Name: "bb", URL: upstream.URL + "/prefix", GatewayKey: "shared"}, {Name: "off", Disabled: true}}
	c.Gateway.Enabled = true
	c.Gateway.Key = "shared"
	c.Gateway.AutoCreateUser = new(false)
	files := storage.New(f.db, filepath.Dir(filepath.Dir(f.dir)), 20)
	f.h = routes(c, f.db, files, nil, nil)
	call := func(key string, want int) {
		req := httptest.NewRequest("PUT", "/v1/relays/bb/v1/files/a%20b?x=1&x=2", strings.NewReader("payload"))
		req.Header.Set("Authorization", "Bearer "+f.a)
		req.Header.Set(gatewayBudget, "fake")
		req.Header.Set("X-Seancer-Gateway-Other", "discard")
		req.Header.Set("Range", "bytes=1-")
		if key != "" {
			req.Header.Set(gatewayKey, key)
			req.Header.Set(gatewayUser, "unknown")
		}
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, req)
		if w.Code != want || want == 206 && w.Body.String() != "payload" {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"_gateway/sync", "%5fgateway/sync", "_gateway%2fsync", "_GATEWAY/sync", "_Gateway/sync"} {
		f.request(f.a, "POST", "relays/bb/v1/"+path, "", 401)
	}
	call("shared", 401)
	call("", 206)
	f.request(f.a, "GET", "relays/off/v1/info", "", 404)
	upstream.Close()
	call("", 502)
}

func TestDynamicInfo(t *testing.T) {
	f := setup(t)
	raw := f.request(f.a, "GET", "info", "", 200)
	if strings.Contains(raw, `"multiplier"`) {
		t.Fatal(raw)
	}
	var info proto.Info
	must(t, json.Unmarshal([]byte(raw), &info))
	c := info.Capacity
	if c == nil || c.TotalCPU <= 0 || c.TotalCPU != c.FreeCPU || c.TotalMemoryMB != c.FreeMemoryMB || c.ReservedTasks != 0 {
		t.Fatal(c)
	}
	if info.HostLoad == nil || info.HostLoad.CPUCount < 1 || info.HostLoad.Load1 < 0 || info.HostLoad.Load5 < 0 {
		t.Fatal(info.HostLoad)
	}
}

func TestUserCapacity(t *testing.T) {
	f := setupInterval(t, 50*time.Millisecond)
	f.exec("UPDATE users SET quota_bytes=1048576")
	f.exec("UPDATE users SET max_cpu=2,max_memory_mb=256 WHERE username='a'")
	const small = `{"kind":"echo","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":30}}`
	big := strings.Replace(small, `"cpu":1`, `"cpu":2`, 1)
	over := strings.Replace(small, `"cpu":1`, `"cpu":3`, 1)
	for _, path := range []string{"tasks", "quotes"} {
		f.request(f.a, "POST", path, over, 422)
	}
	var e proto.ErrorResponse
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks/batch", `{"tasks":{"bad":`+over+`}}`, 422)), &e))
	if e.Error.Task != "bad" {
		t.Fatal(e)
	}
	var first proto.Task
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks", strings.Replace(big, `"kind"`, `"params":{"sleep_s":2},"kind"`, 1), 201)), &first))
	f.request(f.a, "GET", "tasks/"+first.ID+"?until=started&wait=2", "", 200)
	var info proto.Info
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "info", "", 200)), &info))
	if info.UserCapacity == nil || info.UserCapacity.UsedCPU != 2 || info.UserCapacity.FreeCPU != 0 || info.UserCapacity.FreeMemoryMB != 128 || info.Limits.Call.CPU != 2 || info.Limits.Batch.MemoryMB != 256 || info.Capacity.FreeCPU <= 0 {
		t.Fatal(info)
	}
	for _, m := range []string{"service", "call"} {
		f.request(f.a, "POST", "tasks", strings.Replace(small, `"kind"`, `"mode":"`+m+`","kind"`, 1), 503)
	}
	var batch proto.BatchTaskResponse
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks/batch", `{"tasks":{"a":`+big+`,"b":`+small+`}}`, 201)), &batch))
	f.exec("UPDATE users SET max_cpu=1 WHERE username='a'")
	var qa, qb proto.Quote
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "quotes", small, 201)), &qa))
	must(t, json.Unmarshal([]byte(f.request(f.b, "POST", "quotes", small, 201)), &qb))
	if qa.StartNow || !qb.StartNow {
		t.Fatal("unexpected quote start_now under per-user cap", qa.StartNow, qb.StartNow)
	}
	var other proto.Task
	must(t, json.Unmarshal([]byte(f.request(f.b, "POST", "tasks", small, 201)), &other))
	get := func(key, id string, wait string) proto.State {
		var v proto.Task
		must(t, json.Unmarshal([]byte(f.request(key, "GET", "tasks/"+id+wait, "", 200)), &v))
		return v.State
	}
	if get(f.b, other.ID, "?wait=2") != proto.Succeeded || get(f.a, first.ID, "") != proto.Running {
		t.Fatal("cross-user blocking or interrupted task")
	}
	if get(f.a, batch.Tasks["b"].ID, "?wait=5") != proto.Succeeded || get(f.a, batch.Tasks["a"].ID, "") != proto.Queued {
		t.Fatal("oversized FIFO head blocked smaller job")
	}
}

func TestSyncAuth(t *testing.T) {
	f := setup(t)
	c := config.Defaults()
	c.Server.ClusterWallet = true
	c.Gateway.Enabled = true
	c.Gateway.Key = "shared"
	files := storage.New(f.db, filepath.Dir(filepath.Dir(f.dir)), 20)
	a := scheduler.New(c, f.db, files, nil, nil)
	f.h = routes(c, f.db, files, nil, a)
	req := store.SyncRequest{Version: 1, EntryID: "entry", IssuedAt: time.Now(), Unit: c.Price.Unit, Users: []store.Credit{}}
	call := func(key, extra, val string, want int) {
		t.Helper()
		data, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", syncPath, strings.NewReader(string(data)))
		if key != "" {
			r.Header.Set(gatewayKey, key)
		}
		if extra != "" {
			r.Header.Add(extra, val)
		}
		w := httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	call("shared", "", "", 200)
	call("wrong", "", "", 401)
	call("", "Authorization", "Bearer "+f.a, 401)
	call("shared", "Authorization", "Bearer temporary", 401)
	call("shared", gatewayUser, "new", 401)
	call("shared", relayHop, "", 401)
	call("shared", gatewayKey, "shared", 401)
	req.Unit = "other"
	call("shared", "", "", 400)
	var n int
	must(t, f.db.ReadDB().QueryRow("SELECT count(*) FROM users").Scan(&n))
	if n != 2 {
		t.Fatal("sync created a user")
	}
	r := httptest.NewRequest("GET", "/v1/usage", nil)
	r.Header.Set("Authorization", "Bearer "+f.a)
	r.Header.Set(gatewayBudget, "fake")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"can_submit":false`) {
		t.Fatal(w.Code, w.Body.String())
	}
	// Proxied /v1/usage with mismatched WorkerID or Unit must keep blocked budget, not overwrite it.
	for _, g := range []store.Grant{
		{Credit: store.Credit{Username: "a", Budget: proto.BudgetUsage{Unit: c.Price.Unit, Balance: 100, CanSubmit: true}}, WorkerID: "other-worker", IssuedAt: time.Now()},
		{Credit: store.Credit{Username: "a", Budget: proto.BudgetUsage{Unit: "WRONG", Balance: 100, CanSubmit: true}}, WorkerID: f.db.InstanceID, IssuedAt: time.Now()},
	} {
		raw, _ := json.Marshal(g)
		r = httptest.NewRequest("GET", "/v1/usage", nil)
		r.Header.Set(gatewayKey, "shared")
		r.Header.Set(gatewayUser, "a")
		r.Header.Set(gatewayBudget, base64.RawURLEncoding.EncodeToString(raw))
		w = httptest.NewRecorder()
		f.h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"can_submit":false`) || strings.Contains(w.Body.String(), `"WRONG"`) {
			t.Fatalf("unexpected usage body for grant %+v: %d %s", g, w.Code, w.Body.String())
		}
	}
}

func TestSyncRejectsRedirect(t *testing.T) {
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("sync followed redirect") }))
	defer dest.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(gatewayKey) != "shared" || r.URL.Path != syncPath {
			t.Error("missing sync credentials")
		}
		http.Redirect(w, r, dest.URL, 307)
	}))
	defer source.Close()
	_, err := exchange(t.Context(), syncClient(), config.Relay{URL: source.URL, GatewayKey: "shared"}, store.SyncRequest{})
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatal(err)
	}
}

func TestTieredPricing(t *testing.T) {
	c := config.Defaults()
	c.Backend.CPU = 16
	c.Price.CPU, c.Price.Memory, c.Price.Storage = .10000011, .8, .03
	c.Price.Tiers = []config.PriceTier{{MinLoad: .5, Multiplier: 2}, {MinLoad: .8, Multiplier: 4}}
	var load float64
	f := setupConfig(t, 0, c, func() scheduler.HostMetrics {
		return scheduler.HostMetrics{Load: &proto.HostLoad{CPUCount: 100, Load5: load}}
	})
	f.exec("UPDATE users SET quota_bytes=1048576")
	info := func(want float64) {
		t.Helper()
		var i proto.Info
		must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "info", "", 200)), &i))
		if i.Price.Multiplier != want || i.Price.StoragePerGBMin != .03 {
			t.Fatal(i.Price)
		}
	}
	info(1)
	const spec = `"kind":"echo","resources":{"cpu":%d,"memory_mb":128,"max_runtime_s":30}`
	quote := func(cpu, count int, want, mult float64) proto.Quote {
		t.Helper()
		var q proto.Quote
		raw := fmt.Sprintf(`{`+spec+`,"count":%d}`, cpu, count)
		must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "quotes", raw, 201)), &q))
		if q.PriceMultiplier != mult {
			t.Fatalf("got multiplier %g want %g", q.PriceMultiplier, mult)
		}
		if q.Price.ComputePerMin != want {
			t.Fatalf("cpu=%d count=%d: got %g want %g", cpu, count, q.Price.ComputePerMin, want)
		}
		return q
	}
	quote(8, 1, 1.800002, 2)
	quote(13, 1, 5.600006, 4)
	q := quote(2, 4, .6, 2)
	checkLedger := func(task proto.Task, want float64) {
		t.Helper()
		var rate, seconds, cost float64
		must(t, f.db.ReadDB().QueryRow("SELECT compute_per_min,run_s,cost FROM compute_ledger WHERE task_id=?", task.ID).Scan(&rate, &seconds, &cost))
		if task.State != proto.Succeeded || task.Quote.Price.ComputePerMin != want || rate != want || seconds <= 0 || cost != seconds*rate/60 {
			t.Fatal(task, rate, seconds, cost)
		}
	}
	// The entire quote is priced at 2x. Consumption at 4x and settlement
	// after pressure drops back to 1x must both use the locked rate.
	load = 80
	info(4)
	var task proto.Task
	body := fmt.Sprintf(`{`+spec+`,"quote":"%s","params":{"sleep_s":0.3}}`, 2, q.ID)
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks", body, 201)), &task))
	path := "tasks/" + task.ID
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", path+"?until=started&wait=3", "", 200)), &task))
	if task.State != proto.Running {
		t.Fatal(task)
	}
	load = 0
	info(1)
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", path+"?wait=4", "", 200)), &task))
	checkLedger(task, .6)
	// One implicit call adds one task, not implicit_max_tasks. Only
	// non-unit multipliers round the final per-minute charge.
	for _, tc := range []struct{ pressure, rate float64 }{{0, c.Price.CPU + c.Price.Memory/8}, {79, .8}} {
		load = tc.pressure
		var call proto.Task
		body := fmt.Sprintf(`{`+spec+`,"mode":"call"}`, 1)
		must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks", body, 200)), &call))
		checkLedger(call, tc.rate)
	}
	load = 49
	var service proto.Task
	body = fmt.Sprintf(`{`+spec+`,"mode":"service"}`, 1)
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks", body, 201)), &service))
	must(t, json.Unmarshal([]byte(f.request(f.a, "GET", "tasks/"+service.ID+"?wait=4", "", 200)), &service))
	checkLedger(service, .4)

	load = 0
	var batch proto.BatchTaskResponse
	body = fmt.Sprintf(`{"tasks":{"a":{`+spec+`},"b":{`+spec+`}}}`, 2, 6)
	must(t, json.Unmarshal([]byte(f.request(f.a, "POST", "tasks/batch", body, 201)), &batch))
	if batch.Tasks["a"].Quote.Price.ComputePerMin != .6 || batch.Tasks["b"].Quote.Price.ComputePerMin != 1.400001 {
		t.Fatal(batch)
	}
}

func TestKindCatalog(t *testing.T) {
	dir := t.TempDir()
	manifest := `kind="demo"
title="Demo"
description="Test"
exec=["true"]
modes=["batch"]
catalog_exec=["/bin/cat","source"]
catalog_watch_env="WATCH"
env={WATCH="source"}
`
	must(t, os.WriteFile(filepath.Join(dir, "manifest.toml"), []byte(manifest), 0600))
	cfg := config.Defaults()
	cfg.Kinds.Dirs = []string{dir}
	f := setupConfig(t, 0, cfg, nil)
	for _, raw := range []string{"", `{"pdks":{}}`, `[]`, `{"pdks":{"demo_pdk":{}}}`} {
		if raw != "" {
			must(t, os.WriteFile(filepath.Join(dir, "source"), []byte(raw), 0600))
		}
		for _, path := range []string{"kinds", "kinds/demo"} {
			response := f.request(f.a, "GET", path, "", 200)
			want := strings.HasPrefix(raw, "{")
			if strings.Contains(response, `"catalog"`) != want || want && !strings.Contains(response, raw) || strings.Contains(response, "WATCH") || strings.Contains(response, "catalog_exec") {
				t.Fatal(response)
			}
		}
	}
}
