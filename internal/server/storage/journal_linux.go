package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/many-question/seancer/internal/server/store"
)

type operation struct {
	ID, UID, Kind string      `json:"-"`
	Batch         string      `json:"batch,omitempty"`
	TaskKind      string      `json:"task_kind,omitempty"`
	Release       bool        `json:"release,omitempty"`
	Target        string      `json:"target"`
	Inode         string      `json:"inode"`
	OldInode      string      `json:"old_inode,omitempty"`
	ParentMode    fs.FileMode `json:"parent_mode,omitempty"`
	Pinned        bool        `json:"pinned,omitempty"`
}

func (o operation) tmp() string   { return "_internal/tmp/up_" + o.ID + ".part" }
func (o operation) bak() string   { return "_internal/stage/bak_" + o.ID }
func (o operation) trash() string { return "_internal/trash/" + o.ID }

func (o operation) record(tx *sql.Tx) error {
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO pending_fs_ops(op_id,user_id,op_type,payload_json,created_at) VALUES(?,?,?,?,?)", o.ID, o.UID, o.Kind, string(data), store.Stamp(store.Now()))
	return err
}

func (s *Files) replay(ctx context.Context, uid string) error {
	rows, err := s.db.ReadDB().QueryContext(ctx, "SELECT op_id,user_id,op_type,payload_json FROM pending_fs_ops WHERE (?='' OR user_id=?) ORDER BY op_id", uid, uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ops []operation
	for rows.Next() {
		var op operation
		var data string
		if err = rows.Scan(&op.ID, &op.UID, &op.Kind, &data); err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(data), &op); err != nil {
			return err
		}
		ops = append(ops, op)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, op := range ops {
		if err = s.apply(op); err != nil {
			return fmt.Errorf("replay %s: %v", op.ID, err)
		}
	}
	return nil
}

// Recover runs exclusively, before HTTP starts. Never sweep a staging
// directory while any user's committed operation may still need its contents.
func (s *Files) Recover(ctx context.Context) error {
	if err := s.replay(ctx, ""); err != nil {
		return err
	}
	users, err := os.ReadDir(filepath.Join(s.root, "users"))
	if err != nil {
		return err
	}
	for _, u := range users {
		if !u.IsDir() {
			continue
		}
		if err = s.Prepare(u.Name()); err != nil {
			return err
		}
		r, err := s.user(u.Name())
		if err != nil {
			return err
		}
		for _, dir := range []string{"_internal/tmp", "_internal/stage", "_internal/unpacked"} {
			entries, err := fs.ReadDir(r.FS(), dir)
			if err != nil {
				r.Close()
				return err
			}
			for _, e := range entries {
				if dir == "_internal/unpacked" && !strings.HasPrefix(e.Name(), ".") {
					continue
				}
				if err = removeTree(r, dir+"/"+e.Name()); err != nil {
					r.Close()
					return err
				}
			}
		}
		r.Close()
	}
	return nil
}

func (s *Files) finish(o operation, r *os.Root) error {
	if s.checkpoint != nil {
		s.checkpoint("after")
	}
	if err := s.apply(o); err != nil {
		// After commit even a missing stage is an internal failure, never a client 404.
		return fmt.Errorf("apply committed operation %s: %v", o.ID, err)
	}
	if o.Kind == "put_replace" {
		if o.OldInode != "" {
			return r.Remove(o.bak())
		}
		return nil
	}
	if !o.Release {
		return removeTree(r, o.trash())
	}
	// If a previous tree still awaits collection, keep this inode reachable
	// too. Otherwise it could be reused while its unique blob key survives.
	trash, err := r.Open("_internal/trash")
	if err != nil {
		return err
	}
	entries, err := trash.ReadDir(2)
	trash.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(entries) > 1 || len(entries) == 1 && entries[0].Name() != o.ID {
		return nil
	}
	if err = removeTree(r, o.trash()); err != nil {
		return err
	}
	return s.retireBlobs(context.Background(), o.UID)
}

// Cross-directory rename requires write permission on the source parent
// and, for directories, on the moved directory itself (its .. changes).
func (o *operation) prepareRename(r *os.Root, fi fs.FileInfo) error {
	parent := filepath.Dir(o.Target)
	d, err := checked(r, parent)
	if err != nil {
		return err
	}
	if mode := d.Mode().Perm(); mode&0300 != 0300 {
		if o.ParentMode == 0 {
			o.ParentMode = mode
		}
		if err = r.Chmod(parent, mode|0300); err != nil {
			return err
		}
	}
	if fi != nil && fi.IsDir() && fi.Mode().Perm()&0300 != 0300 {
		return r.Chmod(o.Target, fi.Mode().Perm()|0300)
	}
	return nil
}

func (s *Files) apply(o operation) error {
	if o.Kind == "commit_pin_stage" {
		return s.applyPins(o)
	}
	if !simple(o.ID) || !valid(o.Target) || !strings.HasPrefix(o.Target, "home/") || o.Inode == "" {
		return Invalid
	}
	r, err := s.user(o.UID)
	if err != nil {
		return err
	}
	defer r.Close()
	parent := filepath.Dir(o.Target)
	if _, err = checked(r, parent); err != nil {
		return err
	}
	target, err := checked(r, o.Target)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	switch o.Kind {
	case "put_replace":
		tmp, err := r.Lstat(o.tmp())
		if err == nil {
			if !tmp.Mode().IsRegular() || inode(tmp) != o.Inode {
				return errors.New("staged inode mismatch")
			}
			if target == nil && o.OldInode != "" || target != nil && inode(target) != o.OldInode {
				return errors.New("unexpected overwrite target")
			}
			if err = r.Rename(o.tmp(), o.Target); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) || target == nil || inode(target) != o.Inode {
			return errors.New("missing committed upload")
		}
		if err = syncDir(r, parent, "_internal/tmp"); err != nil {
			return err
		}
		if err = o.retain(r, o.bak()); err != nil {
			return err
		}
	case "delete_file", "clear_task_outputs", "delete_task_dir":
		defer func() {
			if o.ParentMode != 0 {
				r.Chmod(parent, o.ParentMode)
			}
		}()
		move := target != nil && inode(target) == o.Inode
		rebuild := o.Kind == "clear_task_outputs" && (move || target == nil)
		if move || rebuild {
			if err = o.prepareRename(r, target); err != nil {
				return err
			}
		}
		if move {
			if err = r.Rename(o.Target, o.trash()); err != nil {
				return err
			}
		} else if target != nil && (o.Kind != "clear_task_outputs" || !target.IsDir()) {
			return errors.New("unexpected deletion target")
		}
		if rebuild {
			if err = r.Mkdir(o.Target, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
		if o.ParentMode != 0 {
			if err = r.Chmod(parent, o.ParentMode); err != nil {
				return err
			}
			o.ParentMode = 0
		}
		if err = syncDir(r, parent, "_internal/trash"); err != nil {
			return err
		}
		if err = o.retain(r, o.trash()); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported filesystem operation %q", o.Kind)
	}
	if s.checkpoint != nil {
		s.checkpoint("renamed")
	}
	if err = s.db.WriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM pending_fs_ops WHERE op_id=?", o.ID)
		return err
	}); err != nil {
		return err
	}
	return nil
}

// A real pin already has a hard link in the input tree. Keep a recovery
// link if a reference was recorded without its corresponding directory entry.
func (o operation) retain(r *os.Root, path string) error {
	if !o.Pinned {
		return nil
	}
	fi, err := r.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Sys().(*syscall.Stat_t).Nlink == 1 {
		if err = r.Link(path, "_internal/pinned/retained_"+o.ID); err != nil {
			return err
		}
		if err = syncDir(r, "_internal/pinned"); err != nil {
			return err
		}
	}
	return nil
}
