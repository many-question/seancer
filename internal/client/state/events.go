package state

import (
	"context"
	"database/sql"
	"errors"

	"github.com/many-question/seancer/internal/proto"
)

var ErrFilterChanged = errors.New("event subscription filter changed")

type Subscription struct {
	InstanceID, UserName, Name string
	FilterJSON                 []byte
}

func (sub Subscription) filter() (string, error) {
	if len(sub.FilterJSON) == 0 {
		return "{}", nil
	}
	b, err := proto.Canonicalize(sub.FilterJSON)
	if err != nil {
		return "", err
	}
	if len(b) == 0 || b[0] != '{' {
		return "", errors.New("expected filter object")
	}
	return string(b), nil
}

// CheckTaskSubscription rejects switching a filtered subscription to a
// different server. Only current bindings count, never historical identities.
func (s *Store) CheckTaskSubscription(ctx context.Context, name, alias string) error {
	var exists bool
	err := s.pool.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM event_subs JOIN servers USING(instance_id,user_name)
 WHERE sub_name=? AND server_name=?)`, name, alias).Scan(&exists)
	if err == nil && exists {
		return ErrFilterChanged
	}
	return err
}

// Cursor returns sql.ErrNoRows when the caller must fetch the high-water mark.
func (s *Store) Cursor(ctx context.Context, sub Subscription) (int64, error) {
	f, err := sub.filter()
	if err != nil {
		return 0, err
	}
	var seq int64
	var stored string
	err = s.pool.ReadDB().QueryRowContext(ctx, "SELECT cursor_seq,filter_json FROM event_subs WHERE instance_id=? AND user_name=? AND sub_name=?", sub.InstanceID, sub.UserName, sub.Name).Scan(&seq, &stored)
	if err == nil && stored != f {
		return 0, ErrFilterChanged
	}
	return seq, err
}

// InitCursor never advances an existing subscription if another reader won
// the initialization race while the high-water mark was being fetched.
func (s *Store) InitCursor(ctx context.Context, sub Subscription, last int64) (int64, error) {
	return s.cursor(ctx, sub, last, false)
}

func (s *Store) AdvanceCursor(ctx context.Context, sub Subscription, page proto.EventsResponse, delivered int) (int64, error) {
	if delivered < 0 || delivered > len(page.Items) {
		return 0, errors.New("invalid delivery count")
	}
	seq := page.LastSeq
	if delivered < len(page.Items) {
		if delivered == 0 {
			return s.Cursor(ctx, sub)
		}
		seq = page.Items[delivered-1].Seq
	}
	return s.cursor(ctx, sub, seq, true)
}

func (s *Store) cursor(ctx context.Context, sub Subscription, seq int64, advance bool) (int64, error) {
	f, err := sub.filter()
	if err != nil {
		return 0, err
	}
	err = s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `INSERT INTO event_subs VALUES(?,?,?,?,?)
 ON CONFLICT(instance_id,user_name,sub_name) DO UPDATE SET cursor_seq=CASE WHEN ? THEN max(cursor_seq,excluded.cursor_seq) ELSE cursor_seq END
 WHERE filter_json=excluded.filter_json RETURNING cursor_seq`, sub.InstanceID, sub.UserName, sub.Name, seq, f, advance).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrFilterChanged
		}
		return err
	})
	return seq, err
}
