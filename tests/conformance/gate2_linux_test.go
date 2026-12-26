package conformance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/backend"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/store"
)

func TestLocalCapacity(t *testing.T) {
	h := local(t)
	raw := strings.Replace(body(""), `"cpu":1`, `"cpu":3`, 1)
	for _, path := range []string{"quotes", "tasks"} {
		h.post(path, raw, 422)
	}
	h.batchError(`{"tasks":{"x":`+raw+`}}`, 422, "x")
	h.number("SELECT count(*) FROM quotes", 0)
	if v := h.wait(h.task("").ID); v.State != proto.Succeeded {
		t.Fatal(v)
	}
}

func TestOriginalBodyAcrossEndpoints(t *testing.T) {
	h := local(t)
	single := body(`"request_id":"single"`)
	batch := `{"request_id":"batch","tasks":{"x":` + body("") + `}}`
	v := h.task(`"request_id":"single"`)
	w := h.batch(batch)["x"]
	for _, tc := range []struct{ path, raw, id string }{{"tasks/batch", single, v.ID}, {"tasks", batch, w.ID}} {
		h.wait(tc.id)
		for _, reason := range []proto.ConflictReason{proto.IdempotencyPayloadMismatch, proto.IdempotencyDeleted} {
			var e proto.ErrorResponse
			must(t, json.Unmarshal(h.post(tc.path, tc.raw, 409), &e))
			if e.Error.Reason != reason {
				t.Fatal(e)
			}
			if reason == proto.IdempotencyPayloadMismatch {
				h.check("DELETE", "tasks/"+tc.id, 200, nil)
			}
		}
	}
	h.post("tasks", body(`"unknown":1`), 400)
}

func TestTimeoutWithoutRegistration(t *testing.T) {
	h := local(t)
	var v proto.Task
	raw := strings.Replace(body(`"params":{"sleep_s":12}`), `"max_runtime_s":60`, `"max_runtime_s":1`, 1)
	must(t, json.Unmarshal(h.post("tasks", raw, 201), &v))
	h.started(v)
	var dispatch string
	must(t, h.db.ReadDB().QueryRow("SELECT dispatch_id FROM tasks").Scan(&dispatch))
	must(t, os.Remove(filepath.Join(h.root, "_internal/runs", dispatch+".json")))
	if v = h.wait(v.ID); v.State != proto.Failed || v.Result.Error.Code != proto.LimitExceeded || v.Usage.RunS > 3 {
		t.Fatal(v)
	}
	h.number("SELECT count(*) FROM compute_ledger WHERE run_s>0 AND run_s<4", 1)
}

func TestBatchPublicationReplayAndWake(t *testing.T) {
	h := local(t)
	h.write(`CREATE TRIGGER block_delete BEFORE DELETE ON pending_fs_ops BEGIN SELECT RAISE(ABORT,'publication'); END`)
	h.post("tasks/batch", `{"tasks":{"x":`+body("")+`}}`, 500)
	var id, batch string
	must(t, h.db.ReadDB().QueryRow("SELECT task_id,json_extract(payload_json,'$.batch') FROM tasks,pending_fs_ops WHERE state='queued' AND dispatch_state='none'").Scan(&id, &batch))
	// Also simulate an older daemon removing the empty parent before replay.
	must(t, os.Remove(filepath.Join(h.root, "_internal/tmp/pin_"+batch)))
	h.write("DROP TRIGGER block_delete")
	must(t, h.files.Recover(t.Context()))
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
	if v := h.wait(id); v.State != proto.Succeeded {
		t.Fatal(v)
	}
}

