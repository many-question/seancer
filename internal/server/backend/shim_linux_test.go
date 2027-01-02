package backend

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func shimSpec(t *testing.T, script string) Spec {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "test.log"), nil, 0600))
	return Spec{TaskID: "task", DispatchID: "dispatch", Kind: "test", Dir: dir, RunFile: filepath.Join(dir, "dispatch.json"), Exec: []string{"/usr/bin/python3", "-c", script}, Resources: proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 30}}
}

func TestShimAckAndStdin(t *testing.T) {
	b := new(LocalBackend)
	for _, bad := range []bool{false, true} {
		s := shimSpec(t, `import os,sys,stat
assert sys.stdin is not None and stat.S_ISCHR(os.fstat(0).st_mode) and sys.stdin.read()==""
open("ok","w").close()`)
		run, e := b.Start(s)
		must(t, e)
		if bad {
			must(t, os.Mkdir(s.RunFile+".tmp", 0700))
		}
		e = run.Release(true)
		if (e != nil) != bad {
			t.Fatal("release result", bad, e)
		}
		if !bad {
			var reg registration
			raw, e := os.ReadFile(s.RunFile)
			must(t, e)
			must(t, json.Unmarshal(raw, &reg))
			if !reg.Released {
				t.Fatal("release was not durable")
			}
		}
		exit := <-run.Done
		if _, e := os.Stat(filepath.Join(s.Dir, "ok")); (e == nil) == bad {
			t.Fatal(exit, e)
		}
		must(t, b.Cleanup(run.Handle))
	}
}

func TestShimMissingExitCode(t *testing.T) {
	h := Handle{RunFile: filepath.Join(t.TempDir(), "run.json"), TaskID: "task", DispatchID: "dispatch"}
	must(t, os.WriteFile(exitPath(h.RunFile), []byte(`{"task_id":"task","dispatch_id":"dispatch","finished_at":"2026-01-01T00:00:00Z"}`), 0600))
	if _, err := readReceipt(h); err == nil {
		t.Fatal("accepted incomplete receipt")
	}
}

func TestShimDeadline(t *testing.T) {
	b := &LocalBackend{Grace: time.Second}
	s := shimSpec(t, `import signal,time
def stop(*args):
    time.sleep(.15)
    open("flushed","w").close()
    raise SystemExit(0)
signal.signal(signal.SIGTERM, stop)
time.sleep(10)`)
	// Only one second remains after preparing the inputs of a 30s call.
	s.Mode = proto.Call
	s.Deadline = time.Now().Add(time.Second)
	run, e := b.Start(s)
	must(t, e)
	must(t, run.Release(true))
	select {
	case exit := <-run.Done:
		if !exit.TimedOut {
			t.Fatal(exit)
		}
	case <-time.After(4 * time.Second):
		b.Cancel(run.Handle, Unconditional)
		t.Fatal("reset runtime instead of using deadline")
	}
	_, e = os.Stat(filepath.Join(s.Dir, "flushed"))
	must(t, e)
	must(t, b.Cleanup(run.Handle))
	s = shimSpec(t, `open("ran","w").close()`)
	s.Deadline = time.Now().Add(-time.Second)
	run, e = b.Start(s)
	must(t, e)
	must(t, run.Release(true))
	if exit := <-run.Done; !exit.TimedOut {
		t.Fatal(exit)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "ran")); !os.IsNotExist(err) {
		t.Fatal("started expired task")
	}
	must(t, b.Cleanup(run.Handle))
}

func TestShimBackgroundCleanup(t *testing.T) {
	for _, lost := range []bool{false, true} {
		b := new(LocalBackend)
		s := shimSpec(t, fmt.Sprintf(`import subprocess,time,pathlib
p=subprocess.Popen(["/bin/sleep","30"])
pathlib.Path("child").write_text(str(p.pid))
time.sleep(%d)`, map[bool]int{true: 30}[lost]))
		run, e := b.Start(s)
		must(t, e)
		must(t, run.Release(true))
		var pid int
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
			raw, _ := os.ReadFile(filepath.Join(s.Dir, "child"))
			if _, e = fmt.Sscan(string(raw), &pid); e == nil && pid > 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if pid <= 1 {
			t.Fatal("missing child")
		}
		var leader int
		_, e = fmt.Sscanf(run.Handle.Ref, "%d:", &leader)
		must(t, e)
		if lost {
			must(t, syscall.Kill(leader, syscall.SIGKILL))
		}
		<-run.Done
		if lost {
			must(t, new(LocalBackend).Reap(run.Handle))
		} else {
			if _, e = readReceipt(run.Handle); e != nil {
				t.Fatal(e)
			}
		}
		if v := stat(pid); len(v) > 0 && v[0] != "Z" {
			t.Fatal("background process survived", pid)
		}
		must(t, b.Cleanup(run.Handle))
	}
}
