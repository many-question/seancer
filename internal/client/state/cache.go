package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/many-question/seancer/internal/proto"
)

// Cache lookups return sql.ErrNoRows for absent or expired entries.
type Affinity struct {
	ServerName, InstanceID string
	ExpiresAt              time.Time
}

var ErrAffinityConflict = errors.New("affinity already assigned to another server")

// ReserveAffinities checks every key in the same immediate write transaction.
// Return only fresh reservations, so a rejection cannot undo an existing pin.
func (s *Store) ReserveAffinities(ctx context.Context, targets map[string]Affinity) (map[string]Affinity, error) {
	fresh := map[string]Affinity{}
	err := s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for key, a := range targets {
			if _, err := tx.ExecContext(ctx, "DELETE FROM affinities WHERE affinity_key=? AND expires_at<=?", key, s.now().UnixNano()); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO affinities VALUES(?,?,?,?)", key, a.ServerName, a.InstanceID, a.ExpiresAt.UnixNano())
			if err != nil {
				return err
			}
			var server, instance string
			if err = tx.QueryRowContext(ctx, "SELECT server_name,instance_id FROM affinities WHERE affinity_key=?", key).Scan(&server, &instance); err != nil {
				return err
			}
			if server != a.ServerName || instance != a.InstanceID {
				return ErrAffinityConflict
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 1 {
				fresh[key] = a
			} else {
				// Another submission now relies on this pin. Invalidate the
				// original owner's conditional delete even before we finish.
				if _, err = tx.ExecContext(ctx, "UPDATE affinities SET expires_at=max(expires_at+1,?) WHERE affinity_key=?", a.ExpiresAt.UnixNano(), key); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return fresh, err
}

func (s *Store) ReleaseAffinities(ctx context.Context, fresh map[string]Affinity) error {
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		for key, a := range fresh {
			if _, err := tx.ExecContext(ctx, "DELETE FROM affinities WHERE affinity_key=? AND server_name=? AND instance_id=? AND expires_at=?", key, a.ServerName, a.InstanceID, a.ExpiresAt.UnixNano()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) PutAffinity(ctx context.Context, key string, a Affinity) error {
	return s.exec(ctx, "INSERT OR REPLACE INTO affinities VALUES(?,?,?,?)", key, a.ServerName, a.InstanceID, a.ExpiresAt.UnixNano())
}

func (s *Store) GetAffinity(ctx context.Context, key string) (Affinity, error) {
	var a Affinity
	var until int64
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT server_name,instance_id,expires_at FROM affinities WHERE affinity_key=? AND expires_at>?", key, s.now().UnixNano()).Scan(&a.ServerName, &a.InstanceID, &until)
	a.ExpiresAt = time.Unix(0, until)
	return a, err
}

type Stats struct {
	Runs, SystemErrors int64
	Runtime            time.Duration
}

func (st Stats) SystemErrorRate() float64 {
	if st.Runs == 0 {
		return 0
	}
	return float64(st.SystemErrors) / float64(st.Runs)
}

func (s *Store) RecordResult(ctx context.Context, instance, kind string, runtime time.Duration, systemError bool) error {
	return s.exec(ctx, `INSERT INTO server_stats VALUES(?,?,1,?,?) ON CONFLICT(instance_id,kind)
 DO UPDATE SET runs=runs+1,runtime_ns=runtime_ns+excluded.runtime_ns,system_errors=system_errors+excluded.system_errors`, instance, kind, runtime, systemError)
}

func (s *Store) Stats(ctx context.Context, instance, kind string) (Stats, error) {
	var v Stats
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT runs,runtime_ns,system_errors FROM server_stats WHERE instance_id=? AND kind=?", instance, kind).Scan(&v.Runs, &v.Runtime, &v.SystemErrors)
	return v, err
}

type CachedQuote struct {
	proto.Quote
	Remaining int64
}

func (s *Store) PutQuote(ctx context.Context, instance, user string, q CachedQuote) error {
	b, err := json.Marshal(q.Quote)
	if err != nil {
		return err
	}
	if q.Remaining > q.MaxTasks {
		return errors.New("remaining exceeds max_tasks")
	}
	// Replaying an old snapshot must not replenish spent uses.
	return s.exec(ctx, `INSERT INTO quotes_cache VALUES(?,?,?,?,?,?) ON CONFLICT(instance_id,user_name,quote_id)
 DO UPDATE SET remaining=min(remaining,excluded.remaining)`, instance, user, q.ID, b, q.ExpiresAt.UnixNano(), q.Remaining)
}

func (s *Store) Quotes(ctx context.Context, instance, user string) ([]CachedQuote, error) {
	rows, err := s.pool.ReadDB().QueryContext(ctx, `SELECT quote_json,remaining FROM quotes_cache
 WHERE instance_id=? AND user_name=? AND expires_at>? AND remaining>0 ORDER BY expires_at DESC`, instance, user, s.now().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var quotes []CachedQuote
	for rows.Next() {
		var q CachedQuote
		var b []byte
		if err = rows.Scan(&b, &q.Remaining); err != nil {
			return nil, err
		}
		if err = proto.DecodeResponse(b, &q.Quote); err != nil {
			return nil, err
		}
		quotes = append(quotes, q)
	}
	return quotes, rows.Err()
}

func (s *Store) ConsumeQuote(ctx context.Context, instance, user, id string, count int64) error {
	if count <= 0 {
		return errors.New("invalid quote count")
	}
	return s.pool.WriteTx(ctx, func(tx *sql.Tx) error {
		var remaining int64
		return tx.QueryRowContext(ctx, `UPDATE quotes_cache SET remaining=remaining-?
 WHERE instance_id=? AND user_name=? AND quote_id=? AND remaining>=? AND expires_at>? RETURNING remaining`, count, instance, user, id, count, s.now().UnixNano()).Scan(&remaining)
	})
}

func (s *Store) CleanQuotes(ctx context.Context) error {
	return s.exec(ctx, "DELETE FROM quotes_cache WHERE expires_at<=?", s.now().UnixNano())
}

func (s *Store) PutDigest(ctx context.Context, path string, size, mtimeNS int64, digest string) error {
	return s.exec(ctx, "INSERT OR REPLACE INTO digest_cache VALUES(?,?,?,?)", path, size, mtimeNS, digest)
}

func (s *Store) Digest(ctx context.Context, path string, size, mtimeNS int64) (string, error) {
	var digest string
	err := s.pool.ReadDB().QueryRowContext(ctx, "SELECT sha256 FROM digest_cache WHERE path=? AND size_bytes=? AND mtime_ns=?", path, size, mtimeNS).Scan(&digest)
	return digest, err
}

type Upload struct {
	RemotePath, SHA256     string
	SizeBytes              int64
	UploadedAt, LastUsedAt time.Time
}

// UseUpload only refreshes an upload we already own.
func (s *Store) UseUpload(ctx context.Context, instance, user, path, digest string) error {
	return s.exec(ctx, "UPDATE uploads SET last_used_at=max(last_used_at,?) WHERE instance_id=? AND user_name=? AND remote_path=? AND sha256=?", s.now().UnixNano(), instance, user, path, digest)
}

func (s *Store) TouchUpload(ctx context.Context, instance, user, path, digest string, size int64) error {
	now := s.now().UnixNano()
	return s.exec(ctx, `INSERT INTO uploads VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(instance_id,user_name,remote_path,sha256) DO UPDATE SET last_used_at=max(last_used_at,excluded.last_used_at)`, instance, user, path, digest, size, now, now)
}

func (s *Store) Uploads(ctx context.Context, instance, user string) ([]Upload, error) {
	rows, err := s.pool.ReadDB().QueryContext(ctx, `SELECT remote_path,sha256,size_bytes,uploaded_at,last_used_at FROM uploads
 WHERE instance_id=? AND user_name=? ORDER BY remote_path,sha256`, instance, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Upload
	for rows.Next() {
		var v Upload
		var first, last int64
		if err = rows.Scan(&v.RemotePath, &v.SHA256, &v.SizeBytes, &first, &last); err != nil {
			return nil, err
		}
		v.UploadedAt = time.Unix(0, first)
		v.LastUsedAt = time.Unix(0, last)
		list = append(list, v)
	}
	return list, rows.Err()
}

func (s *Store) DeleteUpload(ctx context.Context, instance, user, path, digest string) error {
	return s.exec(ctx, "DELETE FROM uploads WHERE instance_id=? AND user_name=? AND remote_path=? AND sha256=?", instance, user, path, digest)
}