func TestMissingWorkspaceCleanup(t *testing.T) {
	for _, action := range []string{"delete", "purge", "janitor"} {
		t.Run(action, func(t *testing.T) {
			h := setup(t, nil)
			blocker := filepath.Join(h.root, "home/echo")
			must(t, os.WriteFile(blocker, nil, 0600))
			var v proto.Task
			if action == "purge" {
				v = h.task(`"mode":"service","request_id":"missing"`)
			} else {
				v = h.call(`"request_id":"missing"`)
			}
			if v.State != proto.Failed {
				t.Fatal(v)
			}
			must(t, os.Remove(blocker))
			switch action {
			case "delete":
				h.check("DELETE", "tasks/"+v.ID, 200, nil)
			case "purge":
				if p := h.purge(`{"cancel":false,"delete":["tasks"]}`); p.DeletedTasks != 1 {
					t.Fatal(p)
				}
			case "janitor":
				h.write("UPDATE tasks SET ended_at=?", store.Stamp(store.Now().Add(-48*time.Hour)))
				must(t, h.cleaner(config.Defaults()).RunOnce(t.Context()))
				h.number("SELECT count(*) FROM tasks", 0)
			}
			h.number("SELECT count(*) FROM idempotency_records WHERE is_deleted=1", 1)
			h.number("SELECT count(*) FROM pending_fs_ops", 0)
			h.check("GET", "tasks/"+v.ID, 404, nil)
		})
	}
}

type observedStop struct {
	*backend.LocalBackend
	stopped chan time.Time
}

func (b observedStop) Cancel(h backend.Handle, c backend.Condition) backend.Stop {
	s := b.LocalBackend.Cancel(h, c)
	b.stopped <- time.Now()
	return s
}

func TestCancelExcludesNamespaceWait(t *testing.T) {
	b := observedStop{&backend.LocalBackend{}, make(chan time.Time, 1)}
	h := newHarness(t, nil, b)
	v := h.started(h.task(`"params":{"sleep_s":20}`))
	lock, err := h.files.PrepareTerminal(t.Context(), h.uid, "", false)
	must(t, err)
	done := make(chan int, 1)
	go func() { code, _, _ := request(h.url, h.key, "POST", "tasks/"+v.ID+"/cancel", "", ""); done <- code }()
	var stop time.Time
	select {
	case stop = <-b.stopped:
	case <-time.After(3 * time.Second):
		lock.Close()
		t.Fatal("cancel blocked")
	}
	time.Sleep(250 * time.Millisecond)
	lock.Close()
	if code := <-done; code != 200 {
		t.Fatal(code)
	}
	var stamp string
	must(t, h.db.ReadDB().QueryRow("SELECT seg_end_at FROM compute_ledger JOIN tasks USING(task_id) WHERE state='canceled' AND run_s=acc_run_s AND tasks.cost=compute_ledger.cost").Scan(&stamp))
	end, err := time.Parse(time.RFC3339Nano, stamp)
	must(t, err)
	if end.Sub(stop) > 100*time.Millisecond {
		t.Fatal(stop, end)
	}
}

