package spectre

import (
	"embed"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/kinds"
)

//go:embed manifest.json run.py
var example embed.FS

func TestMain(m *testing.M) { backend.MaybeRunWrapper(); os.Exit(m.Run()) }

func TestSpectre(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	adapter, work := t.TempDir(), t.TempDir()
	fake := filepath.Join(adapter, "spectre")
	for _, file := range []string{"manifest.json", "run.py"} {
		b, err := example.ReadFile(file)
		must(err)
		if file == "manifest.json" {
			path, err := json.Marshal(fake)
			must(err)
			b = []byte(strings.Replace(string(b), `"SPECTRE_BIN": "spectre"`, `"SPECTRE_BIN": `+string(path), 1))
		}
		must(os.WriteFile(filepath.Join(adapter, file), b, 0600))
	}
	r, err := kinds.New("basic", nil)
	must(err)
	must(r.Load([]string{adapter}, false, ""))
	req := proto.TaskRequest{Kind: "sim.spectre", Mode: proto.Batch, Inputs: map[string]proto.InputRef{"netlist": {File: "input.scs"}}}
	if _, e := r.Validate(req, nil, false); e == nil || e.Code != proto.Unsupported {
		t.Fatal(e)
	}
	host := []proto.HostResource{{Type: "tool", Name: "spectre", Version: "1"}}
	v, e := r.Validate(req, host, false)
	if e != nil || v == nil || *v != "1" {
		t.Fatal(e)
	}
	req.Mode = proto.Service
	if _, e = r.Validate(req, host, false); e == nil {
		t.Fatal("licensed service accepted")
	}
	m, _ := r.Lookup(req.Kind)
	if m.Env["SPECTRE_BIN"] != fake {
		t.Fatal("missing mock SPECTRE_BIN in manifest")
	}
	must(os.WriteFile(fake, []byte("#!/bin/sh\nset -eu\ntest -n \"$TEST_LICENSE_FILE\"\ncat \"$1\"\n"), 0700))
	t.Setenv("SPECTRE_BIN", "/missing")
	t.Setenv("TEST_LICENSE_FILE", "test")
	input := filepath.Join(adapter, "input.scs")
	must(os.WriteFile(input, []byte("simulator lang=spectre"), 0600))
	must(kinds.PrepareWorkspace(work, proto.Task{Kind: req.Kind}))
	b := new(backend.LocalBackend)
	run, err := b.Start(backend.Spec{Kind: req.Kind, Mode: proto.Batch, TaskID: "task", DispatchID: "dispatch", RunFile: filepath.Join(adapter, "run"), Dir: work, Exec: m.Exec, Env: m.EnvList(), AdapterDir: m.AdapterDir, Inputs: map[string]string{"netlist": input}, Resources: *m.DefaultResources})
	must(err)
	must(run.Release(true))
	exit := <-run.Done
	must(b.Cleanup(run.Handle))
	log, err := os.ReadFile(filepath.Join(work, "sim.spectre.log"))
	must(err)
	if exit.Err != nil || exit.Result.Error != nil || !strings.Contains(string(log), "lang=spectre") || exit.Result.Outputs["log"] != "sim.spectre/task/sim.spectre.log" || string(exit.Result.Summary) != `{"exit_code": 0}` {
		t.Fatalf("%+v %s", exit, log)
	}
}
