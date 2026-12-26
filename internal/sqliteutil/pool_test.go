package sqliteutil

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func testPool(t *testing.T) *Pool {
	t.Helper()
	p, err := Open(t.Context(), filepath.Join(t.TempDir(), "db #1% 测试.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestPhysicalConnections(t *testing.T) {
	p := testPool(t)
	if p.writer.Stats().MaxOpenConnections != 1 {
		t.Fatal("multiple writers")
	}
	for _, db := range []*sql.DB{p.writer, p.ReadDB()} {
		db.SetMaxIdleConns(0) // force fresh physical connections on every iteration
		for range 3 {
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			checkConnection(t, conn, db == p.reader)
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := p.ReadDB().Exec("CREATE TABLE forbidden(x)"); err == nil {
		t.Fatal("reader wrote")
	}
}

func checkConnection(t *testing.T, c *sql.Conn, ro bool) {
	t.Helper()
	for name, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "synchronous": "2", "busy_timeout": "5000", "query_only": map[bool]string{true: "1", false: "0"}[ro]} {
		var got string
		if err := c.QueryRowContext(t.Context(), "PRAGMA "+name).Scan(&got); err != nil || got != want {
			t.Fatalf("%s=%s want %s: %v", name, got, want, err)
		}
	}
}

func TestBeginImmediate(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "lock.db")
	p, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Independent connection, zero busy timeout. No statements have been
	// executed on tx when this probe attempts to take the write reservation.
	probe, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	attempt := func() error {
		tx, err := probe.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		_, err = tx.Exec("CREATE TABLE probe(x)")
		return err
	}
	if err := attempt(); err != nil {
		t.Fatal(err)
	}
	err = p.WriteTx(ctx, func(*sql.Tx) error {
		var busy *sqlite.Error
		if err := attempt(); !errors.As(err, &busy) || busy.Code() != 5 {
			t.Fatalf("expected SQLITE_BUSY, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := attempt(); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackAndCancellation(t *testing.T) {
	p := testPool(t)
	ctx := t.Context()
	sentinel := errors.New("abort")
	err := p.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("CREATE TABLE discarded(x)"); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if _, err := p.ReadDB().Exec("SELECT * FROM discarded"); err == nil {
		t.Fatal("rollback failed")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.WriteTx(canceled, func(*sql.Tx) error { return sentinel }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	err = p.WriteTx(ctx, func(tx *sql.Tx) error {
		waiting, stop := context.WithTimeout(ctx, 40*time.Millisecond)
		defer stop()
		err := p.WriteTx(waiting, func(*sql.Tx) error { return sentinel })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked writer: %v", err)
		}
		_, err = tx.Exec("CREATE TABLE committed(x)")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWALSnapshotAndSerialWriters(t *testing.T) {
	p := testPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	write := func(stmt string) error {
		return p.WriteTx(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, stmt); return err })
	}
	if err := write("CREATE TABLE counter(n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := write("INSERT INTO counter VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	const workers = 8
	err := p.ReadTx(ctx, func(tx *sql.Tx) error {
		var n int
		scan := func() error { return tx.QueryRowContext(ctx, "SELECT n FROM counter").Scan(&n) }
		if err := scan(); err != nil {
			return err
		}
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				if err := write("UPDATE counter SET n=n+1"); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if err := scan(); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("snapshot changed: %d", n)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.ReadDB().QueryRowContext(ctx, "SELECT n FROM counter").Scan(&n); err != nil || n != workers {
		t.Fatal(n, err)
	}
}
