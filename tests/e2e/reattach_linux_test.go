package e2e

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func shim(t *testing.T, db *sql.DB, id string) (int, string, string) {
	t.Helper()
	var ref, uid, dsp string
	check(t, db.QueryRow("SELECT user_id,dispatch_id,backend_ref FROM tasks WHERE task_id=?", id).Scan(&uid, &dsp, &ref))
	var pid int
	_, err := fmt.Sscanf(ref, "%d:", &pid)
	check(t, err)
	if pid <= 1 {
		t.Fatal("invalid shim")
	}
	return pid, uid, dsp
}

// Model host loss, not just daemon loss: a healthy released shim is adoptable.
func killShim(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	pid, _, _ := shim(t, db, id)
	check(t, syscall.Kill(pid, syscall.SIGKILL))
	eventually(t, func() bool {
		data, e := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		return os.IsNotExist(e) || strings.Contains(string(data), ") Z ")
	})
}

func readArtifact(t *testing.T, d *daemon, path string) string {
	t.Helper()
	f, err := d.GetFile(t.Context(), proto.GetFileRequest{Path: path})
	if err != nil {
		t.Fatalf("get %q: %v", path, err)
	}
	defer f.Body.Close()
	data, err := io.ReadAll(f.Body)
	check(t, err)
	return string(data)
}

