package scheduler

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func TestCreditFences(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, filepath.Join(dir, "db.sqlite"), 1<<20, 0)
	must(err)
	defer db.Close()
	files := storage.New(db, dir, 1<<20)
	must(files.Identity())
	reg, err := kinds.New("basic", nil)
	must(err)
	c := config.Defaults()
	c.Budget = config.Budget{Cap: 10, RefillAmount: 1, RefillPeriodS: 3600}
	a := New(c, db, files, reg, nil)
	uid, err := db.CreateUser(ctx, "alice", nil, files.Prepare)
	must(err)
	task, err := a.Submit(ctx, uid, []byte(`{"kind":"echo","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":10}}`))
	must(err)
	q, err := a.Quote(ctx, uid, []byte(`{"kind":"echo","mode":"call","resources":{"cpu":1,"memory_mb":128,"max_runtime_s":10}}`))
	must(err)
	must(db.WriteTx(ctx, func(tx *sql.Tx) error {
		req := proto.TaskRequest{Mode: proto.Call, Kind: q.Kind, KindVersion: q.KindVersion, Resources: q.Resources, Quote: q.ID}
		a.c.Price.Unit = "changed"
		_, e := a.consume(tx, uid, req, 1, time.Now(), 1)
		a.c.Price.Unit = c.Price.Unit
		var bad *Rejection
		if !errors.As(e, &bad) || bad.Code != proto.QuoteInvalid {
			t.Fatal("old currency consumed", e)
		}
		return nil
	}))
	_, id, err := a.next("")
	must(err)
	if id != task.ID || a.Ledger.Snapshot().ReservedTasks != 1 {
		t.Fatal(id)
	}
	// Exhaust credit after next's snapshot and after the immediate request's precheck.
	must(db.AdjustCredit(ctx, "alice", "set", 0))
	a.dispatch(uid, id)
	v, err := a.read(ctx, uid, id)
	must(err)
	if v.State != proto.Queued || v.Version != 1 || a.Ledger.Snapshot().ReservedTasks != 0 {
		t.Fatal(v)
	}
	_, id, err = a.next("")
	must(err)
	if id != "" {
		t.Fatal("debt did not block next")
	}
	id, err = idgen.Task()
	must(err)
	_, err = a.admit(ctx, uid, id, "test", proto.TaskRequest{RequestID: "debt", Mode: proto.Call, Kind: q.Kind, KindVersion: q.KindVersion, Resources: q.Resources, Quote: q.ID})
	var rejection *Rejection
	if !errors.As(err, &rejection) || rejection.Code != proto.Busy || a.Ledger.Snapshot().ReservedTasks != 0 {
		t.Fatal(err)
	}
	var used, records, tasks int
	must(db.ReadDB().QueryRow(`SELECT used_tasks,(SELECT count(*) FROM idempotency_records WHERE request_id='debt'),(SELECT count(*) FROM tasks) FROM quotes WHERE quote_id=?`, q.ID).Scan(&used, &records, &tasks))
	if used != 0 || records != 0 || tasks != 1 {
		t.Fatal(used, records, tasks)
	}
}
