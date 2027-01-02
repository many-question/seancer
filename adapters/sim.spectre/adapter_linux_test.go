package spectre

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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

//go:embed manifest.json run.py pdks.example.json test_adapter.py testdata/mock_spectre.py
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
	for _, name := range []string{"manifest.json", "run.py", "pdks.example.json", "test_adapter.py", "testdata/mock_spectre.py"} {
		data, err := files.ReadFile(name)
		must(t, err)
		if name == "manifest.json" {
			var m map[string]any
			must(t, json.Unmarshal(data, &m))
			env := m["env"].(map[string]any)
			env["SPECTRE_BIN"] = filepath.Join(dir, "testdata/mock_spectre.py")
			env["SPECTRE_PDKS_FILE"] = filepath.Join(dir, "catalog.json")
			catalog := fmt.Sprintf(`{"demo_pdk":{"root":%q,"redact_prefixes":["/legacy/"],"default_corner":"tt","corners":{"tt":{"includes":[]}}}}`, dir)
			must(t, os.WriteFile(env["SPECTRE_PDKS_FILE"].(string), []byte(catalog), 0600))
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

// Exercise both input representations and the real result downloader. Only the
// licensed simulator and its launcher are replaced.
func TestFetch(t *testing.T) {
	cfg := config.Defaults()
	cfg.Resources = []proto.HostResource{{Type: "tool", Name: "spectre", Version: "26.1"}}
	reg, err := kinds.New("basic", nil)
	must(t, err)
	must(t, reg.Load([]string{install(t)}, false, ""))
	req := proto.TaskRequest{Kind: "sim.spectre", Mode: proto.Batch, Inputs: map[string]proto.InputRef{"netlist": {File: "x.scs"}}}
	if _, e := reg.Validate(req, nil, false); e == nil || e.Code != proto.Unsupported {
		t.Fatal("missing tool accepted")
	}
	req.Mode = proto.Service
	if _, e := reg.Validate(req, cfg.Resources, false); e == nil {
		t.Fatal("service accepted")
	}

	t.Chdir(t.TempDir())
	root := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(root, "db"), cfg.Limits.Storage, 0)
	must(t, err)
	defer db.Close()
	storageFiles := storage.New(db, root, cfg.Limits.Upload)
	must(t, storageFiles.Identity())
	uid, err := db.CreateUser(t.Context(), "tester", nil, storageFiles.Prepare)
	must(t, err)
	// The unpack cache seals directories with 0555. Unseal this fixture before TempDir cleanup.
	t.Cleanup(func() {
		cache := filepath.Join(root, "users", uid, "_internal/unpacked")
		must(t, filepath.WalkDir(cache, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		}))
	})
	key, err := db.CreateKey(t.Context(), "tester", "adapter")
	must(t, err)
	daemon := api.New(cfg, db, storageFiles, reg)
	defer daemon.Close()
	server := httptest.NewServer(daemon)
	defer server.Close()
	t.Setenv("SEANCER_CONFIG", "user.toml")
	must(t, os.WriteFile("user.toml", []byte(fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='aa'\nurl=%q\nkey=%q\n", t.TempDir(), server.URL, key)), 0600))
	must(t, os.Mkdir("tb", 0700))
	must(t, os.Mkdir("models", 0700))
	must(t, os.WriteFile("models/cell.scs", []byte("// bundled"), 0600))
	must(t, os.WriteFile("tb/test.scs", []byte("// wait-for-test print-paths\nsimulator lang=spectre\ninclude \"../models/cell.scs\"\n"), 0600))
	must(t, os.WriteFile("test.spi", []byte("* spice\n"), 0600))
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
	for _, tc := range []struct{ input, mode, fetch, marker string }{
		{"tb/test.scs", "batch", "auto", `include "./_input/tb/test.scs"`},
		{"test.spi", "call", "all", "simulator lang=spice\n.include \"./_input/netlist.spi\""},
	} {
		want := 0
		if tc.mode == "batch" {
			want = 4 // queued or running
		}
		result := run(want, "run", "sim.spectre", "--mode", tc.mode, "--in", "netlist="+tc.input, "--set", "pdk=demo_pdk", "--set", "resources.max_runtime_s=60", "--wait", "0")
		handle := result["handle"].(string)
		work := filepath.Join(root, "users", uid, "home", "sim.spectre", strings.TrimPrefix(handle, "aa/"))
		if tc.mode == "batch" {
			// The launcher cannot finish until follow delivers its first diagnostic.
			reader, writer := io.Pipe()
			go func() {
				cli.Run(t.Context(), []string{"logs", handle, "--follow"}, writer, io.Discard, false, "test", "")
				writer.Close()
			}()
			defer reader.Close()
			first := make([]byte, len("Version"))
			_, e := io.ReadFull(reader, first)
			must(t, e)
			if string(first) != "Version" {
				t.Fatal(string(first))
			}
			must(t, os.WriteFile(filepath.Join(work, "continue"), nil, 0600))
			rest, e := io.ReadAll(reader)
			must(t, e)
			if !bytes.Contains(rest, []byte("2 warnings")) {
				t.Fatal(string(rest))
			}
		}
		data, e := os.ReadFile(filepath.Join(work, "argv.json"))
		must(t, e)
		var argv []string
		must(t, json.Unmarshal(data, &argv))
		if !slices.Contains(argv, "-I_input") || slices.Contains(argv, "-I") {
			t.Fatalf("expected a joined Spectre include flag, got %q", argv)
		}
		b, e := os.ReadFile(filepath.Join(work, "seancer_run.scs"))
		must(t, e)
		if !bytes.Contains(b, []byte(tc.marker)) {
			t.Fatal(string(b))
		}
		result = run(0, "result", handle, "--fetch", tc.fetch, "-o", tc.fetch)
		summary := result["summary"].(map[string]any)
		if summary["errors"] != float64(0) || summary["warnings"] != float64(2) || summary["raw_files"] != float64(3) {
			t.Fatal(summary)
		}
		for _, file := range []string{"raw.tar.gz", "sim.spectre.log"} {
			data, e := os.ReadFile(filepath.Join(tc.fetch, file))
			must(t, e)
			if tc.mode == "batch" && file == "sim.spectre.log" && (bytes.Count(data, []byte("Version 26.1")) != 1 || bytes.Count(data, []byte("[site]")) != 2 || bytes.Contains(data, []byte("private.scs")) || bytes.Contains(data, []byte("/legacy/"))) {
				t.Fatal("unredacted or duplicated log")
			}
			if len(data) == 0 || file == "sim.spectre.log" && (!bytes.Contains(data, []byte("Version 26.1")) || !bytes.Contains(data, []byte("2 warnings"))) {
				t.Fatal(file)
			}
		}
	}

	must(t, os.WriteFile("recover.scs", []byte("// exit=139\n"), 0600))
	task := run(0, "run", "sim.spectre", "--mode", "call", "--in", "netlist=recover.scs", "--set", "resources.max_runtime_s=60")
	result := run(0, "result", task["handle"].(string), "--fetch", "all", "-o", "recover")
	summary := result["summary"].(map[string]any)
	if result["state"] != "succeeded" || summary["teardown_sigsegv"] != true || summary["waveform_verified"] != true || summary["raw_exit_code"] != float64(139) {
		t.Fatal(result)
	}
	log := run(0, "logs", task["handle"].(string))
	if !strings.Contains(log["log"].(string), "recovered verified waveform") {
		t.Fatal(log)
	}
	must(t, os.WriteFile("truncated.scs", []byte("// exit=139 truncated-data\n"), 0600))
	failed := run(1, "run", "sim.spectre", "--mode", "call", "--in", "netlist=truncated.scs",
		"--set", "resources.max_runtime_s=60", "--set", "format=psfascii")
	if failed["state"] != "failed" {
		t.Fatal(failed)
	}
	log = run(0, "logs", failed["handle"].(string))
	if !strings.Contains(log["log"].(string), "waveform integrity check failed") {
		t.Fatal(log)
	}

	file, err := os.Open("recover/raw.tar.gz")
	must(t, err)
	defer file.Close()
	gz, err := gzip.NewReader(file)
	must(t, err)
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, e := tr.Next()
		must(t, e)
		if h.Name == "raw/tran.tran" {
			b, e := io.ReadAll(tr)
			must(t, e)
			if string(b) != "\x00\xffwave" {
				t.Fatal(string(b))
			}
			break
		}
	}
}