func TestReattach(t *testing.T) {
	for _, mode := range []string{"basic", "cgroup_bwrap", "daemon", "oom"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			cg := os.Getenv("SEANCER_TEST_CGROUP_ROOT")
			sandbox := mode != "basic"
			if sandbox && cg == "" {
				t.Skip("needs delegated cgroup v2")
			}
			d := start(t, binary(t, "seancerd"), 2)
			d.stop()
			dir := t.TempDir()
			manifest := fmt.Sprintf(`{"kind":"demo","title":"Demo","description":"Read pinned data","modes":["batch"],"exec":["python3","./run.py"],"grant_task_token":%t}`, sandbox)
			check(t, os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0600))
			check(t, os.WriteFile(filepath.Join(dir, "run.py"), []byte(`import json, pathlib, os, time, urllib.request
root=pathlib.Path(json.loads(os.environ["SEANCER_INPUTS"])["src"])
print("ready",flush=True)
for _ in range(200):
    if pathlib.Path("continue").exists():
        break
    time.sleep(.05)
else:
    raise RuntimeError("test timed out")
if json.load(open("args.json")).get("oom"):
    data=bytearray(256*1024*1024)
if "SEANCER_TOKEN" in os.environ:
    req=urllib.request.Request(os.environ["SEANCER_URL"]+"/v1/info",headers={"Authorization":"Bearer "+os.environ["SEANCER_TOKEN"]})
    urllib.request.urlopen(req,timeout=3).close()
pathlib.Path("output").write_bytes((root/"a").read_bytes())
print("finished",flush=True)
json.dump({"verdict":"pass","summary":{"ok":True},"outputs":{"data":"output"}},open("result.json","w"))
`), 0600))
			raw, e := os.ReadFile(d.conf)
			check(t, e)
			conf := strings.Replace(string(raw), "[server]", fmt.Sprintf("[server]\ninternal_url=%q", d.url), 1)
			if sandbox {
				// Run in a real delegated subtree. Keep the process leaf separate
				// from the task root, as on a systemd restart with live jobs.
				parent, e := os.MkdirTemp(cg, "handoff-")
				check(t, e)
				leaf := filepath.Join(parent, "daemon")
				check(t, os.Mkdir(leaf, 0700))
				check(t, os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0600))
				cg = parent
				root := ""
				if mode != "daemon" {
					cg = filepath.Join(parent, "tasks")
					check(t, os.Mkdir(cg, 0700))
					check(t, os.WriteFile(filepath.Join(cg, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0600))
					root = cg
				}
				t.Cleanup(func() {
					d.stop()
					os.Remove(leaf)
					if cg != parent {
						os.Remove(cg)
					}
					os.Remove(parent)
				})
				wrapper := filepath.Join(dir, "start")
				check(t, os.WriteFile(wrapper, []byte(fmt.Sprintf("#!/bin/sh\nset -e\necho 0 > %q\nexec %q \"$@\"\n", filepath.Join(leaf, "cgroup.procs"), d.bin)), 0700))
				d.bin = wrapper
				conf = strings.Replace(conf, "[backend]", fmt.Sprintf("[backend]\nisolation='cgroup_bwrap'\ncgroup_root=%q\nbwrap_path=%q", root, os.Getenv("SEANCER_TEST_BWRAP")), 1)
			}
			conf += fmt.Sprintf("\n[kinds]\nmanifest_dirs=[%q]\n[retention]\nunpacked_cache_max_bytes=1\n", dir)
			check(t, os.WriteFile(d.conf, []byte(conf), 0600))
			d.serve()
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			check(t, tw.WriteHeader(&tar.Header{Name: "a", Size: 5, Mode: 0600}))
			_, e = tw.Write([]byte("hello"))
			check(t, e)
			check(t, tw.Close())
			_, _, e = d.PutFile(ctx, proto.PutFileRequest{Name: "bundle.tar", Body: &buf})
			check(t, e)
			params, _ := json.Marshal(obj{"oom": mode == "oom"})
			task, e := d.SubmitTask(ctx, proto.TaskRequest{Kind: "demo", Params: params, Mode: proto.Batch, Resources: proto.Resources{CPU: 2, MemoryMB: 128, MaxRuntimeS: 30}, Inputs: map[string]proto.InputRef{"src": {File: "bundle.tar"}}})
			check(t, e)
			d.awaitState(task.ID, proto.Running)
			db := dbAt(t, d.db)
			pid, uid, dsp := shim(t, db, task.ID)
			user := filepath.Join(filepath.Dir(d.conf), "users", uid)
			t.Cleanup(func() {
				dirs, _ := filepath.Glob(filepath.Join(user, "_internal/unpacked", "*"))
				for _, dir := range dirs {
					os.Chmod(dir, 0700)
				}
			})
			work := filepath.Join(user, "home", task.Dir)
			log := filepath.Join(work, "demo.log")
			eventually(t, func() bool { data, _ := os.ReadFile(log); return strings.Contains(string(data), "ready") })
			d.stop()
			check(t, syscall.Kill(pid, 0))
			if sandbox {
				_, e = os.Stat(filepath.Join(cg, "seancer-"+dsp))
				check(t, e)
				check(t, os.Mkdir(filepath.Join(cg, "seancer-dsp_orphan"), 0700))
			}
			check(t, os.WriteFile(d.conf, []byte(strings.Replace(conf, "total_cpu=2", "total_cpu=1", 1)), 0600))
			d.serve()
			info, e := d.Info(ctx)
			check(t, e)
			if sandbox {
				if _, e = os.Stat(filepath.Join(cg, "seancer-dsp_orphan")); !os.IsNotExist(e) {
					t.Fatal("orphan not removed", e)
				}
			}
			if info.Capacity.FreeCPU != 0 || info.Capacity.ReservedTasks != 1 || info.Capacity.TotalCPU != 1 {
				t.Fatal(info.Capacity)
			}
			running, e := d.GetTask(ctx, proto.GetTaskRequest{ID: task.ID})
			check(t, e)
			if running.State != proto.Running || readArtifact(t, d, task.Dir+"demo.log") != "ready\n" {
				t.Fatal(running)
			}
			eventually(t, func() bool {
				v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: task.ID})
				return e == nil && v.Message != nil && *v.Message == "ready"
			})
			check(t, os.WriteFile(filepath.Join(work, "continue"), nil, 0600))
			v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: task.ID, WaitS: 5})
			check(t, e)
			if mode == "oom" {
				if v.State != proto.Failed || v.Result.Error == nil || v.Result.Error.Code != proto.LimitExceeded || !strings.Contains(v.Result.Error.Message, "memory") {
					t.Fatal(v, v.Result)
				}
			} else if v.State != proto.Succeeded || v.Result.Verdict != proto.Pass || !bytes.Contains(v.Result.Summary, []byte("true")) || v.Usage.Cost <= 0 || v.Usage.PeakMemoryMB == nil || *v.Usage.PeakMemoryMB == 0 {
				data, _ := os.ReadFile(log)
				t.Fatal(v, v.Result, string(data))
			}
			if mode != "oom" && readArtifact(t, d, v.Result.Outputs["data"]) != "hello" {
				t.Fatal("lost inputs")
			}
			eventually(t, func() bool {
				records, _ := filepath.Glob(filepath.Join(user, "_internal/runs", dsp+"*"))
				_, e := os.Stat(filepath.Join(cg, "seancer-"+dsp))
				return len(records) == 0 && (!sandbox || os.IsNotExist(e))
			})
			var tokens, segments int
			check(t, db.QueryRow("SELECT (SELECT count(*) FROM task_tokens),count(*) FROM compute_ledger WHERE task_id=?", task.ID).Scan(&tokens, &segments))
			if tokens != 0 || segments != 1 {
				t.Fatal(tokens, segments)
			}
		})
	}
}

