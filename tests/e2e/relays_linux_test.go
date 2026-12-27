package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

func TestRelays(t *testing.T) {
	bin := binary(t, "seancerd")
	gw, worker := start(t, bin, 2), start(t, bin, 2)
	dir := t.TempDir()
	cli := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "user.toml")}
	cli.write(server("gw", gw.url, gw.key))
	configure := func(d *daemon, extra string) {
		d.stop()
		b, e := os.ReadFile(d.conf)
		check(t, e)
		check(t, os.WriteFile(d.conf, append(b, extra...), 0600))
		d.serve()
	}
	configure(worker, "\n[limits]\nmax_batch_submit=1\n[gateway]\nenabled=true\nkey='internal'\n")
	configure(gw, fmt.Sprintf("\n[limits]\nmax_batch_submit=1\n[[relays]]\nname='bb'\nurl=%q\ngateway_key='internal'\n", worker.url))
	info, e := gw.Info(t.Context())
	check(t, e)
	if len(info.Features) != 1 || info.Features[0] != "relays" || len(info.Relays) != 1 || info.Relays[0].Name != "bb" {
		t.Fatal(info)
	}
	const prefix = "/v1/relays/bb/v1/"
	request := func(d *daemon, path, key, name, hop string, want int) {
		req, _ := http.NewRequest("GET", d.url+path, nil)
		req.Header.Set("Authorization", "Bearer "+d.key)
		req.Header.Set("X-Seancer-Gateway-Key", key)
		req.Header.Set("X-Seancer-Gateway-User", name)
		if hop != "" {
			req.Header.Set("X-Seancer-Relay-Hop", hop)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: got %d want %d", path, res.StatusCode, want)
		}
		if want == 200 {
			var i proto.Info
			if json.NewDecoder(res.Body).Decode(&i) != nil || i.User != "alice" {
				t.Errorf("wrong identity %q", i.User)
			}
		}
	}
	request(gw, "/v1/info", "fake", "bob", "", 200)
	request(gw, prefix+"info", "fake", "bob", "1", 400)
	request(gw, "/v1/relays/missing/v1/info", "fake", "bob", "", 404)
	request(worker, "/v1/info", "fake", "alice", "", 401)
	request(worker, "/v1/info", "internal", "../bad", "", 401)
	db := dbAt(t, worker.db)
	change(t, db, "UPDATE users SET username='old' WHERE username='alice'")
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() { request(gw, prefix+"info", "fake", "bob", "", 200) })
	}
	group.Wait()
	var uid string
	check(t, db.QueryRow("SELECT user_id FROM users WHERE username='alice' AND quota_bytes IS NULL").Scan(&uid))
	_, e = os.Stat(filepath.Join(filepath.Dir(worker.conf), "users", uid, "home/data"))
	check(t, e)
	change(t, db, "UPDATE users SET disabled=1 WHERE username='alice'")
	request(gw, prefix+"info", "fake", "bob", "", 401)
	change(t, db, "UPDATE users SET disabled=0 WHERE username='alice'")
	if len(cli.run(0, "servers")["servers"].(obj)) != 2 {
		t.Fatal("missing worker")
	}
	cli.run(0, "kinds")
	cli.run(0, "usage")
	check(t, os.WriteFile(filepath.Join(dir, "input"), []byte(strings.Repeat("data", 65536)), 0600))
	h := cli.run(4, "run", "echo", "--server", "bb", "--in", "x=input", "--set", "sleep_s=0.4", "--set", "write_bytes=64", "--wait", "0")["handle"].(string)
	if !strings.HasPrefix(h, "bb/") {
		t.Fatal(h)
	}
	logs, e := cli.cmd("logs", h, "--tail", "1", "--follow").Output()
	check(t, e)
	if len(logs) == 0 {
		t.Fatal("empty log")
	}
	cli.run(0, "wait", h)
	cli.run(0, "result", h, "--fetch", "auto", "-o", "out")
	if data, e := os.ReadFile(filepath.Join(dir, "out", "payload.bin")); e != nil || len(data) != 64 {
		t.Fatal(e, len(data))
	}
	if len(cli.run(0, "ls")["tasks"].([]any)) != 1 {
		t.Fatal("missing task")
	}
	watch := cli.cmd("events", "--server", "bb", "--follow")
	pipe, e := watch.StdoutPipe()
	check(t, e)
	check(t, watch.Start())
	defer func() { watch.Process.Kill(); watch.Wait() }()
	first := make(chan string, 1)
	go func() {
		dec := json.NewDecoder(pipe)
		for {
			var event obj
			if err := dec.Decode(&event); err != nil {
				first <- err.Error()
				return
			}
			if event["type"] == "x.ready" {
				first <- fmt.Sprint(event["server"])
				return
			}
		}
	}()
	eventually(t, func() bool {
		cli.run(0, "emit", "bb", "x.ready", "--data", "{}")
		select {
		case source := <-first:
			if source != "bb" {
				t.Fatal(source)
			}
			return true
		case <-time.After(100 * time.Millisecond):
			return false
		}
	})
	h = cli.run(4, "run", "echo", "--server", "bb", "--set", "sleep_s=15", "--wait", "0")["handle"].(string)
	cli.run(0, "cancel", h)
	cli.run(6, "wait", h)

	// With a one-task batch limit on each node this workflow must use both.
	check(t, os.WriteFile(filepath.Join(dir, "spread.yaml"), []byte("tasks:\n  first:\n    kind: echo\n  second:\n    kind: echo\n"), 0600))
	cli.run(3, "plan", "-f", "spread.yaml")
	plan := cli.run(0, "plan", "--spread", "-f", "spread.yaml")
	if len(plan["placements"].([]any)) != 2 || len(plan["uploads_by_server"].(obj)) != 2 {
		t.Fatal(plan)
	}
	spread := cli.run(0, "run", "--spread", "-f", "spread.yaml", "--wait", "10s", "--run-id", "relay-spread")
	seen := map[string]bool{}
	for _, v := range spread["tasks"].(obj) {
		item := v.(obj)
		handle := item["handle"].(string)
		node, _, _ := strings.Cut(handle, "/")
		seen[node] = true
		if item["placement"].(obj)["server"] != node || cli.run(0, "explain", handle)["placement"].(obj)["server"] != node {
			t.Fatal(item)
		}
		cli.run(0, "result", handle)
	}
	if !seen["gw"] || !seen["bb"] {
		t.Fatal(seen)
	}
}
