package backend

import (
	"github.com/many-question/seancer/internal/proto"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestBasicTree(t *testing.T) {
	b := &LocalBackend{Grace: 120 * time.Millisecond}
	launch := func(name, script string) Run {
		dir := t.TempDir()
		s := Spec{TaskID: name, DispatchID: name, RunFile: filepath.Join(dir, "registration"), Dir: dir, Kind: "tree", Exec: []string{"/usr/bin/python3", "-c", script}, Resources: proto.Resources{CPU: 1, MemoryMB: 256, MaxRuntimeS: 30}}
		if err := os.WriteFile(filepath.Join(dir, "tree.log"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		run, err := b.Start(s)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { b.Cancel(run.Handle, Unconditional); b.Cleanup(run.Handle) })
		if err = run.Release(true); err != nil {
			t.Fatal(err)
		}
		return run
	}
	other := launch("other", "import time; time.sleep(30)")
	for _, mode := range []string{"fork", "session", "grandchild", "reap", "late-session"} {
		t.Run(mode, func(t *testing.T) {
			run := launch(mode, `import os, signal, time
mode="`+mode+`"
if os.fork():
    if mode=="late-session":
        signal.signal(signal.SIGTERM, lambda *_: os._exit(0))
    time.sleep(30)
    os._exit(0)
if mode not in ("fork", "late-session"): os.setsid()
if mode=="grandchild" and os.fork():
    time.sleep(30)
    os._exit(0)
if mode=="late-session":
    def detach(*_):
        try: os.setsid()
        except OSError: pass
    signal.signal(signal.SIGTERM, detach)
else:
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
data=bytearray(72*1024*1024)
while time.process_time()<0.20: pass
with open("pid","w") as f: f.write(str(os.getpid()))
time.sleep(30)
`)
			var child member
			for end := time.Now().Add(6 * time.Second); time.Now().Before(end); {
				raw, _ := os.ReadFile(filepath.Join(filepath.Dir(run.Handle.RunFile), "pid"))
				pid, _ := strconv.Atoi(string(raw))
				if pid > 0 {
					id, err := current(pid, "", "")
					if err != nil {
						t.Fatal(err)
					}
					child = member{pid: pid, start: id.Ticks}
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if child.pid == 0 {
				t.Fatal("child not ready")
			}
			first := b.SampleUsage(run.Handle)
			if first.PeakMB < 64 || first.CPUSeconds < 0.14 {
				t.Fatal(first)
			}
			for range 4 {
				b.SampleUsage(run.Handle)
			}
			last := b.SampleUsage(run.Handle)
			if last.CPUSeconds > first.CPUSeconds+0.1 || last.CPUSeconds < first.CPUSeconds || last.PeakMB < first.PeakMB {
				t.Fatal(first, last)
			}
			if u := b.SampleUsage(other.Handle); u.PeakMB >= 64 || u.CPUSeconds >= 0.14 {
				t.Fatal("unrelated task", u)
			}
			if mode == "reap" {
				if err := b.Reap(run.Handle); err != nil {
					t.Fatal(err)
				}
			} else if b.Cancel(run.Handle, Unconditional).Outcome != StoppedAfterStart {
				t.Fatal("cancel failed")
			}
			exit := <-run.Done
			if exit.Usage.CPUSeconds < last.CPUSeconds || exit.Usage.PeakMB < last.PeakMB {
				t.Fatal(last, exit)
			}
			for end := time.Now().Add(time.Second); child.alive() && time.Now().Before(end); {
				time.Sleep(10 * time.Millisecond)
			}
			if child.alive() || !b.VerifyIdentity(other.Handle) {
				t.Fatal("wrong survivor")
			}
		})
	}
}

func TestPartialGroupSample(t *testing.T) {
	g := group(t.TempDir())
	p := process{usage: Usage{PeakMB: 15, CPUSeconds: 1, OOM: true}}
	if err := os.WriteFile(g.file("cpu.stat"), []byte("usage_usec 2500000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	u, err := g.usage()
	p.merge(u)
	if err == nil || p.usage.CPUSeconds != 2.5 || p.usage.PeakMB != 15 || !p.usage.OOM {
		t.Fatal(p.usage, err)
	}
}