func TestOfflineReceipt(t *testing.T) {
	ctx := t.Context()
	d := start(t, binary(t, "seancerd"), 1)
	jobs := map[string]proto.TaskRequest{"first": echoJob(1), "next": {Kind: "echo", Resources: echoJob(0).Resources, After: []string{"@first"}}}
	req := jobs["first"]
	req.Params = json.RawMessage(`{"sleep_s":1,"summary":{"ok":true},"verdict":"pass","write_bytes":13}`)
	jobs["first"] = req
	batch, e := d.SubmitBatch(ctx, proto.BatchTaskRequest{Tasks: jobs})
	check(t, e)
	id := batch.Tasks["first"].ID
	d.awaitState(id, proto.Running)
	db := dbAt(t, d.db)
	_, uid, dsp := shim(t, db, id)
	d.stop()
	path := filepath.Join(filepath.Dir(d.conf), "users", uid, "_internal/runs", dsp+".exit.json")
	var receipt struct {
		Finished time.Time `json:"finished_at"`
	}
	eventually(t, func() bool { raw, e := os.ReadFile(path); return e == nil && json.Unmarshal(raw, &receipt) == nil })
	time.Sleep(350 * time.Millisecond)
	d.serve()
	v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: id})
	check(t, e)
	if v.State != proto.Succeeded || v.Result.Verdict != proto.Pass || !bytes.Contains(v.Result.Summary, []byte("true")) || len(readArtifact(t, d, v.Result.Outputs["payload"])) != 13 || v.EndedAt.Sub(receipt.Finished).Abs() > time.Microsecond {
		t.Fatal(v, receipt)
	}
	if math.Abs(v.Usage.Cost-receipt.Finished.Sub(*v.StartedAt).Minutes()) > 1e-6 {
		t.Fatal(v.Usage)
	}
	d.awaitState(batch.Tasks["next"].ID, proto.Succeeded)
}

func TestReattachStop(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "offline-timeout", "lost"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := start(t, binary(t, "seancerd"), 1)
			req := echoJob(10)
			if strings.Contains(mode, "timeout") {
				req.Resources.MaxRuntimeS = 2
			}
			task, e := d.SubmitTask(ctx, req)
			check(t, e)
			d.awaitState(task.ID, proto.Running)
			db := dbAt(t, d.db)
			pid, _, _ := shim(t, db, task.ID)
			d.stop()
			switch mode {
			case "lost":
				killShim(t, db, task.ID)
			case "offline-timeout":
				time.Sleep(2400 * time.Millisecond)
			case "timeout":
				time.Sleep(900 * time.Millisecond)
			}
			d.serve()
			if mode == "cancel" {
				v, e := d.CancelTask(ctx, proto.CancelTaskRequest{ID: task.ID})
				check(t, e)
				if v.State != proto.Canceled {
					t.Fatal(v)
				}
			} else {
				v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: task.ID, WaitS: 4})
				check(t, e)
				want := proto.LimitExceeded
				if mode == "lost" {
					want = proto.SystemError
				}
				if v.State != proto.Failed || v.Result.Error.Code != want || v.Usage.RunS > 2 {
					t.Fatal(v)
				}
			}
			eventually(t, func() bool {
				info, e := d.Info(ctx)
				return e == nil && info.Capacity.ReservedTasks == 0 && syscall.Kill(-pid, 0) == syscall.ESRCH
			})
		})
	}
}

func TestAdoptAfterDaemonCrash(t *testing.T) {
	ctx := t.Context()
	d := start(t, binary(t, "seancerd"), 1)
	req := echoJob(2)
	req.RequestID = "original"
	task, err := d.SubmitTask(ctx, req)
	check(t, err)
	d.awaitState(task.ID, proto.Running)
	db := dbAt(t, d.db)
	pid, uid, _ := shim(t, db, task.ID)
	log := filepath.Join(filepath.Dir(d.conf), "users", uid, "home", task.Dir, "echo.log")
	eventually(t, func() bool { raw, _ := os.ReadFile(log); return bytes.Contains(raw, []byte("echo started")) })
	check(t, d.cmd.Process.Kill())
	d.cmd.Wait()
	d.cmd = nil
	check(t, syscall.Kill(pid, 0))
	d.serve()
	replay, err := d.SubmitTask(ctx, req)
	check(t, err)
	if replay.ID != task.ID {
		t.Fatal("replayed as new task")
	}
	d.awaitState(task.ID, proto.Succeeded)
	if strings.Count(readArtifact(t, d, task.Dir+"echo.log"), "echo started") != 1 {
		t.Fatal("duplicate execution")
	}
}

