package ops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const fleetText = `[fleet]
name="example-cluster"
entry="entry"
[[nodes]]
name="entry"
role="entry"
ssh="entry-host"
systemd_scope="user"
env_file="/site/env"
seancerd_bin="/site/bin/seancerd"
config_path="/site/server.toml"
adapter_dir="/site/adapter"
data_root="/site/data"
[[nodes]]
name="worker-a"
role="worker"
ssh="worker-host"
sudo_ssh="worker-admin"
systemd_scope="system"
seancerd_bin="/site/bin/seancerd"
config_path="/site/server.toml"
data_root="/site/data"
adapter_dir="/site/adapter"
selinux_bin_type="bin_t"
`
const statusLine = "instance_id=example users=2 journal_mode=wal pending_fs_ops=0 isolation=basic sandbox_verified=false free_bytes=100 queued=1 running=0 active_tasks=1 trash=0"

func fixture(t *testing.T) (*Manager, *fake) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "fleet.toml")
	t.Setenv("SEANCER_OPS_FLEET", file)
	if err := os.WriteFile(file, []byte(fleetText), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	r := new(fake)
	return &Manager{Fleet: f, Runner: r}, r
}

type fake struct {
	mu      sync.Mutex
	calls   []string
	respond func(string, string) ([]byte, error)
}

func (r *fake) Run(ctx context.Context, host, script string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, host+" "+script)
	r.mu.Unlock()
	if r.respond != nil {
		return r.respond(host, script)
	}
	if strings.Contains(script, "'python3'") {
		if strings.HasPrefix(script, words("python3", "-", "users")) {
			return []byte(`[{"username":"alice","active_keys":1}]`), nil
		}
		if strings.HasPrefix(script, words("python3", "-", "pdks")) {
			return []byte("[]"), nil
		}
		return json.Marshal(object{"admin": statusLine, "sha256": strings.Repeat("a", 64), "systemd": object{"active_state": "active"}})
	}
	if strings.Contains(script, "'key' 'create'") {
		return []byte(strings.Repeat("a", 64) + "\n"), nil
	}
	if strings.Contains(script, "'key' 'list'") {
		return []byte(`key_1 abcdef12 "two words" 2026-01-01 active`), nil
	}
	if strings.Contains(script, "'user' 'show'") {
		return []byte(`{"effective":{"max_cpu":4}}`), nil
	}
	if strings.Contains(script, "'admin'") {
		return []byte(statusLine), nil
	}
	return nil, nil
}
func (r *fake) Copy(ctx context.Context, host, local, remote string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, "copy "+host+" "+filepath.Base(local)+" "+remote)
	return nil
}

func TestFleet(t *testing.T) {
	m, _ := fixture(t)
	if !slices.Equal(m.Fleet.Meta.RollingOrder, []string{"worker-a", "entry"}) || m.Fleet.Nodes[0].Service != "seancerd.service" {
		t.Fatal(m.Fleet)
	}
	for _, pair := range [][2]string{
		{"entry=\"entry\"", "entry='absent'"}, {"name=\"worker-a\"", "name='entry'"}, {"role=\"worker\"", "role='other'"}, {"systemd_scope=\"user\"", "systemd_scope='bad'"},
		{"entry-host", "-oOther"}, {"entry-host", "bad;host"}, {"/site/env", "relative"}, {"/site/env", "/tmp/../x"}, {"/site/env", "/x;cmd"}, {"/site/env", "/x\\ny"},
		{"env_file", "unknown"}, {"[fleet]", "[fleet]\nrolling_order=['entry','entry']"},
	} {
		p := os.Getenv("SEANCER_OPS_FLEET")
		if e := os.WriteFile(p, []byte(strings.Replace(fleetText, pair[0], pair[1], 1)), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := Load(p); e == nil {
			t.Errorf("accepted %q", pair)
		}
	}
}

func TestParallelInspection(t *testing.T) {
	m, r := fixture(t)
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	r.respond = func(host, script string) ([]byte, error) {
		ready <- struct{}{}
		<-release
		if host == "entry-host" {
			return nil, errors.New("offline")
		}
		return json.Marshal(object{"admin": statusLine, "sha256": strings.Repeat("b", 64)})
	}
	done := make(chan Result, 1)
	go func() { v, _ := m.Execute(t.Context(), "status", Options{}); done <- v }()
	for range 2 {
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("serial probe")
		}
	}
	close(release)
	v := <-done
	if v.OK || len(r.calls) != 2 || v.Results[0].OK || !v.Results[1].OK {
		t.Fatal(v)
	}
	d := v.Results[1].Data.(object)
	if d["sha12"] != "bbbbbbbbbbbb" || d["admin"].(object)["active_tasks"] != int64(1) {
		t.Fatal(d)
	}
}

