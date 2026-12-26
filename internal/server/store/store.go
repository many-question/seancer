package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/many-question/seancer/internal/sqliteutil"
)

//go:embed schema.sql
var schema string

type Store struct {
	*sqliteutil.Pool
	InstanceID   string
	DefaultQuota int64
}

const layout = "2006-01-02T15:04:05.000000Z"

func Stamp(t time.Time) string { return t.UTC().Format(layout) }
func Now() time.Time           { return time.Now().UTC().Truncate(time.Microsecond) }

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Open also serves offline admin commands. Never reset a live server's
// heartbeat, price or task tokens from the management process.
func Open(ctx context.Context, path string, quota int64, price float64) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	p, err := sqliteutil.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	s := &Store{Pool: p, DefaultQuota: quota}
	err = p.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		now := Stamp(Now())
		if _, err := tx.Exec(`INSERT INTO server_meta VALUES ('instance_id',?),('schema_version','1'),
 ('last_heartbeat_at',?),('storage_price_per_gb_min',?),('storage_price_updated_at',?)
 ON CONFLICT(meta_key) DO NOTHING`, uuid(), now, strconv.FormatFloat(price, 'g', -1, 64), now); err != nil {
			return err
		}
		var version string
		if err := tx.QueryRow("SELECT meta_value FROM server_meta WHERE meta_key='schema_version'").Scan(&version); err != nil {
			return err
		}
		if version != "1" {
			return errors.New("unsupported database version")
		}
		return tx.QueryRow("SELECT meta_value FROM server_meta WHERE meta_key='instance_id'").Scan(&s.InstanceID)
	})
	if err != nil {
		p.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Start(ctx context.Context, price float64) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := Now()
		if err := s.settleAll(tx, now, true); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM task_tokens"); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE server_meta SET meta_value=? WHERE meta_key='storage_price_updated_at'
 AND (SELECT meta_value FROM server_meta WHERE meta_key='storage_price_per_gb_min')<>?`, Stamp(now), strconv.FormatFloat(price, 'g', -1, 64)); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE server_meta SET meta_value=? WHERE meta_key='storage_price_per_gb_min'", strconv.FormatFloat(price, 'g', -1, 64)); err != nil {
			return err
		}
		return heartbeat(tx, now)
	})
}

func heartbeat(tx *sql.Tx, t time.Time) error {
	_, err := tx.Exec("UPDATE server_meta SET meta_value=? WHERE meta_key='last_heartbeat_at'", Stamp(t))
	return err
}

func (s *Store) Tick(ctx context.Context, settle bool) error {
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := Now()
		if settle {
			if err := s.settleAll(tx, now, false); err != nil {
				return err
			}
		}
		if err := advanceRunning(tx, now); err != nil {
			return err
		}
		return heartbeat(tx, now)
	})
}
