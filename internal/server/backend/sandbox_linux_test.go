package backend

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func pythonSpec(t *testing.T, code string) Spec {
	root := t.TempDir()
	for _, d := range []string{"home/data", "home/py.run/current", "home/echo/other", "_internal/input"} {
		must(t, os.MkdirAll(filepath.Join(root, d), 0700))
	}
	for _, f := range []string{"home/echo/other/echo.log", "_internal/input/a", "_internal/secret"} {
		must(t, os.WriteFile(filepath.Join(root, f), []byte("hello"), 0600))
	}
	s := Spec{
		Kind: "py.run", TaskID: "current", DispatchID: filepath.Base(root) + time.Now().Format("150405.000000000"),
		Dir: filepath.Join(root, "home/py.run/current"), RunFile: filepath.Join(root, "_internal/run"),
		Inputs:    map[string]string{"file": filepath.Join(root, "_internal/input/a"), "dir": filepath.Join(root, "_internal/input")},
		Resources: proto.Resources{CPU: 1, MemoryMB: 64, MaxRuntimeS: 20}, Sandbox: true,
	}
	b, err := json.Marshal(map[string]string{"code": code})
	must(t, err)
	must(t, kinds.PrepareWorkspace(s.Dir, proto.Task{Kind: s.Kind, Params: b}))
	return s
}

func TestServiceEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOST_LICENSE_FILE", "host")
	s := Spec{
		Kind: "example", Mode: proto.Service, TaskID: "task", DispatchID: "dispatch",
		Dir: dir, RunFile: filepath.Join(dir, "run"), AdapterDir: dir,
		Env: []string{"TOOL_LICENSE_FILE=manifest", "TOOL_BIN=example"},
		Exec: []string{"/bin/sh", "-ec", `test "$TOOL_BIN" = example
test -z "${HOST_LICENSE_FILE+x}${TOOL_LICENSE_FILE+x}"
echo '{}' > result.json`},
	}
	must(t, kinds.PrepareWorkspace(dir, proto.Task{Kind: s.Kind}))
	b := new(LocalBackend)
	run, err := b.Start(s)
	must(t, err)
	must(t, run.Release(true))
	exit := <-run.Done
	must(t, b.Cleanup(run.Handle))
	if exit.Err != nil || exit.Result.Error != nil {
		t.Fatalf("%+v", exit)
	}
}

func TestNativeSandbox(t *testing.T) {
	if probeMount("/bin/true") == nil {
		t.Fatal("accepted a helper that never mounted anything")
	}
	if err := probeMount(""); err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	s := pythonSpec(t, `import os,errno,json
h=os.environ['SEANCER_HOME']
assert os.getcwd()==h+'/py.run/current'
assert not os.path.exists(h+'/../_internal')
assert not os.path.exists('/proc/1/root')
assert not os.path.exists('/run/seancer/inputs/secret')
inputs=json.loads(os.environ['SEANCER_INPUTS'])
log=h+'/echo/other/echo.log'
assert open(log).read()=='hello'
assert open(inputs['file']).read()==open(inputs['dir']+'/a').read()=='hello'
for path in [h+'/data/write',log,inputs['file'],inputs['dir']+'/b']:
    try: open(path,'w')
    except OSError as e: assert e.errno==errno.EROFS,e
    else: raise AssertionError(path)
open('/tmp/private','w').close()
open('ok','w').write('ok')`)
	if err := isolate(s, false); err != nil {
		log, _ := os.ReadFile(filepath.Join(s.Dir, "py.run.log"))
		t.Fatalf("%v %s", err, log)
	}
	_, err := os.Stat(filepath.Join(s.Dir, "ok"))
	must(t, err)
}

func TestScriptInput(t *testing.T) {
	s := pythonSpec(t, "")
	must(t, os.WriteFile(s.Inputs["file"], []byte("import sys; print(sys.argv[1])"), 0600))
	must(t, os.WriteFile(filepath.Join(s.Dir, "args.json"), []byte(`{"script":"file","args":["script input"]}`), 0600))
	if err := isolate(s, false); errors.Is(err, syscall.EPERM) {
		t.Skip(err)
	} else {
		must(t, err)
	}
	log, err := os.ReadFile(filepath.Join(s.Dir, "py.run.log"))
	must(t, err)
	if string(log) != "script input\n" {
		t.Fatalf("log %q", log)
	}
}

