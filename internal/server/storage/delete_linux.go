package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/many-question/seancer/internal/idgen"
	"github.com/many-question/seancer/internal/server/store"
)

// Unreferenced metadata is retired with the namespace change. The inode
// itself remains reachable until the committed rename and subsequent cleanup.
func detach(tx *sql.Tx, uid, match, keys string) error {
	where := " WHERE user_id=? AND fs_inode_key " + match + " AND NOT EXISTS (SELECT 1 FROM data_files WHERE blob_id=pinned_blobs.blob_id)"
	if _, err := tx.Exec("UPDATE pinned_blobs SET visible_refs=0"+where, uid, keys); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM pinned_blobs"+where+" AND visible_refs=0 AND active_pin_count=0", uid, keys)
	return err
}

// Without the deleted tree, check tracked output inodes against surviving
// paths. Data references are protected separately by detach.
func (s *Files) outputKeys(ctx context.Context, uid string, shared map[string]bool) error {
	rows, err := s.db.ReadDB().QueryContext(ctx, "SELECT fs_inode_key FROM pinned_blobs WHERE user_id=? AND fs_inode_key IS NOT NULL AND visible_refs>0 AND NOT EXISTS (SELECT 1 FROM data_files WHERE blob_id=pinned_blobs.blob_id)", uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		shared[key] = true
	}
	return rows.Err()
}

func tombstone(tx *sql.Tx, uid string) error {
	_, err := tx.Exec(`UPDATE idempotency_records SET is_deleted=1,payload_sha256=NULL
 WHERE user_id=? AND expires_at>? AND is_deleted=0 AND EXISTS
 (SELECT 1 FROM json_each(task_map_json) j JOIN tasks t ON t.task_id=j.value WHERE t.is_deleted=1 AND t.user_id=?)`, uid, store.Stamp(store.Now()), uid)
	return err
}
func removeData(tx *sql.Tx, uid, name, key string) error {
	if err := unlinkData(tx, uid, name, key); err != nil {
		return err
	}
	return detach(tx, uid, "=?", key)
}

func unlinkData(tx *sql.Tx, uid, name, key string) error {
	res, err := tx.Exec(`DELETE FROM data_files WHERE user_id=? AND name=? AND blob_id IN
 (SELECT blob_id FROM pinned_blobs WHERE user_id=? AND fs_inode_key=?)`, uid, name, uid, key)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("data inode does not match database")
	}
	return nil
}

// Walk only visible entries. Kernel link counts also include private pins.
func walkOutputs(ctx context.Context, r *os.Root, root, exclude string, visit func(string, fs.FileInfo) error) error {
	return walkVisible(ctx, r, root, map[string]bool{exclude: true}, visit)
}
func walkVisible(ctx context.Context, r *os.Root, root string, exclude map[string]bool, visit func(string, fs.FileInfo) error) error {
	return fs.WalkDir(r.FS(), root, func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if e.IsDir() && (exclude[name] || name == "home/data") {
			return fs.SkipDir
		}
		if exclude[name] || !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		return visit(name, info)
	})
}

func (s *Files) Delete(ctx context.Context, uid, path string) error {
	return s.remove(ctx, uid, path, false)
}

// DeleteTask uses the same visible-inode scan as clearing task outputs.
func (s *Files) DeleteTask(ctx context.Context, uid, dir string) error {
	return s.remove(ctx, uid, dir, true)
}

