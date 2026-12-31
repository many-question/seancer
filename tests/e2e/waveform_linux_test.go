package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/proto"
)

// Real CLI, daemon, Spectre wrapper and waveform adapter. Only the vendor
// executable and the SRR binding are replaced with synthetic fixtures.
func TestWaveformLiveAndPinned(t *testing.T) {
	d := start(t, binary(t, "seancerd"), 4)
	d.stop()
	dir := t.TempDir()
	cli := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	cli.write(server("aa", d.url, d.key))
	adapters, e := filepath.Abs("../../adapters")
	check(t, e)
	kinds := filepath.Join(dir, "kinds")
	for _, kind := range []string{"sim.spectre", "post.waveform"} {
		folder := filepath.Join(kinds, kind)
		check(t, os.MkdirAll(folder, 0700))
		src := filepath.Join(adapters, kind)
		m, e := os.ReadFile(filepath.Join(src, "manifest.json"))
		check(t, e)
		var manifest obj
		check(t, json.Unmarshal(m, &manifest))
		env := manifest["env"].(obj)
		if kind == "sim.spectre" {
			tool, e := os.ReadFile(filepath.Join(src, "testdata/mock_spectre.py"))
			check(t, e)
			bin := filepath.Join(dir, "spectre")
			check(t, os.WriteFile(bin, tool, 0700))
			env["SPECTRE_BIN"] = bin
		} else {
			env["WAVEFORM_BIN"] = "/usr/bin/python3"
			env["WAVEFORM_LAUNCHER_MODE"] = "direct"
			env["PYTHONPATH"] = filepath.Join(src, "testdata")
			env["PYTHONDONTWRITEBYTECODE"] = "1"
			data, e := os.ReadFile(filepath.Join(src, "extract.py"))
			check(t, e)
			check(t, os.WriteFile(filepath.Join(folder, "extract.py"), data, 0600))
		}
		m, e = json.Marshal(manifest)
		check(t, e)
		check(t, os.WriteFile(filepath.Join(folder, "manifest.json"), m, 0600))
		script, e := os.ReadFile(filepath.Join(src, "run.py"))
		check(t, e)
		check(t, os.WriteFile(filepath.Join(folder, "run.py"), script, 0600))
	}
	conf, e := os.ReadFile(d.conf)
	check(t, e)
	check(t, os.WriteFile(d.conf, append(conf, fmt.Sprintf(`
[kinds]
manifest_dirs=[%q]
[[resources]]
type="tool"
name="spectre"
version="26.1"
`, kinds)...), 0600))
	d.serve()
	check(t, os.WriteFile(filepath.Join(dir, "input.scs"), []byte("// live-probe"), 0600))
	sim := cli.run(4, "run", "sim.spectre@1", "--mode", "batch", "--in", "netlist=input.scs", "--set", "raw_mode=dir", "--wait", "0")
	handle := sim["handle"].(string)
	id := strings.TrimPrefix(handle, "aa/")
	waitRaw := func(id, subpath string) string {
		var path string
		eventually(t, func() bool {
			files, _ := filepath.Glob(filepath.Join(filepath.Dir(d.conf), "users", "*", "home", "sim.spectre", id, subpath, "tran.tran"))
			if len(files) == 0 {
				return false
			}
			path = filepath.Dir(filepath.Dir(files[0]))
			return true
		})
		return path
	}
	path := waitRaw(id, "raw")
	query := func(flag, value string) obj {
		data := cli.run(0, "run", "post.waveform@1", "--mode", "call", "--set", "resources.max_runtime_s=60", "--set", "op=list", flag, value)
		return data["summary"].(obj)
	}
	summary := query("--set", "live_task="+handle)
	if summary["live"] != true || summary["ready"] != true || len(summary["analyses"].([]any)) != 1 {
		t.Fatal(summary)
	}
	req := proto.TaskRequest{Kind: "post.waveform", Mode: proto.Batch, Resources: proto.Resources{CPU: 1, MemoryMB: 256, MaxRuntimeS: 30}, Params: json.RawMessage(fmt.Sprintf(`{"op":"list","live_task":%q}`, id))}
	other := api.New(d.url, d.other, nil)
	if _, err := other.SubmitTask(t.Context(), req); err == nil || !strings.Contains(err.Error(), "live task") {
		t.Fatal(err)
	}
	if _, err := other.SubmitBatch(t.Context(), proto.BatchTaskRequest{Tasks: map[string]proto.TaskRequest{"post": req}}); err == nil || !strings.Contains(err.Error(), "live task") {
		t.Fatal(err)
	}
	check(t, os.WriteFile(filepath.Join(path, "continue"), nil, 0600))
	cli.run(0, "wait", handle, "--timeout", "10s")
	result := cli.run(0, "result", handle, "--fetch", "all")
	out := result["outputs"].(obj)["raw_dir"].(obj)
	if out["skipped"] != "directory" || out["ref"] != "aa:sim.spectre/"+id+"/raw" {
		t.Fatal(result)
	}
	summary = query("--in", "raw="+out["ref"].(string))
	if summary["live"] != false || summary["ready"] != true || len(summary["analyses"].([]any)) < 2 {
		t.Fatal(summary)
	}

	// A resumed simulation keeps a stale checkpoint in raw until raw0 is normalized.
	check(t, os.WriteFile(filepath.Join(dir, "old.ckpt"), []byte("old"), 0600))
	resumed := cli.run(4, "run", "sim.spectre@1", "--mode", "batch", "--in", "netlist=input.scs", "--in", "checkpoint=old.ckpt", "--set", "raw_mode=archive", "--wait", "0")["handle"].(string)
	path = waitRaw(strings.TrimPrefix(resumed, "aa/"), "raw0")
	if v := query("--set", "live_task="+resumed); v["ready"] != true {
		t.Fatal(v)
	}
	check(t, os.WriteFile(filepath.Join(path, "continue"), nil, 0600))
	cli.run(0, "wait", resumed, "--timeout", "10s")
	failed := cli.run(1, "run", "post.waveform@1", "--mode", "call", "--set", "resources.max_runtime_s=60", "--set", "op=list", "--set", "live_task="+resumed)
	log := cli.run(0, "logs", failed["handle"].(string))
	if !strings.Contains(log["log"].(string), "raw_archive") {
		t.Fatal(log)
	}

	// A full-node reader waits while the target runs, then loses its target.
	target := cli.run(4, "run", "sim.spectre@1", "--in", "netlist=input.scs", "--wait", "0")["handle"].(string)
	waitRaw(strings.TrimPrefix(target, "aa/"), "raw")
	reader := cli.run(4, "run", "post.waveform@1", "--set", "resources.cpu=4", "--set", "op=list", "--set", "live_task="+target, "--wait", "0")["handle"].(string)
	cli.run(0, "cancel", target)
	cli.run(1, "wait", reader, "--timeout", "10s")
	task, e := d.GetTask(t.Context(), proto.GetTaskRequest{ID: strings.TrimPrefix(reader, "aa/")})
	check(t, e)
	if task.Result == nil || task.Result.Error == nil || task.Result.Error.Code != proto.InvalidInput || task.Result.Error.Retryable {
		t.Fatal(task.Result)
	}
}