func TestReattachSuccessfulParent(t *testing.T) {
	for _, mode := range []proto.Mode{proto.Batch, proto.Service} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			d := start(t, binary(t, "seancerd"), 2)
			req := echoJob(1)
			req.Mode = mode
			if mode == proto.Service {
				req.Resources.MaxRuntimeS = 1
				req.Params = json.RawMessage(`{"sleep_s":10}`)
			}
			parent, e := d.SubmitTask(ctx, req)
			check(t, e)
			d.awaitState(parent.ID, proto.Running)
			sub := echoJob(2)
			sub.Parent = &parent.ID
			child, e := d.SubmitTask(ctx, sub)
			check(t, e)
			d.awaitState(child.ID, proto.Running)
			d.awaitState(parent.ID, proto.Succeeded)
			d.stop()
			d.serve()
			v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: child.ID, WaitS: 5})
			check(t, e)
			if v.State != proto.Succeeded {
				t.Fatal(v)
			}
		})
	}
}

func TestOfflineReclaimedGroup(t *testing.T) {
	cg := os.Getenv("SEANCER_TEST_CGROUP_ROOT")
	if cg == "" {
		t.Skip("needs delegated cgroup v2")
	}
	ctx := t.Context()
	d := start(t, binary(t, "seancerd"), 1)
	d.stop()
	raw, e := os.ReadFile(d.conf)
	check(t, e)
	conf := strings.Replace(string(raw), "[backend]", fmt.Sprintf("[backend]\nisolation='cgroup_bwrap'\ncgroup_root=%q\nbwrap_path=%q", cg, os.Getenv("SEANCER_TEST_BWRAP")), 1)
	check(t, os.WriteFile(d.conf, []byte(conf), 0600))
	d.serve()
	job, e := d.SubmitTask(ctx, echoJob(1))
	check(t, e)
	d.awaitState(job.ID, proto.Running)
	_, uid, dsp := shim(t, dbAt(t, d.db), job.ID)
	d.stop()
	path := filepath.Join(filepath.Dir(d.conf), "users", uid, "_internal/runs", dsp+".exit.json")
	eventually(t, func() bool { _, e := os.Stat(path); return e == nil })
	eventually(t, func() bool { e := os.Remove(filepath.Join(cg, "seancer-"+dsp)); return e == nil || os.IsNotExist(e) })
	d.serve()
	v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: job.ID})
	check(t, e)
	if v.State != proto.Succeeded || v.Usage.PeakMemoryMB == nil || *v.Usage.PeakMemoryMB == 0 || v.Usage.CPUS == nil || *v.Usage.CPUS <= 0 {
		t.Fatal(v)
	}
}

func TestOfflineEventRetention(t *testing.T) {
	ctx := t.Context()
	d := start(t, binary(t, "seancerd"), 2)
	d.stop()
	raw, e := os.ReadFile(d.conf)
	check(t, e)
	check(t, os.WriteFile(d.conf, append(raw, "\n[retention]\nevents_s=2\n"...), 0600))
	d.serve()
	db := dbAt(t, d.db)
	var paths []string
	for _, seconds := range []float64{3, 0.5} {
		job, e := d.SubmitTask(ctx, echoJob(seconds))
		check(t, e)
		d.awaitState(job.ID, proto.Running)
		_, uid, dsp := shim(t, db, job.ID)
		paths = append(paths, filepath.Join(filepath.Dir(d.conf), "users", uid, "_internal/runs", dsp+".exit.json"))
	}
	d.stop()
	for _, path := range paths {
		eventually(t, func() bool { _, e := os.Stat(path); return e == nil })
	}
	d.serve()
	// A stale event at the end of the sequence would evict both completions.
	eventually(t, func() bool {
		var n int
		check(t, db.QueryRow("SELECT count(*) FROM task_events").Scan(&n))
		return n <= 2
	})
	var n int
	check(t, db.QueryRow("SELECT count(*) FROM task_events WHERE json_extract(data_json,'$.to')='succeeded'").Scan(&n))
	if n != 2 {
		t.Fatal("lost terminal events after recovery", n)
	}
}
