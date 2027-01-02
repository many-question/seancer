package e2e

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/client/api"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/store"
)

func walletDaemon(t *testing.T, bin string) (*daemon, func(...string) string) {
	d := start(t, bin, 2)
	d.stop()
	f, err := os.OpenFile(d.conf, os.O_APPEND|os.O_WRONLY, 0)
	check(t, err)
	_, err = f.WriteString(`
[budget]
cap=10.0
refill_amount=5.0
refill_period_s=3600
`)
	check(t, err)
	check(t, f.Close())
	d.serve()
	return d, func(args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"admin", "--config", d.conf, "user"}, args...)...)
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("admin %v: %v %s", args, e, b)
		}
		return string(b)
	}
}

func TestBudgetChain(t *testing.T) {
	bin := binary(t, "seancerd")
	for _, mode := range []string{"credit", "period"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d, admin := walletDaemon(t, bin)
			usage, e := d.Usage(ctx, proto.UsageRequest{})
			check(t, e)
			raw, e := json.Marshal(usage.Budget)
			check(t, e)
			if usage.Budget == nil || strings.Contains(string(raw), "wallet_id") || strings.Contains(string(raw), "shared") {
				t.Fatal(string(raw))
			}
			admin("limits", "alice", "--cpu", "1", "--memory-mb", "default")
			admin("credit", "alice", "set", "0.001")
			small := proto.TaskRequest{Kind: "echo", Mode: proto.Batch, Resources: proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 30}}
			singleReq := small
			singleReq.RequestID = "single-ok"
			singleTask, err := d.SubmitTask(ctx, singleReq)
			check(t, err)
			if v, e := d.GetTask(ctx, proto.GetTaskRequest{ID: singleTask.ID, WaitS: 5}); e != nil || v.State != proto.Succeeded {
				t.Fatal(v, e)
			}
			admin("credit", "alice", "set", "0.001")
			a, b, c := small, small, small
			a.Params = json.RawMessage(`{"sleep_s":1}`)
			b.After = []string{"@a"}
			c.After = []string{"@b"}
			req := proto.BatchTaskRequest{RequestID: "chain", Tasks: map[string]proto.TaskRequest{"a": a, "b": b, "c": c}}
			batch, err := d.SubmitBatch(ctx, req)
			check(t, err)
			get := func(name string, wait int64) proto.Task {
				task, e := d.GetTask(ctx, proto.GetTaskRequest{ID: batch.Tasks[name].ID, WaitS: wait})
				check(t, e)
				return task
			}
			if v := get("a", 5); v.State != proto.Succeeded {
				t.Fatal(v)
			}
			if v := get("b", 0); v.State != proto.Queued || v.Version != 1 || v.Message == nil || !strings.Contains(*v.Message, "credit") {
				t.Fatal(v)
			}
			if v := get("c", 0); v.State != proto.Queued || v.Message == nil || strings.Contains(*v.Message, "credit") {
				t.Fatal(v)
			}
			replay, e := d.SubmitBatch(ctx, req)
			check(t, e)
			if replay.Tasks["a"].ID != batch.Tasks["a"].ID {
				t.Fatal("replay changed tasks")
			}
			singleReplay, e := d.SubmitTask(ctx, singleReq)
			check(t, e)
			if singleReplay.ID != singleTask.ID {
				t.Fatal("single replay changed task")
			}
			busy := func(e error) {
				t.Helper()
				if e == nil || !strings.Contains(e.Error(), "503") || !strings.Contains(e.Error(), "next refill") {
					t.Fatal(e)
				}
			}
			_, e = d.Quote(ctx, proto.QuoteRequest{TaskRequest: small})
			busy(e)
			_, e = d.SubmitTask(ctx, small)
			busy(e)
			req.RequestID = "refused"
			_, e = d.SubmitBatch(ctx, req)
			busy(e)
			if d.count() != 4 {
				t.Fatal("tasks created during debt")
			}
			other := api.New(d.url, d.other, nil)
			q, e := other.Quote(ctx, proto.QuoteRequest{TaskRequest: small})
			check(t, e)
			if !q.StartNow {
				t.Fatal("debt blocked bob")
			}
			var detail struct {
				Budget    proto.BudgetUsage
				Effective store.UserLimits
			}
			check(t, json.Unmarshal([]byte(admin("show", "alice")), &detail))
			if detail.Budget.Balance >= 0 || detail.Effective.CPU != 1 {
				t.Fatal(detail)
			}
			if mode == "credit" {
				admin("credit", "alice", "add", "20")
			} else {
				admin("budget", "alice", "--period-s", "4", "--refill-amount", "2", "--cap", "default")
			}
			if v := get("c", 9); v.State != proto.Succeeded {
				t.Fatal(v)
			}
			if v := get("b", 0); v.State != proto.Succeeded {
				t.Fatal(v)
			}
			u, e := d.Usage(ctx, proto.UsageRequest{})
			check(t, e)
			if !u.Budget.CanSubmit || mode == "credit" && u.Budget.Balance <= 10 {
				t.Fatal(u.Budget)
			}
		})
	}
}

func TestCreditRecovery(t *testing.T) {
	ctx := t.Context()
	d, admin := walletDaemon(t, binary(t, "seancerd"))
	task, err := d.SubmitTask(ctx, proto.TaskRequest{Kind: "echo", Mode: proto.Batch, Resources: proto.Resources{CPU: 1, MemoryMB: 128, MaxRuntimeS: 60}, Params: json.RawMessage(`{"sleep_s":30}`)})
	check(t, err)
	v, err := d.GetTask(ctx, proto.GetTaskRequest{ID: task.ID, Until: "started", WaitS: 4})
	check(t, err)
	if v.State != proto.Running {
		t.Fatal(v)
	}
	time.Sleep(150 * time.Millisecond)
	admin("credit", "alice", "set", "3")
	u, err := d.Usage(ctx, proto.UsageRequest{})
	check(t, err)
	if u.Budget.RunningCost <= 0 || math.Abs(u.Budget.Balance-3) > 0.1 || u.Budget.PostedBalance <= 3 {
		t.Fatal(u.Budget)
	}
	db, err := store.Open(ctx, d.db, 1<<20, 0)
	check(t, err)
	defer db.Close()
	check(t, db.Tick(ctx, false))
	check(t, d.cmd.Process.Kill())
	d.cmd.Wait()
	d.cmd = nil
	killShim(t, db.ReadDB(), task.ID)
	var posted float64
	check(t, db.ReadDB().QueryRow("SELECT credit_balance FROM users WHERE username='alice'").Scan(&posted))
	if posted != u.Budget.PostedBalance {
		t.Fatal("heartbeat charged wallet")
	}
	for range 2 {
		d.serve()
		v, err = d.GetTask(ctx, proto.GetTaskRequest{ID: task.ID})
		check(t, err)
		u, err = d.Usage(ctx, proto.UsageRequest{})
		check(t, err)
		if v.State != proto.Failed || v.Usage.Cost <= 0 || math.Abs(u.Budget.Balance+v.Usage.Cost-posted) > 1e-6 || u.Budget.RunningCost != 0 {
			t.Fatal(v.State, v.Usage.Cost, u.Budget)
		}
		d.stop()
	}
}