func (h *harness) waitWorkerExit() {
	t := h.t
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var ref string
		err := h.db.ReadDB().QueryRow("SELECT backend_ref FROM tasks WHERE dispatch_state='dispatched'").Scan(&ref)
		if err == nil {
			if _, err = os.Stat("/proc/" + strings.Split(ref, ":")[0]); os.IsNotExist(err) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCallSettlementRetry(t *testing.T) {
	h := local(t)
	h.write(`CREATE TRIGGER fail_finish BEFORE UPDATE OF state ON tasks WHEN NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'retry'); END`)
	raw := body(`"mode":"call","request_id":"retry"`)
	done := make(chan int, 2)
	submit := func() { code, _, _ := request(h.url, h.key, "POST", "tasks", raw, ""); done <- code }
	go submit()
	h.waitWorkerExit()
	go submit()
	time.Sleep(180 * time.Millisecond)
	h.number("SELECT count(*) FROM tasks WHERE state='running'", 1)
	full := strings.Replace(body(`"mode":"call"`), `"cpu":1`, `"cpu":2`, 1)
	var q proto.Quote
	must(t, json.Unmarshal(h.post("quotes", full, 201), &q))
	cutoff := store.Stamp(store.Now())
	h.write("DROP TRIGGER fail_finish")
	if q.StartNow {
		t.Error("released capacity before settlement")
	}
	for range 2 {
		select {
		case code := <-done:
			if code != 200 {
				t.Fatal(code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("call replay hung")
		}
	}
	h.number("SELECT count(*) FROM tasks WHERE state='succeeded' AND version=2", 1)
	h.number("SELECT count(*) FROM compute_ledger WHERE seg_end_at < '"+cutoff+"'", 1)
	h.post("tasks", full, 200)
}

func TestCancelDuringSettlementRetry(t *testing.T) {
	b := observedStop{&backend.LocalBackend{}, make(chan time.Time, 1)}
	h := newHarness(t, nil, b)
	h.write(`CREATE TRIGGER fail_finish BEFORE UPDATE OF state ON tasks WHEN NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'retry'); END`)
	v := h.task(`"params":{"sleep_s":0.1}`)
	h.waitWorkerExit()
	time.Sleep(200 * time.Millisecond)
	cutoff := store.Stamp(store.Now())
	time.Sleep(300 * time.Millisecond)
	h.number("SELECT count(*) FROM tasks WHERE state='running'", 1)
	h.write("DROP TRIGGER fail_finish")
	h.check("POST", "tasks/"+v.ID+"/cancel?if_version=2", 200, &v)
	if v.State != proto.Succeeded || len(b.stopped) != 0 {
		t.Fatal(v)
	}
	h.number("SELECT count(*) FROM compute_ledger JOIN tasks USING(task_id) WHERE run_s=acc_run_s AND seg_end_at < '"+cutoff+"'", 1)
}

func TestQuotaGrowthAfterRetainedExcess(t *testing.T) {
	h := local(t)
	h.write("UPDATE users SET quota_bytes=100")
	long := h.started(h.task(`"params":{"sleep_s":20}`))
	short := h.wait(h.task(`"params":{"write_bytes":79}`).ID)
	if short.State != proto.Failed || short.Result.Error.Code != proto.LimitExceeded {
		t.Fatal(short)
	}
	h.number("SELECT count(*) FROM tasks WHERE state='failed' AND visible_output_bytes=110", 1)
	must(t, os.WriteFile(filepath.Join(h.root, "home", long.Dir, "live"), make([]byte, 137), 0600))
	if v := h.wait(long.ID); v.State != proto.Failed || v.Result.Error.Code != proto.LimitExceeded {
		t.Fatal(v)
	}
}

func TestQueuedOnlyPublicationReplay(t *testing.T) {
	h := local(t)
	_, err := h.db.CreateUser(t.Context(), "bob", nil, h.files.Prepare)
	must(t, err)
	bob, err := h.db.CreateKey(t.Context(), "bob", "")
	must(t, err)
	alice := h.key
	h.key = bob
	var blocker proto.Task
	raw := strings.Replace(body(`"params":{"sleep_s":20}`), `"cpu":1`, `"cpu":2`, 1)
	must(t, json.Unmarshal(h.post("tasks", raw, 201), &blocker))
	h.started(blocker)
	h.key = alice
	first := h.task("")
	h.write(`CREATE TRIGGER block_delete BEFORE DELETE ON pending_fs_ops BEGIN SELECT RAISE(ABORT,'publication'); END`)
	h.post("tasks/batch", `{"tasks":{"x":`+body("")+`}}`, 500)
	var second string
	must(t, h.db.ReadDB().QueryRow("SELECT task_id FROM tasks WHERE state='queued' AND task_id!=?", first.ID).Scan(&second))
	h.number("SELECT count(*) FROM tasks WHERE state='queued'", 2)
	h.number("SELECT count(*) FROM pending_fs_ops", 1)
	h.write("DROP TRIGGER block_delete")
	h.key = bob
	h.check("POST", "tasks/"+blocker.ID+"/cancel", 200, nil)
	h.key = alice
	for _, id := range []string{first.ID, second} {
		if v := h.wait(id); v.State != proto.Succeeded {
			t.Fatal(v)
		}
	}
	h.number("SELECT count(*) FROM pending_fs_ops", 0)
}
