package janitor

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/many-question/seancer/internal/server/config"
	"github.com/many-question/seancer/internal/server/scheduler"
	"github.com/many-question/seancer/internal/server/storage"
	"github.com/many-question/seancer/internal/server/store"
)

func TestEventBatchesAndQuoteGrace(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "db"), 1024, 0)
	must(err)
	defer db.Close()
	f := storage.New(db, root, 1024)
	must(f.Identity())
	uid, err := db.CreateUser(ctx, "alice", nil, f.Prepare)
	must(err)
	c := config.Defaults()
	c.Retention.MaxEvents = 3
	j := New(c, db, f, scheduler.New(c, db, f, nil, nil))
	now := store.Now()
	must(j.exec(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<520)
 INSERT INTO task_events(user_id,seq,time,type,data_json) SELECT ?,i,?,'x.tick','{}' FROM n`, uid, store.Stamp(now)))
	must(j.exec(ctx, "UPDATE users SET event_last_seq=520"))
	for _, id := range []string{"expired", "grace"} {
		expiry := now.Add(-time.Hour)
		if id == "grace" {
			expiry = now.Add(-30 * time.Minute)
		}
		must(j.exec(ctx, `INSERT INTO quotes(quote_id,user_id,kind,mode,cpu,memory_mb,max_runtime_s,max_tasks,price_unit,compute_per_min,created_at,expires_at)
 VALUES(?,?,'echo','batch',1,1,1,1,'CNY',0,?,?)`, id, uid, store.Stamp(now.Add(-2*time.Hour)), store.Stamp(expiry)))
	}
	for range 2 {
		must(j.RunOnce(ctx))
		var first, minSeq, count int
		var quote string
		must(db.ReadDB().QueryRow(`SELECT min(seq),event_min_seq,count(*),(SELECT group_concat(quote_id) FROM quotes)
 FROM task_events JOIN users USING(user_id)`).Scan(&first, &minSeq, &count, &quote))
		if first != 518 || minSeq != 518 || count != 3 || quote != "grace" {
			t.Fatal(first, minSeq, count, quote)
		}
	}
}
