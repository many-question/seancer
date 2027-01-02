package e2e

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

func cluster(t *testing.T) (entry, first, second *daemon) {
	t.Helper()
	bin := binary(t, "seancerd")
	configure := func(d *daemon, price, extra string) {
		d.stop()
		raw, e := os.ReadFile(d.conf)
		check(t, e)
		conf := strings.Replace(string(raw), "[server]", "[server]\ncluster_wallet=true", 1)
		conf = strings.Replace(conf, "cpu_per_core_min=2.0", "cpu_per_core_min="+price, 1)
		check(t, os.WriteFile(d.conf, []byte(conf+extra), 0600))
		d.serve()
	}
	first, second = start(t, bin, 2), start(t, bin, 2)
	const worker = "\n[gateway]\nenabled=true\nkey='internal'\n"
	configure(first, "60.0", worker)
	configure(second, "0.0", worker)
	firstBusy, err := first.SubmitTask(t.Context(), echoJob(0))
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatal(firstBusy, err)
	}
	entry = start(t, bin, 2)
	configure(entry, "60.0", fmt.Sprintf(`
[budget]
cap=100.0
refill_amount=5.0
refill_period_s=86400
refill_anchor="2026-01-01T00:00:00+08:00"
[[relays]]
name="aa"
url=%q
gateway_key="internal"
[[relays]]
name="bb"
url=%q
gateway_key="internal"
`, first.url, second.url))
	for _, w := range []*daemon{first, second} {
		eventually(t, func() bool {
			u, e := w.Usage(t.Context(), proto.UsageRequest{})
			return e == nil && u.Budget != nil && u.Budget.CanSubmit
		})
	}
	return
}

func echoJob(seconds float64) proto.TaskRequest {
	return proto.TaskRequest{Kind: "echo", Mode: proto.Batch, Resources: proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 60}, Params: json.RawMessage(fmt.Sprintf(`{"sleep_s":%g}`, seconds))}
}
func (d *daemon) userCommand(args ...string) string {
	d.t.Helper()
	out, err := exec.Command(d.bin, append([]string{"admin", "--config", d.conf, "user"}, args...)...).CombinedOutput()
	if err != nil {
		d.t.Fatalf("admin %v: %s", args, out)
	}
	return string(out)
}
func (d *daemon) credit(amount string) { d.userCommand("credit", "alice", "set", amount) }

