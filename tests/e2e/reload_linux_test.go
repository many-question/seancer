package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/proto"
)

func (d *daemon) admin(args ...string) string {
	d.t.Helper()
	out, e := exec.Command(d.bin, append([]string{"admin", "--config", d.conf}, args...)...).CombinedOutput()
	if e != nil {
		d.t.Fatalf("%v: %s", args, out)
	}
	return string(out)
}

func (d *daemon) reload(conf string) {
	d.t.Helper()
	check(d.t, os.WriteFile(d.conf, []byte(conf), 0600))
	check(d.t, d.cmd.Process.Signal(syscall.SIGHUP))
}

func (d *daemon) awaitState(id string, state proto.State) {
	d.t.Helper()
	eventually(d.t, func() bool {
		task, e := d.GetTask(d.t.Context(), proto.GetTaskRequest{ID: id})
		return e == nil && task.State == state
	})
}

func TestReload(t *testing.T) {
	ctx := t.Context()
	bin := binary(t, "seancerd")
	root := t.TempDir()
	dir := filepath.Join(root, "kinds")
	check(t, os.Mkdir(dir, 0700))
	file := filepath.Join(dir, "manifest.json")
	manifest := func(title string) string {
		return fmt.Sprintf(`{"kind":"probe","version":"1","title":%q,"description":"Probe","modes":["batch"],"exec":["true"],"required_resources":[{"type":"tool","name":"probe","version":"1"}]}`, title)
	}
	check(t, os.WriteFile(file, []byte(manifest("First")), 0600))
	offline := filepath.Join(root, "offline.toml")
	data := filepath.Join(root, "absent")
	check(t, os.WriteFile(offline, []byte(fmt.Sprintf("[server]\nlisten='127.0.0.1:0'\ndata_root=%q\n[kinds]\nmanifest_dirs=[%q]\n", data, dir)), 0600))
	out, e := exec.Command(bin, "admin", "check", "--config", offline).CombinedOutput()
	if e != nil || !strings.Contains(string(out), `"probe"`) {
		t.Fatal(e, string(out))
	}
	if exec.Command(bin, "admin", "check", "--config", offline, "--json").Run() == nil {
		t.Fatal("check accepted unexpected arguments")
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Fatal("check created data root")
	}
	d := start(t, bin, 1)
	raw, e := os.ReadFile(d.conf)
	check(t, e)
	job, e := d.SubmitTask(ctx, echoJob(3))
	check(t, e)
	d.awaitState(job.ID, proto.Running)
	next := strings.Replace(string(raw), "[server]", "[server]\nname='updated'", 1)
	next = strings.Replace(next, "total_cpu=1", "total_cpu=2", 1)
	next += fmt.Sprintf(`
[[price.tiers]]
min_load=0.000001
multiplier=3.0
[limits]
max_user_cpu=2
max_upload_bytes=128
max_wait_s=12
[quotes]
ttl_s=42
max_tasks_per_quote=4
[kinds]
manifest_dirs=[%q]
[[resources]]
type="tool"
name="probe"
version="1"
`, dir)
	d.reload(next)
	eventually(t, func() bool { v, e := d.Info(ctx); return e == nil && v.Name == "updated" })
	info, e := d.Info(ctx)
	check(t, e)
	if info.Capacity.TotalCPU != 2 || info.Limits.MaxUserCPU != 2 || info.Limits.MaxUploadBytes != 128 || info.Limits.MaxWaitS != 12 || len(info.Resources) != 1 || info.Price.Multiplier != 3 {
		t.Fatal(info)
	}
	k, e := d.Kind(ctx, proto.KindRequest{Kind: "probe"})
	check(t, e)
	if k.Title != "First" {
		t.Fatal(k)
	}
	req := echoJob(0)
	req.Kind = "probe"
	q, e := d.Quote(ctx, proto.QuoteRequest{TaskRequest: req, Count: new(int64(10))})
	check(t, e)
	if q.PriceMultiplier != 3 || q.MaxTasks != 4 {
		t.Fatal(q)
	}
	check(t, os.WriteFile(file, []byte(manifest("Second")), 0600))
	d.reload(next)
	eventually(t, func() bool {
		v, e := d.Kind(ctx, proto.KindRequest{Kind: "probe"})
		return e == nil && v.Title == "Second"
	})
	d.awaitState(job.ID, proto.Running)
	bad := strings.Replace(next, "name='updated'", "name='bad'", 1)
	check(t, os.WriteFile(file, []byte("{}"), 0600))
	d.reload(bad)
	if exec.Command(bin, "admin", "check", "--config", d.conf).Run() == nil {
		t.Fatal("invalid kind accepted")
	}
	for _, conf := range []string{bad, strings.Replace(bad, "total_cpu=2", "total_cpu=-1", 1), strings.Replace(bad, "[price]", "[price]\nunit='other'", 1)} {
		d.reload(conf)
		time.Sleep(150 * time.Millisecond)
		info, e = d.Info(ctx)
		check(t, e)
		k, e = d.Kind(ctx, proto.KindRequest{Kind: "probe"})
		check(t, e)
		if info.Name != "updated" || k.Title != "Second" {
			t.Fatal(info, k)
		}
		check(t, os.WriteFile(file, []byte(manifest("Third")), 0600))
	}
	d.awaitState(job.ID, proto.Succeeded)
	d.reload(strings.Replace(next, "name='updated'", "name='final'", 1))
	eventually(t, func() bool { v, e := d.Info(ctx); return e == nil && v.Name == "final" })
}

