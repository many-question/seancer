package lvs

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/many-question/seancer/internal/client/cli"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/api"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

//go:embed manifest.json run.py pdks.example.json test_adapter.py testdata/mock_calibre.py
var files embed.FS

func TestMain(m *testing.M) { backend.MaybeRunWrapper(); os.Exit(m.Run()) }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func install(t *testing.T) string {
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "testdata"), 0700))
	for _, name := range []string{"manifest.json", "run.py", "pdks.example.json", "test_adapter.py", "testdata/mock_calibre.py"} {
		data, err := files.ReadFile(name)
		must(t, err)
		if name == "manifest.json" {
			var m map[string]any
			must(t, json.Unmarshal(data, &m))
			env := m["env"].(map[string]any)
			env["CALIBRE_BIN"] = filepath.Join(dir, "testdata/mock_calibre.py")
			scratchRoot := t.TempDir()
			env["CALIBRE_WORK_ROOT"] = scratchRoot
			t.Cleanup(func() {
				left, err := os.ReadDir(scratchRoot)
				must(t, err)
				if len(left) != 0 {
					t.Errorf("scratch not empty: %v", left)
				}
			})
			data, err = json.Marshal(m)
			must(t, err)
		}
		must(t, os.WriteFile(filepath.Join(dir, name), bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), 0700))
	}
	return dir
}

func TestAdapter(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "python3", "test_adapter.py", "-v")
	cmd.Dir = install(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Submit through the real CLI, scheduler and local backend. Only the
// licensed Calibre launcher is replaced.
func TestFetch(t *testing.T) {
	cfg := config.Defaults()
	cfg.Resources = []proto.HostResource{{Type: "tool", Name: "calibre", Version: "2025.2"}}
	reg, err := kinds.New("basic", nil)
	must(t, err)
	must(t, reg.Load([]string{install(t)}, false, ""))
	req := proto.TaskRequest{Kind: "layout.calibre-lvs", Mode: proto.Batch, Params: json.RawMessage(`{"top":"TOP"}`), Inputs: map[string]proto.InputRef{"layout": {File: "test.gds"}, "rule_file": {File: "custom.rule"}, "schematic": {File: "source.cdl"}}}
	manifest, ok := reg.Lookup(req.Kind)
	if !ok || manifest.DefaultResources == nil || manifest.DefaultResources.MemoryMB != 16384 {
		t.Fatalf("unexpected default resources: %+v", manifest.DefaultResources)
	}
	if _, e := reg.Validate(req, nil, false); e == nil || e.Code != proto.Unsupported {
		t.Fatal("missing tool accepted")
	}
	req.Mode = proto.Service
	if _, e := reg.Validate(req, cfg.Resources, false); e == nil {
		t.Fatal("service accepted")
	}

	req.Mode = proto.Batch
	req.Params = json.RawMessage(`{"top":"TOP","define":"CUSTOM"}`)
	if _, e := reg.Validate(req, cfg.Resources, false); e == nil {
		t.Fatal("rule override accepted")
	}
	t.Chdir(t.TempDir())
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "db"), cfg.Limits.Storage, 0)
	must(t, err)
	defer db.Close()
	storageFiles := storage.New(db, root, cfg.Limits.Upload)
	must(t, storageFiles.Identity())
	_, err = db.CreateUser(t.Context(), "tester", nil, storageFiles.Prepare)
	must(t, err)
	key, err := db.CreateKey(t.Context(), "tester", "adapter")
	must(t, err)
	daemon := api.New(cfg, db, storageFiles, reg)
	defer daemon.Close()
	server := httptest.NewServer(daemon)
	defer server.Close()
	t.Setenv("SEANCER_CONFIG", "user.toml")
	must(t, os.WriteFile("user.toml", []byte(fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='aa'\nurl=%q\nkey=%q\n", t.TempDir(), server.URL, key)), 0600))
	run := func(want int, args ...string) map[string]any {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := cli.Run(t.Context(), args, &out, &stderr, false, "test", ""); code != want {
			t.Fatalf("%v: exit %d %s %s", args, code, out.String(), stderr.String())
		}
		var result map[string]any
		must(t, json.Unmarshal(out.Bytes(), &result))
		return result
	}

	const kind = "layout.calibre-lvs"
	args := []string{"run", kind, "--mode", "call", "--wait", "0",
		"--set", "resources.memory_mb=8192", "--set", "resources.max_runtime_s=60"}
	for key, name := range map[string]string{"layout": "test.OAS", "rule_file": "custom.rule", "schematic": "source.cdl"} {
		must(t, os.WriteFile(name, []byte("// fixture\n"), 0600))
		args = append(args, "--in", key+"="+name)
	}
	args = append(args, "--set", "defines.X=true", "--set", "svrf_overrides=LAYOUT CASE YES")
	handle := run(0, append(args, "--set", "top=TOP")...)["handle"].(string)
	for _, fetch := range []string{"auto", "all"} {
		result := run(0, "result", handle, "--fetch", fetch, "-o", fetch)
		summary := result["summary"].(map[string]any)
		if summary["svrf_overridden"] != true {
			t.Fatal(summary)
		}
		if summary["format"] != "oasis" || summary["calibre_version"] != "2025.2_1" || result["verdict"] != "pass" {
			t.Fatal(result)
		}
		for _, file := range []string{kind + ".log", "lvs.rep", "erc.db", "erc.sum"} {
			data, e := os.ReadFile(filepath.Join(fetch, file))
			must(t, e)
			if len(data) == 0 || file == kind+".log" && !bytes.Contains(data, []byte("Calibre v2025.2")) {
				t.Fatal(file)
			}
		}
	}

	// A completed comparison with a negative verdict remains downloadable.
	handle = run(7, append(args, "--set", "top=FAIL_CASE")...)["handle"].(string)
	failed := run(7, "result", handle, "--fetch", "all", "-o", "negative")
	if failed["state"] != "succeeded" || failed["verdict"] != "fail" {
		t.Fatal(failed)
	}
	_, err = os.Stat("negative/lvs.rep")
	must(t, err)
	if failed["summary"].(map[string]any)["status"] != "not_compared" {
		t.Fatal(failed)
	}
}