func TestClusterRelay(t *testing.T) {
	ctx := t.Context()
	entry, aa, bb := cluster(t)
	proxy := api.New(entry.url+"/v1/relays/aa", entry.key, nil)
	info, e := entry.Info(ctx)
	check(t, e)
	for _, client := range []*api.Client{entry.Client, aa.Client, bb.Client, proxy} {
		u, err := client.Usage(ctx, proto.UsageRequest{})
		check(t, err)
		if u.Budget == nil || !u.Budget.Shared || u.Budget.WalletID != info.InstanceID {
			t.Fatal(u.Budget)
		}
	}
	dir := t.TempDir()
	cli := client{t, binary(t, "seancer"), dir, filepath.Join(dir, "client.toml")}
	cli.write(server("gw", entry.url, entry.key))
	reported := cli.run(0, "usage")
	wallets := reported["shared_wallets"].(obj)
	w := wallets[info.InstanceID].(obj)
	if len(wallets) != 1 || len(reported["servers"].(obj)) != 3 || fmt.Sprint(w["servers"]) != "[aa bb gw]" || w["budget"].(obj)["wallet_id"] != info.InstanceID {
		t.Fatal(reported)
	}
	single := echoJob(0)
	single.RequestID = "single"
	call := echoJob(0)
	call.RequestID, call.Mode = "call", proto.Call
	batch := proto.BatchTaskRequest{RequestID: "batch", Tasks: map[string]proto.TaskRequest{"x": echoJob(0)}}
	submit := func() string {
		x, e := proxy.SubmitTask(ctx, single)
		check(t, e)
		y, e := proxy.SubmitTask(ctx, call)
		check(t, e)
		z, e := proxy.SubmitBatch(ctx, batch)
		check(t, e)
		return x.ID + y.ID + z.Tasks["x"].ID
	}
	original := submit()
	eventually(t, func() bool {
		u, e := aa.Usage(ctx, proto.UsageRequest{})
		return e == nil && u.Tasks.Running+u.Tasks.Queued == 0
	})
	entry.credit("0")
	_, e = proxy.SubmitTask(ctx, echoJob(0))
	if e == nil || !strings.Contains(e.Error(), "503") {
		t.Fatal("new task after set 0", e)
	}
	if submit() != original || aa.count() != 3 {
		t.Fatal("replay created a new task")
	}
	single.Params = json.RawMessage(`{"sleep_s":1}`)
	_, e = proxy.SubmitTask(ctx, single)
	if e == nil || !strings.Contains(e.Error(), "409") {
		t.Fatal(e)
	}
	future := time.Now().Add(time.Hour)
	u, e := proxy.Usage(ctx, proto.UsageRequest{Since: &future})
	check(t, e)
	local, e := entry.Usage(ctx, proto.UsageRequest{})
	check(t, e)
	if u.Budget == nil || u.Budget.Balance > 0 || u.Budget.Balance != local.Budget.Balance || u.Cost.Compute != 0 {
		t.Fatal(u, local)
	}
	for _, args := range [][]string{{"credit", "alice", "add", "1"}, {"budget", "alice", "--cap", "3"}} {
		out, err := exec.Command(aa.bin, append([]string{"admin", "--config", aa.conf, "user"}, args...)...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "wallet managed by entry gateway") {
			t.Fatal(string(out))
		}
	}
	entry.credit("100")
	service := echoJob(30)
	service.Mode = proto.Service
	running, e := bb.SubmitTask(ctx, service)
	check(t, e)
	db := dbAt(t, bb.db)
	change(t, db, `INSERT INTO task_tokens(token_sha256,task_id,user_id,created_at)
 SELECT ?,task_id,user_id,? FROM tasks WHERE task_id=?`, fmt.Sprintf("%x", sha256.Sum256([]byte("temporary"))), store.Stamp(store.Now()), running.ID)
	token := api.New(bb.url, "temporary", nil)
	_, e = token.Info(ctx)
	check(t, e)
	req, _ := http.NewRequest("POST", bb.url+"/v1/_gateway/sync", nil)
	req.Header.Set("Authorization", "Bearer temporary")
	req.Header.Set("X-Seancer-Gateway-Key", "internal")
	res, e := http.DefaultClient.Do(req)
	check(t, e)
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatal("task token reached sync")
	}
	entry.userCommand("disable", "alice")
	eventually(t, func() bool {
		_, e := bb.Quote(ctx, proto.QuoteRequest{TaskRequest: echoJob(0)})
		return e != nil && strings.Contains(e.Error(), "503")
	})
	_, e = bb.SubmitTask(ctx, echoJob(0))
	if e == nil || !strings.Contains(e.Error(), "503") {
		t.Fatal(e)
	}
	_, e = token.SubmitTask(ctx, echoJob(0))
	if e == nil || !strings.Contains(e.Error(), "503") {
		t.Fatal("disabled task token", e)
	}
	v, e := bb.GetTask(ctx, proto.GetTaskRequest{ID: running.ID})
	check(t, e)
	if v.State != proto.Running {
		t.Fatal("disabled task interrupted")
	}
	_, e = bb.CancelTask(ctx, proto.CancelTaskRequest{ID: running.ID})
	check(t, e)
	_, e = bb.Info(ctx)
	check(t, e)
	entry.userCommand("enable", "alice")
	eventually(t, func() bool { u, e := bb.Usage(ctx, proto.UsageRequest{}); return e == nil && u.Budget.CanSubmit })
}

func TestClusterAfter(t *testing.T) {
	ctx := t.Context()
	entry, aa, bb := cluster(t)
	chain := func(node *api.Client, seconds float64) (string, string) {
		b := echoJob(0)
		b.After = []string{"@a"}
		tasks, e := node.SubmitBatch(ctx, proto.BatchTaskRequest{Tasks: map[string]proto.TaskRequest{"a": echoJob(seconds), "b": b}})
		check(t, e)
		return tasks.Tasks["a"].ID, tasks.Tasks["b"].ID
	}
	verify := func(node *daemon, a, b string) {
		first, e := node.GetTask(ctx, proto.GetTaskRequest{ID: a, WaitS: 9})
		check(t, e)
		next, e := node.GetTask(ctx, proto.GetTaskRequest{ID: b})
		check(t, e)
		if first.State != proto.Succeeded || next.State != proto.Queued || next.Version != 1 || next.Message == nil || !strings.Contains(*next.Message, "waiting for compute credit") {
			t.Fatal(first.State, next)
		}
		entry.credit("100")
		last, e := node.GetTask(ctx, proto.GetTaskRequest{ID: b, WaitS: 5})
		check(t, e)
		if last.State != proto.Succeeded {
			t.Fatal(last)
		}
	}
	entry.credit("0.05")
	a, b := chain(api.New(entry.url+"/v1/relays/aa", entry.key, nil), .25)
	verify(aa, a, b)
	// Only aa is priced. Its running cost must block bb's free successor.
	entry.credit("1")
	a, b = chain(bb.Client, 5)
	running, e := aa.SubmitTask(ctx, echoJob(7))
	check(t, e)
	eventually(t, func() bool {
		u, e := entry.Usage(ctx, proto.UsageRequest{})
		return e == nil && u.Budget.RunningCost > 1
	})
	var show struct{ Budget proto.BudgetUsage }
	check(t, json.Unmarshal([]byte(entry.userCommand("show", "alice")), &show))
	if show.Budget.RunningCost <= 1 || show.Budget.CanSubmit {
		t.Fatal(show)
	}
	entry.credit("0")
	check(t, json.Unmarshal([]byte(entry.userCommand("show", "alice")), &show))
	if show.Budget.Balance > 0 || show.Budget.PostedBalance <= 1 {
		t.Fatal(show)
	}
	verify(bb, a, b)
	done, e := aa.GetTask(ctx, proto.GetTaskRequest{ID: running.ID, WaitS: 5})
	check(t, e)
	if done.State != proto.Succeeded {
		t.Fatal(done)
	}
}

