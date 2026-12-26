// Package sqliteutil owns the SQLite connection policy shared by both binaries.
package sqliteutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"

	"modernc.org/sqlite"
)

type Pool struct {
	writer *sql.DB
	reader *sql.DB
}

// Open initializes WAL before opening the read-only pool.
func Open(ctx context.Context, path string) (*Pool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	name := filepath.ToSlash(abs)
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	} // Windows drive letter
	u := url.URL{Scheme: "file", Path: name}
	writer, err := openDB(ctx, u, false)
	if err != nil {
		return nil, fmt.Errorf("open writer: %w", err)
	}
	reader, err := openDB(ctx, u, true)
	if err != nil {
		writer.Close()
		return nil, fmt.Errorf("open readers: %w", err)
	}
	return &Pool{writer: writer, reader: reader}, nil
}

func openDB(ctx context.Context, u url.URL, readOnly bool) (*sql.DB, error) {
	q := url.Values{}
	for _, setting := range []string{"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(ON)"} {
		q.Add("_pragma", setting)
	}
	limit := 1
	if readOnly {
		q.Set("mode", "ro")
		q.Set("_query_only", "ON")
		limit = max(2, runtime.GOMAXPROCS(0))
	} else {
		// Applied by the driver on BeginTx, so database/sql owns the transaction.
		q.Set("_txlock", "immediate")
	}
	u.RawQuery = q.Encode()
	base, err := sqlite.NewConnector(u.String())
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(checkedConnector{base, readOnly})
	db.SetMaxOpenConns(limit)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Connect runs for every physical connection, including replacements.
// Verify the driver's DSN settings before database/sql can lend it out.
type checkedConnector struct {
	driver.Connector
	readOnly bool
}

func (c checkedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	queryOnly := int64(0)
	if c.readOnly {
		queryOnly = 1
	}
	for _, check := range []struct {
		name string
		want driver.Value
	}{
		{"journal_mode", "wal"}, {"synchronous", int64(2)}, {"foreign_keys", int64(1)}, {"busy_timeout", int64(5000)}, {"query_only", queryOnly},
	} {
		if err := verify(ctx, conn.(driver.QueryerContext), check.name, check.want); err != nil {
			conn.Close()
			return nil, fmt.Errorf("PRAGMA %s: %w", check.name, err)
		}
	}
	return conn, nil
}

func verify(ctx context.Context, q driver.QueryerContext, name string, want driver.Value) error {
	rows, err := q.QueryContext(ctx, "PRAGMA "+name, nil)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		return err
	}
	if values[0] != want {
		return fmt.Errorf("got %v, expected %v", values[0], want)
	}
	return nil
}

func (p *Pool) ReadDB() *sql.DB { return p.reader }
func (p *Pool) Close() error    { return errors.Join(p.reader.Close(), p.writer.Close()) }