func TestDrain(t *testing.T) {
	ctx := t.Context()
	bin := binary(t, "seancerd")
	d, worker := start(t, bin, 1), start(t, bin, 1)
	worker.stop()
	raw, e := os.ReadFile(worker.conf)
	check(t, e)
	check(t, os.WriteFile(worker.conf, append(raw, "\n[gateway]\nenabled=true\nkey='internal'\n"...), 0600))
	worker.serve()
	raw, e = os.ReadFile(d.conf)
	check(t, e)
	d.reload(string(raw) + fmt.Sprintf("\n[[relays]]\nname='worker'\nurl=%q\ngateway_key='internal'\n", worker.url))
	eventually(t, func() bool { v, e := d.Info(ctx); return e == nil && len(v.Relays) == 1 })
	one := echoJob(2)
	one.RequestID = "first"
	running, e := d.SubmitTask(ctx, one)
	check(t, e)
	d.awaitState(running.ID, proto.Running)
	batch := proto.BatchTaskRequest{RequestID: "second", Tasks: map[string]proto.TaskRequest{"x": echoJob(0)}}
	queued, e := d.SubmitBatch(ctx, batch)
	check(t, e)
	d.awaitState(queued.Tasks["x"].ID, proto.Queued)
	d.admin("drain", "on", "--reason", "planned upgrade")
	status := d.admin("status")
	if !strings.Contains(status, "draining=true") || !strings.Contains(status, `drain_reason="planned upgrade"`) {
		t.Fatal(status)
	}
	info, e := d.Info(ctx)
	check(t, e)
	if !info.Draining || info.DrainReason != "planned upgrade" {
		t.Fatal(info)
	}
	busy := func(e error) {
		t.Helper()
		var ae *api.APIError
		if !errors.As(e, &ae) || ae.StatusCode != 503 || ae.ErrorResponse.Error.Code != proto.Busy || !strings.Contains(e.Error(), "planned upgrade") {
			t.Fatal(e)
		}
	}
	_, e = d.Quote(ctx, proto.QuoteRequest{TaskRequest: echoJob(0)})
	busy(e)
	_, e = d.SubmitTask(ctx, echoJob(0))
	busy(e)
	retry, e := d.SubmitTask(ctx, one)
	check(t, e)
	replay, e := d.SubmitBatch(ctx, batch)
	check(t, e)
	if retry.ID != running.ID || replay.Tasks["x"].ID != queued.Tasks["x"].ID {
		t.Fatal("replay changed ID")
	}
	batch.RequestID = "third"
	_, e = d.SubmitBatch(ctx, batch)
	busy(e)
	dir := t.TempDir()
	cli := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	cli.write(server("entry", d.url, d.key))
	selected := cli.run(0, "run", "echo", "--wait", "10s")
	if !strings.HasPrefix(selected["handle"].(string), "worker/") {
		t.Fatal(selected)
	}
	refused := cli.run(3, "plan", "echo", "--server", "entry")
	text, _ := json.Marshal(refused)
	if !strings.Contains(string(text), "draining") {
		t.Fatal(refused)
	}
	d.awaitState(running.ID, proto.Succeeded)
	d.awaitState(queued.Tasks["x"].ID, proto.Succeeded)
	d.stop()
	d.serve()
	info, e = d.Info(ctx)
	check(t, e)
	if !info.Draining {
		t.Fatal("lost drain state")
	}
	d.admin("drain", "off")
	info, e = d.Info(ctx)
	check(t, e)
	if info.Draining || info.DrainReason != "" {
		t.Fatal(info)
	}
	_, e = d.SubmitTask(ctx, echoJob(0))
	check(t, e)
}