func (s *Files) remove(ctx context.Context, uid, path string, taskDelete bool) error {
	unlock, err := s.lock(ctx, uid)
	if err != nil {
		return err
	}
	defer unlock()
	clear := strings.HasSuffix(path, "/")
	rel, state, err := s.resolve(ctx, uid, strings.TrimSuffix(path, "/"))
	if err != nil {
		return err
	}
	if state == "queued" || state == "running" {
		return Active
	}
	if clear && (state == "" || strings.Count(rel, "/") != 1) {
		return Invalid
	}
	r, err := s.user(uid)
	if err != nil {
		return err
	}
	defer r.Close()
	id, err := idgen.Operation()
	if err != nil {
		return err
	}
	o := operation{ID: id, UID: uid, Kind: "delete_file", Target: "home/" + rel}
	fi, err := checked(r, o.Target)
	missing := taskDelete && clear && errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	var removed int64
	if !missing {
		o.Inode = inode(fi)
		removed = fi.Size()
	}
	match, keys := "=?", o.Inode
	shared := map[string]bool{}
	detached := []string{}
	if missing {
		if err = s.outputKeys(ctx, uid, shared); err != nil {
			return err
		}
	} else if clear {
		if !fi.IsDir() {
			return Invalid
		}
		o.Kind = "clear_task_outputs"
		if taskDelete {
			o.Kind = "delete_task_dir"
		}
		err = walkOutputs(ctx, r, o.Target, "", func(_ string, info fs.FileInfo) error {
			if info.Sys().(*syscall.Stat_t).Nlink > 1 {
				shared[inode(info)] = true
			} else {
				detached = append(detached, inode(info))
			}
			return nil
		})
		if err != nil {
			return err
		}
	} else if !fi.Mode().IsRegular() {
		return Invalid
	} else {
		var pins uint64
		err = s.db.ReadDB().QueryRowContext(ctx, "SELECT active_pin_count FROM pinned_blobs WHERE user_id=? AND fs_inode_key=?", uid, o.Inode).Scan(&pins)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		o.Pinned = pins > 0
		links := uint64(fi.Sys().(*syscall.Stat_t).Nlink)
		// A data file and its private pins alone need no task scan.
		if (state != "" && links > 1) || (state == "" && o.Pinned && links > pins+1) {
			shared[o.Inode] = true
		}
	}
	// Other tasks preserve visibility, but only aliases in this task preserve its charge.
	if len(shared) > 0 {
		parts := strings.SplitN(rel, "/", 3)
		task := "home/" + parts[0] + "/" + parts[1] + "/"
		err = walkOutputs(ctx, r, "home", o.Target, func(name string, info fs.FileInfo) error {
			key := inode(info)
			delete(shared, key)
			if clear && len(shared) == 0 {
				return fs.SkipAll
			}
			if !clear && key == o.Inode {
				keys = ""
				if state == "" || strings.HasPrefix(name, task) {
					removed = 0
					return fs.SkipAll
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if clear {
		for key := range shared {
			detached = append(detached, key)
		}
		encoded, err := json.Marshal(detached)
		if err != nil {
			return err
		}
		match, keys = "IN (SELECT value FROM json_each(?))", string(encoded)
	}
	// Restore permissions on rollback. After commit the journal carries
	// the original parent mode through rename and recovery.
	if !missing {
		err = o.prepareRename(r, fi)
	}
	if o.ParentMode != 0 {
		defer r.Chmod(filepath.Dir(o.Target), o.ParentMode)
	}
	if err != nil {
		return err
	}

	err = s.db.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.db.Settle(tx, uid, store.Now()); err != nil {
			return err
		}
		if state == "" {
			if err := unlinkData(tx, uid, path, o.Inode); err != nil {
				return err
			}
		} else {
			parts := strings.SplitN(rel, "/", 3)
			res, err := tx.Exec(`UPDATE tasks SET is_deleted=?,visible_output_bytes=CASE WHEN ? THEN 0 ELSE visible_output_bytes-? END
 WHERE user_id=? AND kind=? AND task_id=? AND is_deleted=0 AND state IN ('succeeded','failed','canceled')`, taskDelete, clear, removed, uid, parts[0], parts[1])
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return Active
			}
			if taskDelete {
				if err = tombstone(tx, uid); err != nil {
					return err
				}
			}
		}
		if keys != "" {
			if err := detach(tx, uid, match, keys); err != nil {
				return err
			}
		}
		if missing {
			return nil
		}
		if err := o.record(tx); err != nil {
			return err
		}
		if s.checkpoint != nil {
			s.checkpoint("before")
		}
		return nil
	})
	if err != nil {
		if !missing && clear && fi.Mode().Perm()&0300 != 0300 {
			r.Chmod(o.Target, fi.Mode().Perm())
		}
		return err
	}
	if missing {
		return nil
	}
	if taskDelete {
		if s.checkpoint != nil {
			s.checkpoint("after")
		}
		return s.apply(o)
	}
	return s.finish(o, r)
}