func TestControllers(t *testing.T) {
	g := group(t.TempDir())
	for key, data := range map[string]string{"memory.max": "", "memory.swap.max": "max", "cpu.max": "", "pids.max": "", "cgroup.procs": "", "cpu.stat": "usage_usec 1250000\n", "memory.peak": "1048577", "memory.events": "oom 2\noom_kill 1\n", "cgroup.kill": ""} {
		must(t, os.WriteFile(g.file(key), []byte(data), 0600))
	}
	must(t, g.limits(proto.Resources{CPU: 2, MemoryMB: 128}, 32))
	must(t, g.write("cgroup.procs", "123"))
	must(t, g.kill())
	for key, want := range map[string]string{"memory.max": "134217728", "memory.swap.max": "0", "cpu.max": "200000 100000", "pids.max": "32", "cgroup.procs": "123", "cgroup.kill": "1"} {
		b, err := os.ReadFile(g.file(key))
		must(t, err)
		if string(b) != want {
			t.Fatal(key, string(b))
		}
	}
	u, err := g.usage()
	must(t, err)
	if u.CPUSeconds != 1.25 || u.PeakMB != 2 || !u.OOM {
		t.Fatal(u)
	}
	must(t, os.Remove(g.file("memory.swap.max")))
	if err := g.limits(proto.Resources{CPU: 2, MemoryMB: 128}, 32); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing swap control", err)
	}
	entries, err := os.ReadDir(string(g))
	must(t, err)
	for _, e := range entries {
		must(t, os.Remove(g.file(e.Name())))
	}
	must(t, g.remove())
	if _, err = os.Stat(string(g)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestDelegatedOOM(t *testing.T) {
	c := config.Defaults()
	c.Backend.CgroupRoot = os.Getenv("SEANCER_TEST_CGROUP_ROOT")
	if c.Backend.CgroupRoot == "" {
		t.Skip("requires delegated cgroup v2")
	}
	l := new(LocalBackend)
	must(t, l.VerifySandbox(c))
	s := pythonSpec(t, "x=bytearray(256*1024*1024)")
	run, err := l.Start(s)
	must(t, err)
	must(t, run.Release(true))
	exit := <-run.Done
	must(t, l.Cleanup(run.Handle))
	if !exit.Usage.OOM || exit.Usage.CPUSeconds == 0 || exit.Usage.PeakMB == 0 {
		t.Fatal(exit)
	}
}

func TestArchiveEntrySandbox(t *testing.T) {
	s := pythonSpec(t, "")
	root := s.Inputs["dir"]
	must(t, os.Mkdir(filepath.Join(root, "tb"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "tb", "neighbor.py"), []byte("value='hello'"), 0600))
	code := `import os,neighbor
assert __file__=='/run/seancer/inputs/pkg/tb/main.py'
assert open(os.path.dirname(__file__)+'/../a').read()==neighbor.value
assert not os.path.exists('/run/seancer/inputs/secret')
open('ok','w').close()`
	must(t, os.WriteFile(filepath.Join(root, "tb/main.py"), []byte(code), 0600))
	s.Inputs = map[string]string{"pkg": root}
	s.Entries = map[string]string{"pkg": "tb/main.py"}
	must(t, os.WriteFile(filepath.Join(s.Dir, "args.json"), []byte(`{"script":"pkg"}`), 0600))
	if err := isolate(s, false); errors.Is(err, syscall.EPERM) {
		t.Skip(err)
	} else {
		must(t, err)
	}
	_, err := os.Stat(filepath.Join(s.Dir, "ok"))
	must(t, err)
}

func TestWorkerFailureClassification(t *testing.T) {
	_, err := group(t.TempDir()).usage()
	if err == nil {
		t.Fatal("expected missing counters")
	}
	s := Spec{Kind: "py.run"}
	for _, fault := range []error{err, syscall.EIO, nil} {
		exit := Exit{Err: errors.New("nonzero exit")}
		exit.finalize(s, nil, fault)
		if fault != nil {
			if !errors.Is(exit.Err, fault) || exit.Result.Error != nil {
				t.Fatal(exit)
			}
		} else if exit.Err != nil || exit.Result.Error.Code != proto.RunFailed || exit.Result.Error.Retryable {
			t.Fatal(exit)
		}
	}
}

func TestRemapLiveEnv(t *testing.T) {
	env := []string{"SEANCER_LIVE_RAW=/base/sim/tsk_id/raw0", "SEANCER_LIVE_RAW_STATE=running", "OTHER=/base/sim", "SEANCER_LIVE_ALT=/base2/raw"}
	remapLiveEnv(env, "/base")
	if env[0] != "SEANCER_LIVE_RAW=/home/task/sim/tsk_id/raw0" || env[1] != "SEANCER_LIVE_RAW_STATE=running" || env[2] != "OTHER=/base/sim" || env[3] != "SEANCER_LIVE_ALT=/base2/raw" {
		t.Fatal(env)
	}
}
