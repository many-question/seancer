package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

// The normal test binary can serve as the daemon and as its echo worker.
// SEANCERD_TEST_BINARY runs the same scenario against a release build.
func TestMain(m *testing.M) {
	backend.MaybeRunWrapper()
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestT08Daemon(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	addr := ln.Addr().String()
	must(ln.Close())
	conf := filepath.Join(root, "server.toml")
	dbPath := filepath.Join(root, "db.sqlite")
	must(os.WriteFile(conf, []byte(fmt.Sprintf(`[server]
listen=%q
data_root=%q
db_path=%q
[backend]
total_cpu=3
[price]
cpu_per_core_min=1.0
`, addr, root, dbPath)), 0600))
	db, err := store.Open(ctx, dbPath, 1<<20, 0)
	must(err)
	defer db.Close()
	files := storage.New(db, root, 1024)
	must(files.Identity())
	uid, err := db.CreateUser(ctx, "alice", nil, files.Prepare)
	must(err)
	key, err := db.CreateKey(ctx, "alice", "")
	must(err)
	_, _, err = files.Put(ctx, uid, "input", strings.NewReader("sample"))
	must(err)
	binary := os.Getenv("SEANCERD_TEST_BINARY")
	if binary == "" {
		binary = os.Args[0]
	}
	client := &http.Client{Timeout: 8 * time.Second}
	defer client.CloseIdleConnections()
	request := func(token, path, body string) (int, []byte, error) {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req, err := http.NewRequest(method, "http://"+addr+"/v1/"+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		return resp.StatusCode, raw, err
	}
	eventually := func(check func() bool) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatal("timed out")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	start := func() *exec.Cmd {
		cmd := exec.Command(binary, "serve", "--config", conf)
		cmd.Stderr = os.Stderr
		must(cmd.Start())
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		})
		eventually(func() bool { code, _, _ := request(key, "info", ""); return code == 200 })
		return cmd
	}
	task := func(path, body string) proto.Task {
		t.Helper()
		code, raw, err := request(key, path, body)
		must(err)
		if code != 200 && code != 201 {
			t.Fatalf("%s %d %s", path, code, raw)
		}
		var v proto.Task
		must(json.Unmarshal(raw, &v))
		return v
	}
	const spec = `{"kind":"echo","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":60},`
	const slow = `"params":{"sleep_s":30}}`
	cmd := start()
	parent := task("tasks", spec+`"inputs":{"a":"input"},`+slow)
	service := task("tasks", spec+`"mode":"service",`+slow)
	callDone := make(chan struct{})
	go func() { defer close(callDone); request(key, "tasks", spec+`"mode":"call",`+slow) }()
	var call string
	eventually(func() bool {
		var n int
		must(db.ReadDB().QueryRow("SELECT count(*),coalesce(max(task_id) FILTER(WHERE mode='call'),'') FROM tasks WHERE state='running' AND dispatch_state='dispatched'").Scan(&n, &call))
		return n == 3
	})
	child := task("tasks", spec+fmt.Sprintf(`"parent":%q}`, parent.ID))
	after := task("tasks", spec+fmt.Sprintf(`"after":[%q]}`, parent.ID))
	dispatch := task("tasks", spec+`"mode":"batch"}`)
	queued := task("tasks", spec+`"mode":"batch"}`)
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE tasks SET dispatch_state='dispatching',dispatch_id='cut' WHERE task_id=?", dispatch.ID); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO task_tokens(token_sha256,task_id,user_id,created_at) VALUES(?,?,?,?)", fmt.Sprintf("%x", sha256.Sum256([]byte("old-token"))), parent.ID, uid, store.Stamp(store.Now()))
		return err
	}))
	if code, _, _ := request("old-token", "info", ""); code != 200 {
		t.Fatal(code)
	}
	must(db.Tick(ctx, false))
	must(cmd.Process.Kill())
	var exit *exec.ExitError
	if !errors.As(cmd.Wait(), &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatal("expected SIGKILL")
	}
	<-callDone
	var pids []int
	for _, id := range []string{parent.ID, service.ID, call} {
		var ref string
		must(db.ReadDB().QueryRow("SELECT backend_ref FROM tasks WHERE task_id=?", id).Scan(&ref))
		var pid int
		_, err = fmt.Sscanf(ref, "%d:", &pid)
		must(err)
		pids = append(pids, pid)
	}
	// This output did not reach a quota patrol before the crash.
	must(os.WriteFile(filepath.Join(files.UserRoot(uid), "home", dispatch.Dir, "partial"), []byte("abc"), 0600))
	var hb string
	must(db.ReadDB().QueryRow("SELECT meta_value FROM server_meta WHERE meta_key='last_heartbeat_at'").Scan(&hb))
	// Simulate a lost shim for the call. The other two tasks exercise
	// incomplete identities independently, even with a live process.
	must(syscall.Kill(pids[2], syscall.SIGKILL))
	var dispatchID string
	must(db.ReadDB().QueryRow("SELECT dispatch_id FROM tasks WHERE task_id=?", service.ID).Scan(&dispatchID))
	must(os.Remove(filepath.Join(files.UserRoot(uid), "_internal/runs", dispatchID+".json")))
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET backend_ref=NULL WHERE task_id=?", parent.ID)
		return err
	}))
	// Recovery may run, but a failed bind must leave ready work untouched.
	occupied, err := net.Listen("tcp", addr)
	must(err)
	err = run([]string{"serve", "--config", conf})
	must(occupied.Close())
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("bind failure: %v", err)
	}
	var ready int
	must(db.ReadDB().QueryRow(`SELECT count(*) FROM tasks JOIN quotes USING(quote_id)
 WHERE task_id=? AND state='queued' AND dispatch_state='none' AND version=1
 AND started_at IS NULL AND quote_refunded=0 AND used_tasks=1`, queued.ID).Scan(&ready))
	if ready != 1 {
		t.Fatal("failed bind changed queued task or quote")
	}
	cmd = start()
	eventually(func() bool {
		for _, pid := range pids {
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if !os.IsNotExist(err) && !strings.Contains(string(data), ") Z ") {
				return false
			}
		}
		return true
	})
	var size int
	must(db.ReadDB().QueryRow("SELECT visible_output_bytes FROM tasks WHERE task_id=?", dispatch.ID).Scan(&size))
	if size != 3 {
		t.Fatal("final output bytes", size)
	}
	if code, _, _ := request("old-token", "info", ""); code != 401 {
		t.Fatal(code)
	}
	for _, id := range []string{parent.ID, service.ID, call, dispatch.ID, child.ID, after.ID} {
		v := task("tasks/"+id, "")
		var used, refunded int
		must(db.ReadDB().QueryRow("SELECT used_tasks,quote_refunded FROM tasks JOIN quotes USING(quote_id) WHERE task_id=?", id).Scan(&used, &refunded))
		wantVersion := int64(2)
		if id == parent.ID {
			wantVersion = 3
		}
		if v.Version != wantVersion || v.EndedAt == nil {
			t.Fatal(v)
		}
		switch id {
		case child.ID:
			if v.State != proto.Canceled || used != 0 || refunded != 1 {
				t.Fatal(v, used, refunded)
			}
		case after.ID:
			if v.State != proto.Failed || v.Result.Error.Code != proto.UpstreamFailed || used != 0 || refunded != 1 {
				t.Fatal(v, used, refunded)
			}
		default:
			if v.State != proto.Failed || v.Result.Error.Code != proto.SystemError || !v.Result.Error.Retryable || used != 1 || refunded != 0 {
				t.Fatal(v, used, refunded)
			}
		}
	}
	if v := task("tasks/"+queued.ID+"?wait=5", ""); v.State != proto.Succeeded || v.Version != 3 {
		t.Fatal(v)
	}
	var n int
	must(db.ReadDB().QueryRow(`SELECT count(*) FROM compute_ledger WHERE task_id IN (?,?,?) AND seg_end_at=max(seg_start_at,?)`, parent.ID, service.ID, call, hb).Scan(&n))
	if n != 3 {
		t.Fatal("incorrect compute cutoff", n)
	}
	must(db.ReadDB().QueryRow("SELECT (SELECT count(*) FROM pinned_input_blobs)+(SELECT count(*) FROM task_events WHERE task_id=?)", call).Scan(&n))
	if n != 0 {
		t.Fatal("leaked pins or call events", n)
	}
	must(cmd.Process.Signal(syscall.SIGTERM))
	must(cmd.Wait())
}