func TestGuardAndRoll(t *testing.T) {
	m, r := fixture(t)
	r.respond = func(host, script string) ([]byte, error) { return []byte("instance_id=x running=2"), nil }
	for _, op := range []string{"service stop", "service restart"} {
		r.calls = nil
		v, e := m.Execute(t.Context(), op, Options{All: true})
		if e != nil || v.OK || len(v.Results) != 1 || !strings.Contains(v.Results[0].Error, "running=2") || len(r.calls) != 1 {
			t.Fatal(v, e, r.calls)
		}
	}
	r.calls = nil
	v, e := m.Execute(t.Context(), "service restart", Options{All: true, Force: true})
	if e != nil || !v.OK || len(r.calls) != 6 || !strings.HasPrefix(r.calls[0], "worker-admin sudo -n systemctl restart") || !strings.Contains(r.calls[1], "is-active") || !strings.Contains(r.calls[2], "worker-host ") || !strings.Contains(r.calls[3], "systemctl --user restart") || !strings.Contains(r.calls[5], "source '/site/env'") {
		t.Fatal(v, e, r.calls)
	}
	for _, fail := range []string{"is-active", "'status'"} {
		r.calls = nil
		r.respond = func(host, script string) ([]byte, error) {
			if strings.Contains(script, fail) {
				return nil, errors.New("health failure")
			}
			return nil, nil
		}
		v, e = m.Execute(t.Context(), "service restart", Options{All: true, Force: true})
		if e != nil || v.OK || len(v.Results) != 1 || v.Results[0].Node != "worker-a" {
			t.Fatal(v, e)
		}
	}
	r.respond = nil
	m.Fleet.Meta.RollingOrder = []string{"entry", "worker-a"}
	v, e = m.Execute(t.Context(), "service start", Options{All: true})
	if e != nil || !v.OK || v.Results[0].Node != "entry" {
		t.Fatal(v, e)
	}
	if _, e = adminStatus("instance_id=x"); e == nil {
		t.Fatal("missing running count accepted")
	}
}

func TestDeployment(t *testing.T) {
	m, r := fixture(t)
	dir := t.TempDir()
	put := func(name, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	o := Options{Node: "worker-a", Path: put("bin", "MZ")}
	if _, e := m.Execute(t.Context(), "deploy bin", o); e == nil || len(r.calls) != 0 {
		t.Fatal("accepted PE")
	}
	contents := "\x7fELFbinary"
	put("bin", contents)
	o.Restart = true
	v, e := m.Execute(t.Context(), "deploy bin", o)
	calls := strings.Join(r.calls, "\n")
	if e != nil || !v.OK || !strings.Contains(calls, fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))) {
		t.Fatal(v, e, calls)
	}
	pos := -1
	for _, part := range []string{"'status'", "copy worker-host bin /site/bin/seancerd.tmp-", "sha256sum -c", "chmod 0755", "worker-admin sudo -n chcon", "mv -fT", "systemctl restart", "is-active"} {
		next := strings.Index(calls, part)
		if next <= pos {
			t.Fatal(part, calls)
		}
		pos = next
	}
	put("run.py", "pass")
	put("manifest.json", "{}")
	for _, manifest := range []bool{false, true} {
		r.calls = nil
		v, e = m.Execute(t.Context(), "deploy adapter", Options{Node: "entry", Path: dir, WithManifest: manifest})
		calls = strings.Join(r.calls, "\n")
		if e != nil || !v.OK || !strings.Contains(calls, "/site/adapter/run.py.tmp-") || strings.Contains(calls, "manifest.json") != manifest {
			t.Fatal(v, e, calls)
		}
	}
	r.calls = nil
	r.respond = func(host, script string) ([]byte, error) {
		if strings.Contains(script, "sha256sum") {
			return nil, errors.New("mismatch")
		}
		return nil, nil
	}
	v, e = m.Execute(t.Context(), "deploy adapter", Options{All: true, Path: dir})
	calls = strings.Join(r.calls, "\n")
	if e != nil || v.OK || strings.Contains(calls, "mv -fT") || !strings.Contains(calls, "rm -f") || len(v.Results) != 1 {
		t.Fatal(v, e, calls)
	}
}

