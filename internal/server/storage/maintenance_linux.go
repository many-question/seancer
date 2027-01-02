package storage

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RecoverRuntime runs exclusively after all task identities have been checked.
// Keep adopted dispatches and leases. Use directory mtimes as initial cache
// recency until the first lease is released in this process.
func (s *Files) RecoverRuntime(c *Cache) error {
	users, err := os.ReadDir(filepath.Join(s.root, "users"))
	if err != nil {
		return err
	}
	for _, u := range users {
		if !u.IsDir() {
			continue
		}
		uid := u.Name()
		r, err := s.user(uid)
		if err != nil {
			return err
		}
		err = s.recoverUser(r, uid, c)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Files) recoverUser(r *os.Root, uid string, c *Cache) error {
	runs, err := fs.ReadDir(r.FS(), "_internal/runs")
	if err != nil {
		return err
	}
	for _, e := range runs {
		id, _, _ := strings.Cut(e.Name(), ".")
		var active bool
		if err := s.db.ReadDB().QueryRow("SELECT EXISTS(SELECT 1 FROM tasks WHERE user_id=? AND dispatch_id=? AND state='running' AND is_deleted=0)", uid, id).Scan(&active); err != nil {
			return err
		}
		if active {
			continue
		}
		if err = removeTree(r, "_internal/runs/"+e.Name()); err != nil {
			return err
		}
	}
	dirs, err := fs.ReadDir(r.FS(), "_internal/unpacked")
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !d.IsDir() || len(d.Name()) != 64 {
			continue
		}
		if _, err := hex.DecodeString(d.Name()); err != nil {
			continue
		}
		if c.entries[cacheKey{uid, d.Name()}] != nil {
			continue
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		target := "_internal/unpacked/" + d.Name()
		if info.Mode().Perm()&0200 != 0 {
			if err = r.Chmod(target, 0555); err != nil {
				return err
			}
		}
		n, err := treeSize(r, target)
		if err != nil {
			return err
		}
		e := &cacheEntry{ready: make(chan struct{}), size: n, used: info.ModTime()}
		close(e.ready)
		c.entries[cacheKey{uid, d.Name()}] = e
	}
	return nil
}

// Sweep never replays or consumes an in-flight intent. Skip a busy namespace
// until the next pass. PUT registers its stage before acquiring this lock.
func (s *Files) Sweep(ctx context.Context, uid string, cutoff time.Time) error {
	mu := s.namespace(uid)
	if !mu.TryLock() {
		return nil
	}
	defer mu.Unlock()
	rows, err := s.db.ReadDB().QueryContext(ctx, "SELECT op_id FROM pending_fs_ops WHERE user_id=?", uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	pending := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		pending[id] = true
	}
	if err = rows.Err(); err != nil {
		return err
	}
	r, err := s.user(uid)
	if err != nil {
		return err
	}
	defer r.Close()
	entries, err := fs.ReadDir(r.FS(), "_internal/trash")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if pending[e.Name()] {
			continue
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = removeTree(r, "_internal/trash/"+e.Name()); err != nil {
			return err
		}
	}
	if err = s.retireBlobs(ctx, uid); err != nil {
		return err
	}
	entries, err = fs.ReadDir(r.FS(), "_internal/tmp")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".part") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "up_"), ".part")
		if _, active := s.uploads.Load(id); active || pending[id] {
			continue
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.ModTime().Before(cutoff) {
			if err = r.Remove("_internal/tmp/" + e.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (s *Files) retireBlobs(ctx context.Context, uid string) error {
	for {
		var count int64
		err := s.db.WriteTx(ctx, func(tx *sql.Tx) error {
			result, err := tx.Exec(`DELETE FROM pinned_blobs WHERE rowid IN (
 SELECT rowid FROM pinned_blobs WHERE user_id=? AND visible_refs=0 AND active_pin_count=0
 AND NOT EXISTS (SELECT 1 FROM data_files WHERE blob_id=pinned_blobs.blob_id)
 AND NOT EXISTS (SELECT 1 FROM pending_fs_ops WHERE user_id=pinned_blobs.user_id) LIMIT 256)`, uid)
			if err != nil {
				return err
			}
			count, err = result.RowsAffected()
			return err
		})
		if err != nil || count < 256 {
			return err
		}
	}
}
