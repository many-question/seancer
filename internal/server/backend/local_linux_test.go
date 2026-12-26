package backend

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func TestMain(m *testing.M) { MaybeRunWrapper(); os.Exit(m.Run()) }

func TestRegistrationAndEOF(t *testing.T) {
	dir := t.TempDir()
	s := Spec{Dir: dir, RunFile: filepath.Join(dir, "dsp_test.json"), TaskID: "tsk_test", DispatchID: "dsp_test", Resources: proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 10}}
	if err := os.WriteFile(filepath.Join(dir, "args.json"), []byte(`{"write_bytes":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "echo.log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	b := new(LocalBackend)
	run, err := b.Start(s)
	if err != nil {
		t.Fatal(err)
	}
	valid := b.VerifyIdentity(run.Handle)
	wrong := run.Handle
	wrong.Ref += "0"
	reused := b.VerifyIdentity(wrong)
	if err = run.Release(false); err != nil {
		t.Fatal(err)
	}
	select {
	case exit := <-run.Done:
		if exit.Err == nil {
			t.Fatal("worker executed after EOF")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not exit on EOF")
	}
	if err = b.Cleanup(run.Handle); err != nil {
		t.Fatal(err)
	}
	if !valid || reused || b.VerifyIdentity(run.Handle) {
		t.Fatal("incorrect identity check")
	}
	for _, name := range []string{s.RunFile, filepath.Join(dir, "payload.bin")} {
		if _, err = os.Stat(name); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
}

func TestReapReusedPID(t *testing.T) {
	cmd := exec.Command("sleep", "20")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	id, err := current(cmd.Process.Pid, "dispatch", "task")
	if err != nil {
		t.Fatal(err)
	}
	id.Ticks++
	path := filepath.Join(t.TempDir(), "dispatch.json")
	raw, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	b := new(LocalBackend)
	h := Handle{TaskID: id.Task, DispatchID: id.Dispatch, Ref: id.ref(), RunFile: path}
	if err = b.Reap(h); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err = b.Reap(h); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	v := stat(id.PID)
	if len(v) == 0 || v[0] == "Z" {
		t.Fatal("killed unrelated process")
	}
}