func TestCLI(t *testing.T) {
	_, r := fixture(t)
	run := func(want int, tty bool, args ...string) string {
		var out bytes.Buffer
		code := Run(t.Context(), args, nil, &out, tty, r)
		if code != want {
			t.Fatalf("%v: %d %s", args, code, out.String())
		}
		return out.String()
	}
	if !strings.Contains(run(0, true, "status"), "RUNNING") {
		t.Fatal("missing table")
	}
	if !json.Valid([]byte(run(0, false, "user", "list"))) {
		t.Fatal("missing json")
	}
	r.calls = nil
	result := run(0, true, "--json", "key", "create", "alice", "--desc", "a'b $(echo)")
	if strings.Count(result, strings.Repeat("a", 64)) != 1 || len(r.calls) != 1 || !strings.Contains(r.calls[0], quote("a'b $(echo)")) || !strings.HasPrefix(r.calls[0], "entry-host set -a") {
		t.Fatal("unsafe key invocation")
	}
	if !strings.Contains(run(0, false, "key", "list", "alice"), "two words") {
		t.Fatal("key description")
	}
	run(0, false, "user", "create", "alice", "--quota", "10GiB")
	run(0, false, "user", "enable", "alice")
	run(0, false, "user", "credit", "alice", "set", "-2.5")
	run(0, false, "user", "budget", "alice", "--cap", "default", "--refill-amount", "2", "--period-s", "100")
	run(2, false, "user", "credit", "alice", "add", "NaN")
	run(2, false, "user", "budget", "alice", "--period-s", "0")
	run(0, false, "user", "limits", "alice", "--cpu", "0", "--memory-mb", "default")
	if !strings.Contains(run(0, false, "user", "show", "alice"), "max_cpu") {
		t.Fatal("missing limits")
	}
	run(2, false, "user", "limits", "alice", "--cpu", "-1")
	run(0, false, "user", "disable", "alice")
	run(0, false, "key", "revoke", "abcdef12")
	run(0, false, "quota", "set", "alice", "default", "--all")
	run(0, false, "logs", "worker-a", "--lines=50")
	if !strings.Contains(r.calls[len(r.calls)-1], "worker-admin sudo -n journalctl -u 'seancerd.service' --no-pager -n 50") {
		t.Fatal(r.calls)
	}
	run(0, false, "logs", "entry")
	if !strings.Contains(r.calls[len(r.calls)-1], "journalctl --user") {
		t.Fatal("wrong scope")
	}
	run(0, false, "pdk", "list", "--node", "entry")
	run(0, false, "service", "status", "--all")
	for _, cmd := range []string{"logs entry --lines 0", "service restart", "status --node other", "user disable alice --all", "quota set alice invalid", "quota set alice default --all --node entry", "key create alice --desc=--config=x", "key revoke abc", "deploy bin file --all --with-manifest", "user create a;b", "service start --node entry --force"} {
		run(2, false, strings.Fields(cmd)...)
	}
	r.respond = func(host, script string) ([]byte, error) {
		return []byte(strings.Repeat("a", 64)), errors.New("offline")
	}
	if strings.Contains(run(1, false, "key", "create", "alice"), strings.Repeat("a", 64)) {
		t.Fatal("partial token leaked")
	}
}

func TestLogsFile(t *testing.T) {
	m, r := fixture(t)
	m.Fleet.Nodes[0].LogFile = "/site/logs/seancerd.log"
	r.respond = func(host, script string) ([]byte, error) {
		return []byte("line1\nline2\n"), nil
	}
	res, err := m.Execute(t.Context(), "logs", Options{Node: "entry", Lines: 25})
	if err != nil || !res.OK || res.Results[0].Data != "line1\nline2\n" {
		t.Fatalf("%+v %v", res, err)
	}
	if len(r.calls) != 1 || r.calls[0] != "entry-host tail -n 25 -- '/site/logs/seancerd.log'" {
		t.Fatalf("unexpected command: %v", r.calls)
	}
}

func TestReloadAndDrain(t *testing.T) {
	m, r := fixture(t)
	c, e := parse([]string{"drain", "on", "--node", "entry", "--reason", "maintenance window"})
	if e != nil {
		t.Fatal(e)
	}
	r.respond = func(host, s string) ([]byte, error) {
		if !strings.Contains(s, "'drain' 'on' '--reason' 'maintenance window'") {
			t.Error(s)
		}
		return []byte(`{"draining":true}`), nil
	}
	if res, err := m.Execute(t.Context(), c.action, c.Options); err != nil || !res.OK {
		t.Fatal(res, err)
	}
	st, e := adminStatus(statusLine + ` draining=true drain_reason="maintenance running=9"`)
	if e != nil || st["draining"] != true || st["running"] != int64(0) || st["drain_reason"] != "maintenance running=9" {
		t.Fatal(st, e)
	}
	r.respond = nil
	r.calls = nil
	if res, err := m.Execute(t.Context(), "service reload", Options{Node: "entry"}); err != nil || !res.OK {
		t.Fatal(res, err)
	}
	if len(r.calls) != 3 || !strings.Contains(r.calls[0], "'check'") || !strings.Contains(r.calls[1], "reload") || !strings.Contains(r.calls[2], "is-active") {
		t.Fatal(r.calls)
	}
	r.calls = nil
	r.respond = func(string, string) ([]byte, error) { return nil, errors.New("bad config") }
	if res, _ := m.Execute(t.Context(), "service reload", Options{Node: "entry"}); res.OK || len(r.calls) != 1 {
		t.Fatal(res)
	}
}
