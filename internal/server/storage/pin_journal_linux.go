package storage

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path"
	"strings"
)

func (o operation) pinStage() string {
	if o.Batch != "" {
		return "_internal/tmp/pin_" + o.Batch + "/" + path.Base(o.Target)
	}
	return "_internal/stage/pin_" + o.ID
}

func (s *Files) applyPins(o operation) error {
	if o.Batch != "" && !simple(o.Batch) || !simple(o.ID) || !valid(o.Target) || !strings.HasPrefix(o.Target, "_internal/pinned/") {
		return Invalid
	}
	r, err := s.user(o.UID)
	if err != nil {
		return err
	}
	defer r.Close()
	parent := path.Dir(o.Target)
	if o.Release {
		if parent != "_internal/pinned" {
			return Invalid
		}
		if err = r.Rename(o.Target, o.trash()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err = syncDir(r, parent, "_internal/trash"); err != nil {
			return err
		}
	} else {
		if o.TaskKind != "" {
			if !simple(o.TaskKind) || parent != "_internal/pinned" {
				return Invalid
			}
			kind := "home/" + o.TaskKind
			if err = r.MkdirAll(kind+"/"+path.Base(o.Target), 0700); err != nil {
				return err
			}
			if err = syncDir(r, kind, "home"); err != nil {
				return err
			}
		}
		fi, err := r.Lstat(o.pinStage())
		if err == nil {
			if !fi.IsDir() || inode(fi) != o.Inode {
				return errors.New("unexpected pin stage")
			}
			if err = r.Rename(o.pinStage(), o.Target); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		fi, err = r.Lstat(o.Target)
		if err != nil || !fi.IsDir() || inode(fi) != o.Inode {
			return errors.New("missing committed pins")
		}
		if err = syncDir(r, parent); err != nil {
			return err
		}
		// Older batches may have removed the empty source after rename.
		if err = syncDir(r, path.Dir(o.pinStage())); err != nil && !(o.Batch != "" && errors.Is(err, fs.ErrNotExist)) {
			return err
		}
	}
	if s.checkpoint != nil {
		s.checkpoint("renamed")
	}
	return s.db.WriteTx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM pending_fs_ops WHERE op_id=?", o.ID)
		return err
	})
}
