package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Drain struct {
	Draining bool   `json:"draining"`
	Reason   string `json:"drain_reason,omitempty"`
}

type DrainReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ReadDrain observes both keys in one statement, including on older databases.
func ReadDrain(ctx context.Context, q DrainReader) (Drain, error) {
	var d Drain
	err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT meta_value FROM server_meta WHERE meta_key='draining'),'0')='1',
 coalesce((SELECT meta_value FROM server_meta WHERE meta_key='drain_reason'),'')`).Scan(&d.Draining, &d.Reason)
	return d, err
}

func (s *Store) SetDrain(ctx context.Context, d Drain) error {
	if !utf8.ValidString(d.Reason) || utf8.RuneCountInString(d.Reason) > 256 || strings.IndexFunc(d.Reason, unicode.IsControl) >= 0 {
		return errors.New("invalid drain reason: use at most 256 characters without controls")
	}
	value := "0"
	if d.Draining {
		value = "1"
	} else {
		d.Reason = ""
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO server_meta VALUES('draining',?),('drain_reason',?)
 ON CONFLICT(meta_key) DO UPDATE SET meta_value=excluded.meta_value`, value, d.Reason)
		return err
	})
}