func TestClusterOfflineRecovery(t *testing.T) {
	ctx := t.Context()
	entry, aa, _ := cluster(t)
	entry.stop()
	job, e := aa.SubmitTask(ctx, echoJob(40))
	check(t, e)
	started, e := aa.GetTask(ctx, proto.GetTaskRequest{ID: job.ID, Until: "started", WaitS: 4})
	check(t, e)
	if started.State != proto.Running {
		t.Fatal(started)
	}
	time.Sleep(10500 * time.Millisecond)
	_, e = aa.SubmitTask(ctx, echoJob(0))
	if e == nil || !strings.Contains(e.Error(), "503") {
		t.Fatal("stale gateway", e)
	}
	var show struct {
		Stale []string `json:"stale_relays"`
	}
	check(t, json.Unmarshal([]byte(entry.userCommand("show", "alice")), &show))
	if len(show.Stale) != 2 {
		t.Fatal(show)
	}
	db, e := store.Open(ctx, aa.db, 1<<20, 0)
	check(t, e)
	defer db.Close()
	check(t, db.Tick(ctx, false))
	check(t, aa.cmd.Process.Kill())
	aa.cmd.Wait()
	aa.cmd = nil
	killShim(t, db.ReadDB(), job.ID)
	aa.serve()
	failed, e := aa.GetTask(ctx, proto.GetTaskRequest{ID: job.ID})
	check(t, e)
	if failed.State != proto.Failed || failed.Usage.Cost < 10 {
		t.Fatal(failed)
	}
	entry.serve()
	verify := func() {
		eventually(t, func() bool {
			u, e := entry.Usage(ctx, proto.UsageRequest{})
			return e == nil && math.Abs(u.Budget.Balance+failed.Usage.Cost-100) < 1e-6 && u.Budget.RunningCost == 0
		})
	}
	verify()
	eventually(t, func() bool { _, e := aa.Quote(ctx, proto.QuoteRequest{TaskRequest: echoJob(0)}); return e == nil })
	entry.stop()
	entry.serve()
	verify()
}

func TestClusterOutOfOrder(t *testing.T) {
	ctx := t.Context()
	entry, aa, _ := cluster(t)
	db, e := store.Open(ctx, aa.db, 4096, 0)
	check(t, e)
	defer db.Close()
	sample := func() store.Meter {
		m, e := db.Sample(ctx)
		check(t, e)
		for _, u := range m.Users {
			if u.Username == "alice" {
				return u
			}
		}
		t.Fatal("missing user")
		return store.Meter{}
	}
	long, e := aa.SubmitTask(ctx, echoJob(30))
	check(t, e)
	started, e := aa.GetTask(ctx, proto.GetTaskRequest{ID: long.ID, Until: "started", WaitS: 3})
	check(t, e)
	if started.State != proto.Running {
		t.Fatal(started)
	}
	short, e := aa.SubmitTask(ctx, echoJob(.2))
	check(t, e)
	done, e := aa.GetTask(ctx, proto.GetTaskRequest{ID: short.ID, WaitS: 3})
	check(t, e)
	units := int64(math.Round(done.Usage.Cost * 1e6))
	if m := sample(); units <= 0 || m.Closed != units || m.Running <= 0 {
		t.Fatal(m, units)
	}
	eventually(t, func() bool {
		u, e := entry.Usage(ctx, proto.UsageRequest{})
		return e == nil && u.Budget.RunningCost > 0 && math.Round((100-u.Budget.PostedBalance)*1e6) == float64(units)
	})
	_, e = aa.CancelTask(ctx, proto.CancelTaskRequest{ID: long.ID})
	check(t, e)
	done, e = aa.GetTask(ctx, proto.GetTaskRequest{ID: long.ID, WaitS: 4})
	check(t, e)
	units += int64(math.Round(done.Usage.Cost * 1e6))
	if m := sample(); m.Closed != units || m.Running != 0 {
		t.Fatal(m, units)
	}
	eventually(t, func() bool {
		u, e := entry.Usage(ctx, proto.UsageRequest{})
		return e == nil && u.Budget.RunningCost == 0 && math.Round((100-u.Budget.Balance)*1e6) == float64(units)
	})
}
