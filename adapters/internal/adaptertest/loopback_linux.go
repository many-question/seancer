// Package adaptertest exercises the real command binaries using a synthetic site.
package adaptertest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
)

type object = map[string]any

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func binary(t *testing.T, name string) string {
	if path := os.Getenv(strings.ToUpper(name) + "_TEST_BINARY"); path != "" {
		return path
	}
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, "../../cmd/"+name)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v %s", name, err, data)
	}
	return path
}

// Loopback installs the embedded adapter and replaces only its tool launcher.
func Loopback(t *testing.T, src fs.FS, mock string, cases []Case) {
	t.Helper()
	daemon, client := binary(t, "seancerd"), binary(t, "seancer")
	dir, work := t.TempDir(), t.TempDir()
	check(t, os.Mkdir(filepath.Join(dir, "testdata"), 0700))
	for _, name := range []string{"run.py", "test_adapter.py", "pdks.example.json", mock} {
		data, err := fs.ReadFile(src, name)
		check(t, err)
		check(t, os.WriteFile(filepath.Join(dir, name), bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), 0700))
	}
	raw, err := fs.ReadFile(src, "manifest.json")
	check(t, err)
	var manifest object
	check(t, json.Unmarshal(raw, &manifest))
	kind := manifest["kind"].(string)
	tool := manifest["required_resources"].([]any)[0].(object)
	file := filepath.Join(dir, "site.json")
	env := manifest["env"].(object)
	env[manifest["catalog_watch_env"].(string)] = file
	scratch := t.TempDir()
	for k := range env {
		if strings.HasSuffix(k, "_BIN") {
			env[k] = filepath.Join(dir, mock)
		}
		if strings.HasSuffix(k, "_WORK_ROOT") {
			env[k] = scratch
		}
	}
	raw, err = json.Marshal(manifest)
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0600))
	t.Run("Python", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "python3", "test_adapter.py", "-v")
		cmd.Dir = dir
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("%v: %s", e, out)
		}
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	addr := listener.Addr().String()
	check(t, listener.Close())
	config := filepath.Join(work, "server.toml")
	check(t, os.WriteFile(config, []byte(fmt.Sprintf("[server]\nlisten=%q\ndata_root=%q\n[kinds]\nmanifest_dirs=[%q]\n[[resources]]\ntype='tool'\nname=%q\nversion=%q\n", addr, t.TempDir(), dir, tool["name"], tool["version"])), 0600))
	admin := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), daemon, append([]string{"admin", "--config", config}, args...)...)
		out, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("admin: %v, %s", e, out)
		}
		return strings.TrimSpace(string(out))
	}
	admin("user", "create", "tester")
	key := admin("key", "create", "tester")
	proc := exec.Command(daemon, "serve", "--config", config)
	proc.Stderr = os.Stderr
	check(t, proc.Start())
	defer func() { proc.Process.Signal(syscall.SIGTERM); check(t, proc.Wait()) }()
	base := "http://" + addr
	probe := api.New(base, key, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := probe.Info(t.Context()); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	user := filepath.Join(work, "user.toml")
	check(t, os.WriteFile(user, []byte(fmt.Sprintf("[client]\nstate_dir=%q\n[[servers]]\nname='demo'\nurl=%q\nkey=%q\n", t.TempDir(), base, key)), 0600))
	run := func(want int, args ...string) object {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), client, args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "SEANCER_CONFIG="+user)
		cmd.Stderr = os.Stderr
		data, e := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%v: expected %d, got %v %s", args, want, e, data)
		}
		var out object
		check(t, json.Unmarshal(data, &out))
		return out
	}
	root := t.TempDir()
	for i, name := range []string{"initial1", "demo_pdk"} {
		site := object{"root": root, "redact_prefixes": []string{"/srv/legacy/"}, "corners": object{"none": object{"includes": []any{}}}, "drc": object{}, "lvs": object{}, "pex": object{}}
		data, e := json.Marshal(object{name: site})
		check(t, e)
		check(t, os.WriteFile(file, data, 0600))
		stamp := time.Unix(1750000000+int64(i), 0)
		check(t, os.Chtimes(file, stamp, stamp))
		info := run(0, "kind", kind)["kinds"].(object)[kind+"@1"].(object)["demo"].(object)
		pdks := info["catalog"].(object)["pdks"].(object)
		if len(pdks) != 1 || pdks[name] == nil || strings.Contains(fmt.Sprint(info), root) {
			t.Fatal(info)
		}
	}

	for i, tc := range cases {
		args := []string{"run", kind + "@1", "--mode", tc.Mode, "--wait", "15s", "--set", "resources.max_runtime_s=10", "--set", "pdk=demo_pdk"}
		for k, v := range tc.Inputs {
			name := fmt.Sprintf("fixture%d_%s", i, k)
			check(t, os.WriteFile(filepath.Join(work, name), []byte(v), 0600))
			args = append(args, "--in", k+"="+name)
		}
		if tc.Top != "" {
			args = append(args, "--set", "top="+tc.Top)
		}
		result := run(tc.Exit, args...)
		if tc.Exit == 1 {
			if result["state"] != "failed" || result["error"].(object)["code"] != "run_failed" {
				t.Fatal(result)
			}
			continue
		}
		dst := t.TempDir()
		out := run(tc.Exit, "result", result["handle"].(string), "--fetch", "all", "-o", dst)
		if out["state"] != "succeeded" || out["verdict"] != tc.Verdict {
			t.Fatal(out)
		}
		for _, name := range append(tc.Files, kind+".log") {
			b, e := os.ReadFile(filepath.Join(dst, name))
			check(t, e)
			if len(b) == 0 || bytes.Contains(b, []byte(root)) || bytes.Contains(b, []byte(scratch)) || bytes.Contains(b, []byte(dir)) {
				t.Fatal("empty or unredacted", name)
			}
			if name == kind+".log" && !bytes.Contains(b, []byte("[site]")) {
				t.Fatal("missing redaction")
			}
		}
	}
	left, err := os.ReadDir(scratch)
	check(t, err)
	if len(left) != 0 {
		t.Fatal("scratch not cleaned")
	}
}

type Case struct {
	Mode, Top, Verdict string
	Inputs             map[string]string
	Exit               int
	Files              []string
}
