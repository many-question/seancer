package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

type obj = map[string]any

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func binary(t *testing.T, name string) string {
	t.Helper()
	if path := os.Getenv(strings.ToUpper(name) + "_TEST_BINARY"); path != "" {
		return path
	}
	dst := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		dst += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", dst, "../../cmd/"+name)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("build %s: %v %s", name, e, b)
	}
	return dst
}

type client struct {
	t                *testing.T
	bin, dir, config string
}

func (c client) cmd(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(c.t.Context(), c.bin, args...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "SEANCER_CONFIG="+c.config)
	cmd.Stderr = os.Stderr
	return cmd
}
func (c client) run(code int, args ...string) obj {
	c.t.Helper()
	cmd := c.cmd(args...)
	b, err := cmd.Output()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
		c.t.Fatalf("%v: want %d got %v %s", args, code, err, b)
	}
	if args[0] == "events" && code == 0 {
		var events []obj
		for _, line := range bytes.Split(bytes.TrimSpace(b), []byte{'\n'}) {
			if len(line) > 0 {
				var ev obj
				check(c.t, json.Unmarshal(line, &ev))
				events = append(events, ev)
			}
		}
		return obj{"events": events}
	}
	var data obj
	check(c.t, json.Unmarshal(b, &data))
	if data["exit_code"] != float64(code) {
		c.t.Fatalf("%v: %s", args, b)
	}
	return data
}

func (c client) write(servers string) {
	check(c.t, os.WriteFile(c.config, []byte(fmt.Sprintf(`[client]
state_dir=%q
[routing]
start_grace="1s"
%s
`, filepath.Join(c.dir, "state"), servers)), 0600))
}
func server(name, url, key string) string {
	return fmt.Sprintf("[[servers]]\nname=%q\nurl=%q\nkey=%q\n", name, url, key)
}

func TestConcurrentRun(t *testing.T) {
	dir := t.TempDir()
	c := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	var sends atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	res := proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 60}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v any
		switch r.URL.Path {
		case "/v1/info":
			v = proto.Info{User: "u", InstanceID: "one", Limits: proto.Limits{Batch: &res}}
		case "/v1/kinds":
			v = proto.KindsResponse{Items: []proto.Kind{{Kind: "echo", Modes: []proto.Mode{proto.Batch}, DefaultResources: &res}}}
		case "/v1/usage", "/v1/files":
			v = obj{}
		case "/v1/quotes":
			v = proto.Quote{QuoteSnapshot: proto.QuoteSnapshot{ID: "q", MaxTasks: 1, ExpiresAt: time.Now().Add(time.Minute), Price: proto.ComputePrice{Unit: "CNY"}}}
		case "/v1/tasks":
			if sends.Add(1) == 1 {
				close(entered)
				<-release
			}
			w.WriteHeader(201)
			v = proto.Task{ID: "tsk_one", State: proto.Succeeded}
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(v)
	}))
	defer srv.Close()
	a := c.cmd("run", "echo", "--run-id", "r1")
	c.write(server("aa", srv.URL, "test-key"))
	var buf bytes.Buffer
	a.Stdout = &buf
	check(t, a.Start())
	defer func() {
		if a.ProcessState == nil {
			a.Process.Kill()
			a.Wait()
		}
	}()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("submit timed out")
	}
	b := c.run(4, "run", "echo", "--run-id", "r1", "--wait", "1s")
	if _, ok := b["handle"]; ok || b["error_code"] != "submitting" || sends.Load() != 1 {
		t.Fatal(b)
	}
	close(release)
	check(t, a.Wait())
	if !strings.Contains(buf.String(), "aa/tsk_one") {
		t.Fatal(buf.String())
	}
}