func TestReloadClusterDuringDrain(t *testing.T) {
	ctx := t.Context()
	entry, first, second := cluster(t)
	entry.admin("drain", "on")
	proxy := api.New(entry.url+"/v1/relays/aa", entry.key, nil)
	_, err := proxy.Info(ctx)
	check(t, err)
	worker, err := os.ReadFile(first.conf)
	check(t, err)
	first.reload(strings.Replace(string(worker), "key='internal'", "key='rotated'", 1))
	eventually(t, func() bool {
		_, err := proxy.Info(ctx)
		var e *api.APIError
		return errors.As(err, &e) && e.StatusCode == 401
	})
	raw, err := os.ReadFile(entry.conf)
	check(t, err)
	next := strings.Replace(string(raw), "gateway_key=\"internal\"", "gateway_key=\"rotated\"", 1)
	next = strings.Replace(next, "name=\"bb\"", "name=\"renamed\"", 1)
	entry.reload(next)
	eventually(t, func() bool {
		info, err := entry.Info(ctx)
		return err == nil && info.Draining && len(info.Relays) == 2 && info.Relays[1].Name == "renamed"
	})
	_, err = proxy.Info(ctx)
	check(t, err)
	// Direct reads must see the new balance via polling, without a proxy grant.
	entry.credit("17")
	for _, d := range []*daemon{first, second} {
		eventually(t, func() bool {
			u, err := d.Usage(ctx, proto.UsageRequest{})
			return err == nil && u.Budget != nil && u.Budget.Balance == 17
		})
	}
}

func TestReloadSwappedRelayTargets(t *testing.T) {
	ctx := t.Context()
	entry, first, second := cluster(t)
	raw, err := os.ReadFile(entry.conf)
	check(t, err)
	entry.reload(strings.NewReplacer(first.url, second.url, second.url, first.url).Replace(string(raw)))
	aa := api.New(entry.url+"/v1/relays/aa", entry.key, nil)
	want, err := second.Info(ctx)
	check(t, err)
	eventually(t, func() bool {
		v, e := aa.Info(ctx)
		return e == nil && v.InstanceID == want.InstanceID
	})
	// Only a successful fresh poll can deliver this balance to both workers.
	entry.credit("23")
	for _, worker := range []*daemon{first, second} {
		eventually(t, func() bool {
			u, e := worker.Usage(ctx, proto.UsageRequest{})
			return e == nil && u.Budget != nil && u.Budget.CanSubmit && u.Budget.Balance == 23
		})
	}
}
