// Package state stores durable client state shared by local processes.
package state

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/many-question/seancer/internal/sqliteutil"
)

//go:embed schema.sql
var schema string

type Store struct {
	pool *sqliteutil.Pool
	now  func() time.Time
}

func Open(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	p, err := sqliteutil.Open(ctx, filepath.Join(dir, "state.sqlite3"))
	if err != nil {
		return nil, err
	}
	s := &Store{p, time.Now}
	if err = s.exec(ctx, schema); err != nil {
		p.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.pool.Close() }
func (s *Store) exec(ctx context.Context, q string, args ...any) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q, args...); return err })
}

var ErrInstanceChanged = errors.New("instance_changed")

func (s *Store) BindServer(ctx context.Context, name, url, instanceID, userName string) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var old string
		err := tx.QueryRowContext(ctx, "SELECT instance_id FROM servers WHERE (server_name=? OR url=?) AND instance_id<>?", name, url, instanceID).Scan(&old)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			return fmt.Errorf("%w: %s: %s -> %s", ErrInstanceChanged, name, old, instanceID)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO servers VALUES(?,?,?,?,?) ON CONFLICT(server_name)
 DO UPDATE SET url=excluded.url,user_name=excluded.user_name,updated_at=excluded.updated_at`, name, url, instanceID, userName, s.now().UnixNano())
		return err
	})
}

// AcceptServer replaces the binding for this alias and its URL. Historical
// uploads, subscriptions and submissions remain scoped to the old instance.
func (s *Store) AcceptServer(ctx context.Context, name, url, instance, user string) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM servers WHERE server_name=? OR (url=? AND instance_id<>?)", name, url, instance); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO servers VALUES(?,?,?,?,?)", name, url, instance, user, s.now().UnixNano())
		return err
	})
}

// InstanceChanged checks a draft connection without recording it.
func (s *Store) InstanceChanged(ctx context.Context, name, url, id string) (bool, error) {
	var changed bool
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE (server_name=? OR url=?) AND instance_id<>?)", name, url, id).Scan(&changed)
	return changed, err
}
