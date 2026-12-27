package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func TestMigrationAndAuth(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(ctx, path, 10, 1)
	must(t, err)
	id := s.InstanceID
	if !regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`).MatchString(id) {
		t.Fatal(id)
	}
	uid, err := s.CreateUser(ctx, "a", nil, nil)
	must(t, err)
	key, err := s.CreateKey(ctx, "a", "test")
	must(t, err)
	must(t, s.Close())
	s, err = Open(ctx, path, 10, 1)
	must(t, err)
	defer s.Close()
	if s.InstanceID != id {
		t.Fatal("identity changed")
	}
	var prefix, hash string
	must(t, s.ReadDB().QueryRow("SELECT key_prefix,key_sha256 FROM api_keys").Scan(&prefix, &hash))
	if len(key) != 64 || prefix != key[:8] || hash != digest(key) {
		t.Fatal("key storage")
	}
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO task_deps VALUES('missing','other',0)")
		return err
	})
	if err == nil {
		t.Fatal("foreign key not enforced")
	}
	check := func(valid bool) {
		u, err := s.Authenticate(ctx, key)
		if valid && (err != nil || u.ID != uid) || !valid && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("auth=%v, err=%v", u, err)
		}
	}
	check(true)
	must(t, s.Disable(ctx, "a", true))
	check(false)
	must(t, s.Disable(ctx, "a", false))
	check(true)
	must(t, s.Revoke(ctx, prefix))
	check(false)
}

func TestLedgerSlices(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), 1<<32, 2)
	must(t, err)
	defer s.Close()
	uid, err := s.CreateUser(ctx, "a", nil, nil)
	must(t, err)
	start := Now().Add(-time.Hour)
	at := func(m int) string { return Stamp(start.Add(time.Duration(m) * time.Minute)) }
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE users SET storage_settled_at=?", at(0)); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO pinned_blobs VALUES('b',?,NULL,1073741824,NULL,0,2)", uid); err != nil {
			return err
		}
		if _, err := s.Settle(tx, uid, start.Add(10*time.Minute)); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM pinned_blobs"); err != nil {
			return err
		}
		for _, m := range []int{0, 20} {
			if _, err := tx.Exec("INSERT INTO compute_ledger VALUES(NULL,'deleted',?,?,?,600,3,30)", uid, at(m), at(m+10)); err != nil {
				return err
			}
		}
		return nil
	}))
	for _, tc := range []struct {
		m                int
		compute, storage float64
	}{{5, 45, 10}, {15, 30, 0}, {25, 15, 0}, {61, 0, 0}} {
		since := start.Add(time.Duration(tc.m) * time.Minute)
		u, err := s.Usage(ctx, uid, &since)
		must(t, err)
		if u.Cost.Compute != tc.compute || u.Cost.Storage != tc.storage {
			t.Fatal(u)
		}
	}
}

func TestStartSettlesPreviousRate(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "db"), 1<<32, 2)
	must(t, err)
	defer s.Close()
	uid, err := s.CreateUser(ctx, "a", nil, nil)
	must(t, err)
	start := Now().Add(-time.Minute)
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE users SET storage_settled_at=?", Stamp(start)); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO pinned_blobs VALUES('b',?,NULL,1073741824,NULL,0,1)", uid)
		return err
	}))
	must(t, s.Start(ctx, 3))
	// A zero-length interval correctly produces no ledger row on coarse clocks.
	for settled := Now(); !Now().After(settled); {
		time.Sleep(time.Millisecond)
	}
	must(t, s.Tick(ctx, true))
	rows, err := s.ReadDB().Query("SELECT used_bytes,rate_per_gb_min,cost FROM storage_ledger ORDER BY segment_id")
	must(t, err)
	defer rows.Close()
	for _, want := range []float64{2, 3} {
		if !rows.Next() {
			t.Fatal("missing segment", rows.Err())
		}
		var used int64
		var rate, cost float64
		must(t, rows.Scan(&used, &rate, &cost))
		if used != 1<<30 || rate != want || want == 2 && cost < 2 {
			t.Fatal(used, rate, cost)
		}
	}
}

func TestLegacyUserLimits(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := Open(ctx, path, 4096, 0)
	must(t, err)
	uid, err := db.CreateUser(ctx, "alice", nil, nil)
	must(t, err)
	key, err := db.CreateKey(ctx, "alice", "")
	must(t, err)
	must(t, db.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("ALTER TABLE users DROP COLUMN max_cpu;ALTER TABLE users DROP COLUMN max_memory_mb;ALTER TABLE users DROP COLUMN credit_balance;ALTER TABLE users DROP COLUMN credit_settled_at;ALTER TABLE users DROP COLUMN credit_cap;ALTER TABLE users DROP COLUMN credit_refill_amount;ALTER TABLE users DROP COLUMN credit_refill_period_s")
		return err
	}))
	db.Close()
	db, err = Open(ctx, path, 4096, 0)
	must(t, err)
	defer db.Close()
	u, err := db.Authenticate(ctx, key)
	must(t, err)
	var balance *float64
	must(t, db.ReadDB().QueryRow("SELECT credit_balance FROM users WHERE user_id=?", uid).Scan(&balance))
	if balance != nil {
		t.Fatal(balance)
	}
	if u.ID != uid {
		t.Fatal(u)
	}
	check := func(cpu, mem int64) {
		got, err := db.UserLimits(ctx, uid, UserLimits{4, 512})
		must(t, err)
		if got != (UserLimits{cpu, mem}) {
			t.Fatal(got)
		}
	}
	check(4, 512)
	must(t, db.UpdateLimits(ctx, "alice", map[string]*int64{"cpu": new(int64(0)), "memory-mb": new(int64(128))}))
	check(0, 128)
	must(t, db.UpdateLimits(ctx, "alice", map[string]*int64{"cpu": nil}))
	check(4, 128)
}
