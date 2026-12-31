package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/many-question/seancer/internal/proto"
	"github.com/many-question/seancer/internal/server/kinds"
	"github.com/many-question/seancer/internal/server/storage"
)

// Resolve again at launch: a queued reader can outlive the target task.
func liveTarget(tx *sql.Tx, uid string, spec *kinds.LiveTaskRead, params json.RawMessage) (string, proto.State, error) {
	if spec == nil || len(params) == 0 {
		return "", "", nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(params, &args); err != nil {
		return "", "", err
	}
	if args[spec.Param] == nil {
		return "", "", nil
	}
	var id, kind string
	var state proto.State
	if json.Unmarshal(args[spec.Param], &id) != nil || id == "" {
		return "", "", reject(proto.BadRequest, "invalid live task ID")
	}
	err := tx.QueryRow("SELECT kind,state FROM tasks WHERE user_id=? AND task_id=? AND is_deleted=0", uid, id).Scan(&kind, &state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	if !slices.Contains(spec.AllowedKinds, kind) {
		return "", "", reject(proto.BadRequest, "unknown or unsupported live task")
	}
	if state == proto.Queued {
		return "", "", reject(proto.BadRequest, "live task has not started")
	}
	if state != proto.Running && state != proto.Succeeded {
		return "", "", reject(proto.BadRequest, "live task must be running or succeeded")
	}
	return filepath.Join(kind, id), state, nil
}

func (a *Admission) liveEnv(ctx context.Context, uid string, spec *kinds.LiveTaskRead, params json.RawMessage) ([]string, error) {
	var target string
	var state proto.State
	err := a.db.ReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		target, state, err = liveTarget(tx, uid, spec, params)
		return err
	})
	var rejected *Rejection
	if errors.As(err, &rejected) {
		return nil, storage.InvalidInput
	}
	if err != nil || target == "" {
		return nil, err
	}
	dir, err := liveDirectory(filepath.Join(a.files.UserRoot(uid), "home"), target, spec)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, storage.InvalidInput
	}
	if err != nil {
		return nil, err
	}
	return []string{spec.Env + "=" + dir, spec.Env + "_STATE=" + string(state)}, nil
}

func liveDirectory(home, target string, spec *kinds.LiveTaskRead) (string, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return "", err
	}
	defer root.Close()
	// A simulator may still be creating its database. The task itself must exist.
	check := func(rel string) (bool, error) {
		path := ""
		for _, part := range strings.Split(rel, "/") {
			path = filepath.Join(path, part)
			info, err := root.Lstat(path)
			if errors.Is(err, os.ErrNotExist) && strings.HasPrefix(path, target+"/") {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if !info.IsDir() {
				return false, storage.InvalidInput
			}
		}
		return true, nil
	}
	rel := filepath.Join(target, spec.Subpath)
	exists, err := check(rel)
	if err != nil {
		return "", err
	}
	if spec.FallbackSubpath != "" {
		// Spectre recovery may leave only a checkpoint in raw and write to raw0.
		ready := false
		if exists {
			marker, e := root.Lstat(filepath.Join(rel, "logFile"))
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return "", e
			}
			ready = e == nil && marker.Mode().IsRegular()
		}
		if !ready {
			alt := filepath.Join(target, spec.FallbackSubpath)
			found, e := check(alt)
			if e != nil {
				return "", e
			}
			if found {
				rel = alt
			}
		}
	}
	return filepath.Abs(filepath.Join(home, rel))
}
